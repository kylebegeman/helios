package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/manifest"
)

type pauseFixture struct {
	containers          []docker.Info
	events              []string
	failStop, failStart string
	killed              bool
}

func (e *pauseFixture) Owned(context.Context) ([]docker.Info, error) { return e.containers, nil }
func (e *pauseFixture) Inspect(_ context.Context, id string) (*docker.Info, error) {
	for i := range e.containers {
		if e.containers[i].ID == id {
			return &e.containers[i], nil
		}
	}
	return nil, errdefs.ErrNotFound
}
func (e *pauseFixture) Stop(ctx context.Context, id string, _ time.Duration) error {
	e.events = append(e.events, "stop:"+id)
	if id == e.failStop {
		return errors.New("stop failed")
	}
	c, _ := e.Inspect(ctx, id)
	c.Running = false
	if e.killed {
		c.ExitCode = 137
	}
	return nil
}
func (e *pauseFixture) Start(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	e.events = append(e.events, "start:"+id)
	if id == e.failStart {
		return errors.New("start failed")
	}
	c, _ := e.Inspect(ctx, id)
	c.Running = true
	return nil
}
func newPauseFixture() (*pauseFixture, *manifest.Manifest) {
	e := &pauseFixture{}
	for _, v := range []struct {
		id, role string
		running  bool
	}{{"objects", objectsWorkload, true}, {"api", "api", true}, {"idle", "api", false}, {"db", postgresWorkload, true}} {
		e.containers = append(e.containers, docker.Info{ID: v.id, Name: v.id, Running: v.running, Labels: map[string]string{docker.LabelApp: "test", docker.LabelWorkload: v.role}})
	}
	return e, &manifest.Manifest{App: "test", Workloads: map[string]manifest.Workload{"api": {Kind: manifest.Web}}}
}
func TestBackupQuiescesWritersAndResumesOnCaptureFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			e, m := newPauseFixture()
			stateFile := filepath.Join(t.TempDir(), "state.db")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := withQuiescedWriters(ctx, e, stateFile, m, io.Discard, func(context.Context) error {
				if e.containers[0].Running || e.containers[1].Running || !e.containers[3].Running {
					t.Fatal("writers not quiesced or database stopped")
				}
				e.events = append(e.events, "capture")
				if fail {
					cancel()
					return context.Canceled
				}
				return nil
			})
			if (err != nil) != fail {
				t.Fatalf("capture error: %v", err)
			}
			want := []string{"stop:api", "stop:objects", "capture", "start:objects", "start:api"}
			if !slices.Equal(e.events, want) {
				t.Fatalf("events %v", e.events)
			}
			if _, err := os.Stat(quiesceFile(stateFile, m.App)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("pause record retained after successful recovery")
			}
		})
	}
}
func TestBackupRejectsUncleanStopAndRecoversPartialPause(t *testing.T) {
	for _, kind := range []string{"stop-error", "killed"} {
		t.Run(kind, func(t *testing.T) {
			e, m := newPauseFixture()
			if kind == "stop-error" {
				e.failStop = "objects"
			} else {
				e.killed = true
			}
			err := withQuiescedWriters(context.Background(), e, filepath.Join(t.TempDir(), "state.db"), m, io.Discard, func(context.Context) error { t.Fatal("captured an unsafe snapshot"); return nil })
			if err == nil || !e.containers[1].Running {
				t.Fatalf("failed recovery: %v %v", err, e.events)
			}
		})
	}
}
func TestBackupRecoveryRetainsFailedRestartsAndReplays(t *testing.T) {
	e, m := newPauseFixture()
	stateFile := filepath.Join(t.TempDir(), "state.db")
	e.failStart = "api"
	err := withQuiescedWriters(context.Background(), e, stateFile, m, io.Discard, func(context.Context) error { return nil })
	if err == nil {
		t.Fatal("lost restart error")
	}
	if _, err := os.Stat(quiesceFile(stateFile, m.App)); err != nil {
		t.Fatal("lost recovery record")
	}
	e.failStart = ""
	if err := resumeWriters(context.Background(), e, quiesceFile(stateFile, m.App)); err != nil {
		t.Fatal(err)
	}
	if !e.containers[1].Running || e.containers[2].Running {
		t.Fatal("wrong writers restarted")
	}
}
func TestAppDataLockDrainsJobsAndHonorsCancellation(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state.db")
	release, err := lockAppData(context.Background(), stateFile, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if unlock, err := lockAppData(ctx, stateFile, "test", true); err == nil {
		unlock()
		t.Fatal("backup overlapped a job")
	}
	release()
	unlock, err := lockAppData(context.Background(), stateFile, "test", true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestDataCommandsRefuseUnrecoveredPause(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state.db")
	release, err := lockAppData(context.Background(), stateFile, "test", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := savePausedWriters(quiesceFile(stateFile, "test"), nil); err != nil {
		t.Fatal(err)
	}
	release()
	if unlock, err := AcquireDataAccess(context.Background(), stateFile, "test"); err == nil {
		unlock()
		t.Fatal("command entered an unfinished pause")
	}
}

// A deploy replaces a paused container and a removal takes it away. Then there
// is nothing to start again, and the pause ends once the others run.
func TestAPausedContainerThatIsGoneIsNothingToRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "test.quiesce.json")
	if err := savePausedWriters(file, []pausedWriter{{ID: "replaced", Name: "replaced"}, {ID: "removed-meanwhile", Name: "removed-meanwhile"}, {ID: "api", Name: "api"}}); err != nil {
		t.Fatal(err)
	}
	e := vanishing{pauseFixture: &pauseFixture{containers: []docker.Info{{ID: "removed-meanwhile"}, {ID: "api"}}}, gone: "removed-meanwhile"}
	if err := resumeWriters(context.Background(), e, file); err != nil {
		t.Fatalf("a container that is gone held up the rest: %v", err)
	}
	if len(e.containers) != 1 || !e.containers[0].Running {
		t.Fatalf("the writer that is there was not started: %+v", e.containers)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the pause is still on record: %v", err)
	}
}

// vanishing loses a container between looking at it and starting it.
type vanishing struct {
	*pauseFixture
	gone string
}

func (e vanishing) Start(ctx context.Context, id string) error {
	if id != e.gone {
		return e.pauseFixture.Start(ctx, id)
	}
	e.containers = slices.DeleteFunc(e.containers, func(c docker.Info) bool { return c.ID == id })
	return errdefs.ErrNotFound
}

// One app whose container won't start is that app's trouble. Where helios
// cannot tell who may write, it still doesn't start.
func TestStartupGoesOnOnlyPastAWriterThatWillNotStart(t *testing.T) {
	web := pausedWriter{ID: "blog-web", Name: "bedrock-blog-web-r1"}
	api := pausedWriter{ID: "blog-api", Name: "bedrock-blog-api-r1"}
	for name, test := range map[string]struct {
		paused []pausedWriter
		// Docker answers requests for path with an error of its own.
		path    string
		status  int
		message string
		// damage makes one of the app's records unreadable.
		damage func(stateFile string) string
		starts bool
		says   string
	}{
		"its port is taken":                   {paused: []pausedWriter{web}, starts: true, says: "port is already allocated"},
		"its network is gone":                 {paused: []pausedWriter{web}, path: "/containers/blog-web/start", status: 404, message: "network bedrock-blog not found", starts: true, says: "network bedrock-blog not found"},
		"Docker hides another of its writers": {paused: []pausedWriter{web, api}, path: "/containers/blog-api/json", status: 503, message: "docker is busy", says: "docker is busy"},
		"Docker hides whether it is there":    {paused: []pausedWriter{web}, path: "/containers/blog-web/json", status: 503, message: "docker is busy", says: "docker is busy"},
		"its pause can't be read":             {paused: []pausedWriter{web}, damage: func(f string) string { return quiesceFile(f, "blog") }, says: "read backup recovery record"},
		"its move fence can't be read":        {paused: []pausedWriter{web}, damage: func(f string) string { return migrationFile(f, "blog") }, says: "read blog migration fence"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fake := dockertest.New(t)
			fake.Add(dockertest.Container{ID: web.ID, Name: web.Name, StartError: "port is already allocated"})
			if test.path != "" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.HasSuffix(r.URL.Path, test.path) {
						fake.ServeHTTP(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(test.status)
					fmt.Fprintf(w, `{"message":%q}`, test.message)
				}))
				defer server.Close()
				t.Setenv("DOCKER_HOST", "tcp"+strings.TrimPrefix(server.URL, "http"))
			}
			store := releaseTestStore(t)
			file := quiesceFile(store.Path(), "blog")
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := savePausedWriters(file, test.paused); err != nil {
				t.Fatal(err)
			}
			if test.damage != nil {
				if err := os.WriteFile(test.damage(store.Path()), []byte("half a rec"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var said strings.Builder
			err := RecoverBackupPauses(ctx, store.Path(), func(format string, args ...any) { fmt.Fprintf(&said, format, args...) })
			if err != nil {
				said.WriteString(err.Error())
			}
			if (err == nil) != test.starts || !strings.Contains(said.String(), test.says) {
				t.Fatalf("starts %t, says %q", err == nil, said.String())
			}
			if _, err := os.Stat(file); err != nil {
				t.Fatalf("the pause lost its record: %v", err)
			}
		})
	}
}

// A release checkpoint pauses an app too, and a preview's backups are off, so
// helios backup can't be what ends every pause. What does is helios trying again,
// and the record is what refuses the app's jobs, not the state of a container.
func TestAPauseThatDoesNotEndNamesWhatEndsIt(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	store := releaseTestStore(t)
	const app, name = "shop-pr-nav", "bedrock-shop-pr-nav-web-r1"
	seedPreview(t, store, app, "shop")
	file := quiesceFile(store.Path(), app)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := savePausedWriters(file, []pausedWriter{{ID: "nav-id", Name: name}}); err != nil {
		t.Fatal(err)
	}
	fake.Add(dockertest.Container{ID: "nav-id", Name: name, StartError: "port is already allocated"})
	start := func() string {
		t.Helper()
		var log strings.Builder
		if err := RecoverBackupPauses(ctx, store.Path(), func(format string, args ...any) { fmt.Fprintf(&log, format, args...) }); err != nil {
			t.Fatal(err)
		}
		return log.String()
	}
	const ends = "the app's next backup or data release and whenever the daemon starts"
	if log := start(); !strings.Contains(log, app+" stays paused") || !strings.Contains(log, "port is already allocated") || !strings.Contains(log, ends) || strings.Contains(log, "helios backup") {
		t.Errorf("the daemon logs %q", log)
	}
	// Someone starts the container by hand.
	fake.Add(dockertest.Container{ID: "nav-id", Name: name, Running: true})
	unlock, err := AcquireDataAccess(ctx, store.Path(), app)
	if err == nil {
		unlock()
		t.Fatal("a job is admitted while the pause is on record")
	}
	if !strings.Contains(err.Error(), ends) {
		t.Errorf("the refusal doesn't say what ends the pause: %v", err)
	}
	if log := start(); log != "" {
		t.Errorf("the next start logs %q", log)
	}
	if unlock, err = AcquireDataAccess(ctx, store.Path(), app); err != nil {
		t.Fatalf("the daemon started, and the pause goes on: %v", err)
	}
	unlock()
}
