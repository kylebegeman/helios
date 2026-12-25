package restic

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker/dockertest"
)

// safetyContext ends a test whose call ignores its own deadline with a
// plain context error, which the assertions then reject, instead of
// letting the call hang until go test's own timeout.
func safetyContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Expire each operation's own budget immediately. Startup and network
// scheduling can take longer than a short deadline; expiring before
// create is as valid as expiring while restic runs. The helper lifecycle
// test interrupts one that has actually started.
func TestRepositoryCallsReturnTheirOwnDeadline(t *testing.T) {
	d := Deadlines{
		Ensure: time.Nanosecond, Unlock: 2 * time.Nanosecond, Backup: 3 * time.Nanosecond,
		Forget: 4 * time.Nanosecond, Prune: 5 * time.Nanosecond, Restore: 6 * time.Nanosecond,
	}
	for _, tc := range []struct {
		action string
		limit  time.Duration
		call   func(context.Context, Runner) error
	}{
		{"init", d.Ensure, func(ctx context.Context, r Runner) error { _, err := r.Ensure(ctx); return err }},
		{"unlock", d.Unlock, func(ctx context.Context, r Runner) error { return r.Unlock(ctx) }},
		{"backup", d.Backup, func(ctx context.Context, r Runner) error {
			_, err := r.Backup(ctx, "site", nil, DataRoot)
			return err
		}},
		{"forget", d.Forget, func(ctx context.Context, r Runner) error {
			_, err := r.Forget(ctx, "site", Keep{Daily: 7}, Captured{}, nil)
			return err
		}},
		{"prune", d.Prune, func(ctx context.Context, r Runner) error { return r.Prune(ctx, false) }},
		{"restore", d.Restore, func(ctx context.Context, r Runner) error {
			_, err := r.Restore(ctx, "latest", "site", nil)
			return err
		}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			dockertest.New(t)
			r := runner(t)
			r.Deadlines = d
			err := tc.call(safetyContext(t), r)
			var deadline *DeadlineError
			if !errors.As(err, &deadline) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a stopped call must say it ran out of time: %v", err)
			}
			if deadline.Action != tc.action || deadline.Limit != tc.limit || !strings.Contains(err.Error(), "restic "+tc.action+" did not finish within "+tc.limit.String()) {
				t.Fatalf("%s should report its own %s deadline: %v", tc.action, tc.limit, err)
			}
		})
	}
}

func TestPruneRewritesAtMostTwoGigabytesExceptOnAFullPrune(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(map[bool]string{false: "after a backup", true: "the weekly full prune"}[full], func(t *testing.T) {
			fake := dockertest.New(t)
			var command []string
			fake.OnCreate = func(c dockertest.Container) {
				command = c.Cmd
				fake.Update(c.Name, func(c *dockertest.Container) { c.ExitAfter = 1 })
			}
			if err := runner(t).Prune(safetyContext(t), full); err != nil {
				t.Fatal(err)
			}
			want := []string{"prune", "--max-repack-size", "2G"}
			if full {
				want = []string{"prune"}
			}
			if !slices.Equal(command, want) {
				t.Fatalf("unexpected prune command: %v", command)
			}
		})
	}
}

func TestTheCallersCancellationIsNotReportedAsADeadline(t *testing.T) {
	fake := dockertest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The caller goes away while the helper is being started, as a daemon
	// shutdown would cancel it.
	fake.OnCreate = func(dockertest.Container) { cancel() }
	r := runner(t)
	r.Deadlines.Forget = time.Hour
	_, err := r.Forget(ctx, "site", Keep{Daily: 7}, Captured{}, nil)
	var deadline *DeadlineError
	if !errors.Is(err, context.Canceled) || errors.As(err, &deadline) {
		t.Fatalf("cancellation must stay cancellation: %v", err)
	}
}

func TestTheCallersDeadlineIsNotReportedAsTheCallsOwn(t *testing.T) {
	dockertest.New(t)
	// An app capture runs inside its maintenance window: when that window
	// ends first, the upload did not run out of its own two hours.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r := runner(t)
	r.Deadlines.Backup = time.Hour
	_, err := r.Backup(ctx, "site", nil, DataRoot)
	var deadline *DeadlineError
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &deadline) {
		t.Fatalf("the caller's deadline must not read as the call's own: %v", err)
	}
}

func TestOnlyACallsOwnDeadlineGetsTheLongStopGrace(t *testing.T) {
	own, cancelOwn := context.WithTimeoutCause(context.Background(), time.Nanosecond, errCallDeadline)
	defer cancelOwn()
	<-own.Done()
	if got := graceFor(own); got != stopGrace {
		t.Fatalf("a call out of its own time must let restic release its lock: %s", got)
	}
	parent, cancelParent := context.WithCancel(context.Background())
	call, cancelCall := context.WithTimeoutCause(parent, time.Hour, errCallDeadline)
	defer cancelCall()
	cancelParent()
	if got := graceFor(call); got != shutdownStopGrace {
		t.Fatalf("a daemon stopping must fit its stop budget: %s", got)
	}
}

func TestUnlockOnlyRemovesStaleLocks(t *testing.T) {
	fake := dockertest.New(t)
	var command []string
	fake.OnCreate = func(c dockertest.Container) {
		command = c.Cmd
		fake.Update(c.Name, func(c *dockertest.Container) { c.ExitAfter = 1 })
	}
	if err := runner(t).Unlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(command, []string{"unlock"}) {
		t.Fatalf("unlock must never force removal of live locks: %v", command)
	}
}
