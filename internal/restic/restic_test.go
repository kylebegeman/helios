package restic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
)

const summary = `{"message_type":"summary"}` + "\n"

// runner is a Runner on the stand-in, with a password and credentials a
// shell would trip over if they were quoted wrong.
func runner(t *testing.T) Runner {
	t.Helper()
	e, err := docker.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return Runner{Engine: e, Owner: "test", Repo: Repo{Repository: "s3:http://store/lane-test", Password: "pa'ss word", Env: []string{"AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY=s3cret"}}}
}

// polls counts how often the stand-in was asked about restic's container.
func polls(fake *dockertest.Server) int {
	n := 0
	for _, call := range fake.Calls() {
		if strings.HasPrefix(call, "GET /containers/bedrock-test-restic") && strings.HasSuffix(call, "/json") {
			n++
		}
	}
	return n
}

func TestRunReadsTheOutputAndRemovesTheContainerOnceAfterItExits(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "after it exits"
		if cancelled {
			name = "when the wait is cancelled"
		}
		t.Run(name, func(t *testing.T) {
			fake := dockertest.New(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var id string
			fake.OnCreate = func(c dockertest.Container) {
				id = c.ID
				fake.Update(c.Name, func(c *dockertest.Container) {
					c.Logs = summary
					if !cancelled {
						c.ExitAfter = 2
					}
				})
			}
			if cancelled {
				go func() {
					for polls(fake) < 2 {
						time.Sleep(10 * time.Millisecond)
					}
					cancel()
				}()
			}
			lines, err := runner(t).run(ctx, nil, "snapshots", "--json")
			if cancelled {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("a cancelled wait should say so: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(lines, strings.TrimSpace(summary)) {
				t.Fatalf("the container's output was not read: %q", lines)
			}
			deletes := 0
			for _, c := range fake.Calls() {
				if strings.HasPrefix(c, "DELETE ") {
					deletes++
				}
			}
			if cancelled && fake.Last(func(call string) bool { return strings.HasSuffix(call, "/stop") }) < 0 {
				t.Fatal("the running helper never got a chance to release its restic lock")
			}
			if deletes != 1 {
				t.Fatalf("the container was removed %d times: %v", deletes, fake.Calls())
			}
			poll := fake.Last(func(c string) bool { return strings.Contains(c, "/containers/") && strings.HasSuffix(c, "/json") })
			// Names can be reused. Read the output from the same container
			// whose ownership was inspected and which is about to be removed.
			logs := fake.Last(func(c string) bool { return c == "GET /containers/"+id+"/logs" })
			if logs < 0 {
				t.Fatalf("the validated helper ID was not used to read its output: %v", fake.Calls())
			}
			removal := fake.Last(func(c string) bool { return strings.HasPrefix(c, "DELETE ") })
			if !(poll < logs && logs < removal) {
				t.Fatalf("output read and removal must follow the last poll: %v", fake.Calls())
			}
		})
	}
}

func TestTheRepositoryPasswordNeverReachesTheContainersEnvironment(t *testing.T) {
	fake := dockertest.New(t)
	var created dockertest.Container
	var mounted string
	resticSaw := func(c dockertest.Container) {
		created = c
		for _, bind := range c.HostConfig.Binds {
			if src, dst, _ := strings.Cut(bind, ":"); strings.HasPrefix(dst, secretsInside) {
				data, err := os.ReadFile(filepath.Join(src, "env"))
				if err != nil {
					t.Errorf("the secrets file isn't there while the container is: %v", err)
				}
				mounted = src
				if info, err := os.Stat(filepath.Join(src, "env")); err == nil && info.Mode().Perm() != 0o600 {
					t.Errorf("the secrets file is %v, not 0600", info.Mode().Perm())
				}
				if !strings.Contains(string(data), "AWS_SECRET_ACCESS_KEY='s3cret'") {
					t.Errorf("the secrets file lacks the credentials: %q", data)
				}
			}
		}
	}
	fake.OnCreate = func(c dockertest.Container) {
		resticSaw(c)
		fake.Update(c.Name, func(c *dockertest.Container) { c.Logs, c.ExitAfter = summary, 1 })
	}
	lines, err := runner(t).run(context.Background(), nil, "snapshots", "--json")
	if err != nil {
		t.Fatalf("%v %q", err, lines)
	}
	for _, kv := range created.Env {
		if strings.Contains(kv, "pa'ss word") || strings.Contains(kv, "s3cret") {
			t.Fatalf("a secret is in the container's environment: %q", kv)
		}
	}
	if mounted == "" || created.Entrypoint[0] != "/bin/sh" {
		t.Fatalf("no secrets mount, or restic isn't started through the shell that reads it: %+v", created)
	}
	if _, err := os.Stat(mounted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the secrets file outlived the run: %v", err)
	}
}

func TestBackupHelperGetsCredentialsOnlyFromItsReadOnlyMount(t *testing.T) {
	// Execute the image's shell entrypoint with a local stand-in for restic.
	// It accepts only the synthetic repository and storage credentials.
	stub := filepath.Join(t.TempDir(), "restic")
	const script = `#!/bin/sh
if [ "$RESTIC_PASSWORD" != "pa'ss word" ] || [ "$AWS_ACCESS_KEY_ID" != id ] || [ "$AWS_SECRET_ACCESS_KEY" != s3cret ]; then
    echo "fixture credentials rejected"
    exit 12
fi
echo '{"message_type":"summary","snapshot_id":"fixture-snapshot"}'
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"valid", "missing file", "group readable", "wrong password", "missing storage key", "wrong storage key"} {
		t.Run(mode, func(t *testing.T) {
			fake := dockertest.New(t)
			r := runner(t)
			switch mode {
			case "wrong password":
				r.Repo.Password += "-wrong"
			case "missing storage key":
				r.Repo.Env = r.Repo.Env[:1]
			case "wrong storage key":
				r.Repo.Env[1] = "AWS_SECRET_ACCESS_KEY=wrong"
			}
			fake.OnCreate = func(c dockertest.Container) {
				fake.Update(c.Name, func(c *dockertest.Container) { c.ExitAfter = 1 })
				var mount string
				for _, bind := range c.HostConfig.Binds {
					if src, ok := strings.CutSuffix(bind, ":"+secretsInside+":ro"); ok {
						mount = src
					}
				}
				if mount == "" || len(c.Entrypoint) < 3 {
					t.Error("missing read-only credential mount or shell entrypoint")
					return
				}
				path := filepath.Join(mount, "env")
				switch mode {
				case "group readable":
					if err := os.Chmod(path, 0o640); err != nil {
						t.Error(err)
						return
					}
				case "missing file":
					if err := os.Remove(path); err != nil {
						t.Error(err)
						return
					}
				}
				args := slices.Clone(c.Entrypoint)
				args[2] = strings.NewReplacer(secretsInside, `"$FIXTURE_MOUNT"`, "/usr/bin/restic", `"$FIXTURE_RESTIC"`).Replace(args[2])
				cmd := exec.Command(args[0], append(args[1:], c.Cmd...)...)
				cmd.Env = append(slices.Clone(c.Env), "FIXTURE_MOUNT="+mount, "FIXTURE_RESTIC="+stub)
				data, err := cmd.Output()
				code := 0
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					code = exit.ExitCode()
				} else if err != nil {
					t.Error(err)
					return
				}
				if (mode == "missing file" || mode == "group readable") && (code == 0 || len(data) != 0) {
					t.Errorf("the entrypoint ran restic with a %s credential file", mode)
				}
				fake.Update(c.Name, func(c *dockertest.Container) { c.ExitCode, c.Logs = code, string(data) })
			}
			got, err := r.Backup(safetyContext(t), "site", nil, DataRoot)
			if mode == "valid" {
				if err != nil || got == nil || got.SnapshotID != "fixture-snapshot" {
					t.Fatalf("backup with the mounted credentials: %+v, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("backup accepted unusable credentials: %+v, %v", got, err)
			} else if mode != "missing file" && mode != "group readable" && !strings.Contains(err.Error(), "fixture credentials rejected") {
				t.Fatalf("lost the credential error: %v", err)
			}
		})
	}
}

func TestLatestSelectsTheNewestSnapshotForItsHostAndTag(t *testing.T) {
	fake := dockertest.New(t)
	fake.OnCreate = func(c dockertest.Container) {
		if !slices.Equal(c.Cmd, []string{"snapshots", "--json", "--host", "site", "--tag", Tag}) {
			t.Errorf("unexpected snapshot inventory command: %v", c.Cmd)
		}
		const inventory = `[{"id":"old","time":"2026-01-01T12:00:00Z"},{"id":"new","time":"2026-01-03T12:00:00Z"},{"id":"middle","time":"2026-01-02T12:00:00Z"}]`
		fake.Update(c.Name, func(c *dockertest.Container) { c.Logs, c.ExitAfter = inventory, 1 })
	}
	got, err := runner(t).Latest(context.Background(), "site")
	if err != nil || got == nil || got.ID != "new" {
		t.Fatalf("latest snapshot = %+v, %v", got, err)
	}
}

func TestTheSecretsFileGivesAShellTheValuesAsTheyWere(t *testing.T) {
	values := []string{"plain", "pa'ss word", `back\slash "and" $dollar`, "new\nline", "trailing'"}
	var pairs []string
	for i, v := range values {
		pairs = append(pairs, "V"+string(rune('A'+i))+"="+v)
	}
	dir, err := secretsFile(pairs)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for i, want := range values {
		name := "V" + string(rune('A'+i))
		out, err := exec.Command("/bin/sh", "-c", `set -a && . "$1" && set +a && printf %s "$`+name+`"`, "sh", filepath.Join(dir, "env")).Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != want {
			t.Fatalf("%s: the shell read %q, not %q", name, out, want)
		}
	}
}

func TestReleaseCheckpointsAreTaggedWhenCaptured(t *testing.T) {
	fake := dockertest.New(t)
	var command []string
	fake.OnCreate = func(c dockertest.Container) {
		command = append([]string(nil), c.Cmd...)
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter, c.Logs = 1, `{"message_type":"summary","snapshot_id":"`+strings.Repeat("a", 64)+`"}`
		})
	}
	r := runner(t)
	r.BackupTags = []string{ReleaseCheckpointTag}
	if _, err := r.Backup(context.Background(), "site", nil, DataRoot); err != nil {
		t.Fatal(err)
	}
	tagged := false
	for i := 1; i < len(command); i++ {
		tagged = tagged || (command[i-1] == "--tag" && command[i] == ReleaseCheckpointTag)
	}
	if !tagged {
		t.Fatalf("checkpoint was not tagged: %v", command)
	}
}

// forgetting stands in for restic forget: the dry run answers with what the
// policy would remove, and every run is recorded.
func forgetting(t *testing.T, dryRun string) *[][]string {
	t.Helper()
	fake := dockertest.New(t)
	var commands [][]string
	fake.OnCreate = func(c dockertest.Container) {
		commands = append(commands, append([]string(nil), c.Cmd...))
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			if slices.Contains(c.Cmd, "--dry-run") {
				c.Logs = dryRun
			}
		})
	}
	return &commands
}

func TestForgetKeepsEveryCheckpointThatHasNotExpired(t *testing.T) {
	ordinary, live, expired := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	keeper := strings.Repeat("9", 64)
	made := map[string]bool{ordinary: true, live: true, expired: true, keeper: true}
	dryRun := `[{"host":"site","keep":[{"id":"` + keeper + `","tags":["bedrock"]}],"remove":[` +
		`{"id":"` + ordinary + `","tags":["bedrock"]},` +
		`{"id":"` + live + `","tags":["bedrock","bedrock-release-checkpoint"]},` +
		`{"id":"` + expired + `","tags":["bedrock","bedrock-release-checkpoint"]}]}]`
	for _, tc := range []struct {
		name    string
		expired func(Snapshot) bool
		want    Forgotten
		forget  []string
	}{
		{name: "no rule protects them all", want: Forgotten{Snapshots: 1, CheckpointsKept: 2}, forget: []string{ordinary}},
		{name: "one has expired", expired: func(s Snapshot) bool { return s.ID == expired },
			want: Forgotten{Snapshots: 2, Checkpoints: 1, CheckpointsKept: 1}, forget: []string{ordinary, expired}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := forgetting(t, dryRun)
			got, err := runner(t).Forget(context.Background(), "site", Keep{Daily: 7, Weekly: 4, Monthly: 2}, Captured{Full: made}, tc.expired)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("forgotten %+v, want %+v", got, tc.want)
			}
			wantDry := []string{"forget", "--dry-run", "--json", "--host", "site", "--tag", Tag, "--keep-daily", "7", "--keep-weekly", "4", "--keep-monthly", "2"}
			wantReal := append([]string{"forget", "--json"}, tc.forget...)
			if len(*commands) != 2 || !slices.Equal((*commands)[0], wantDry) || !slices.Equal((*commands)[1], wantReal) {
				t.Fatalf("restic ran %v", *commands)
			}
		})
	}
}

// A release before 0.7.10 recorded a snapshot by the first eight characters
// of its id and the time it was taken. That proves this machine took the one
// snapshot both fit. It says nothing of any other, nor of two that start the
// same.
func TestForgetTakesAShortCaptureOnlyForTheOneSnapshotItFits(t *testing.T) {
	// restic names a time to the nanosecond, in the zone it ran in.
	snap := func(id, clock string, tags ...string) Snapshot {
		at, err := time.Parse(time.RFC3339Nano, "2026-08-01T"+clock+"+02:00")
		if err != nil {
			t.Fatal(err)
		}
		return Snapshot{ID: id + strings.Repeat("0", 64-len(id)), Time: at, Tags: append([]string{Tag}, tags...)}
	}
	// A record holds whole milliseconds. off makes it another snapshot's.
	short := func(snap Snapshot, off time.Duration) ShortCapture {
		return ShortCapture{Prefix: snap.ID[:8], At: snap.Time.UTC().Truncate(time.Millisecond).Add(off)}
	}
	newest, whole := snap("aaaa1111", "09:00:00.5"), snap("bbbb2222", "08:00:00.25")
	full := map[string]bool{newest.ID: true, whole.ID: true}
	kept, old, older := snap("cccc3333", "03:00:07.123456789"), snap("dddd4444", "02:00:07.987654321"), snap("eeee5555", "01:00:07.000999999")
	twin, near := snap("dddd4444ffff", "04:00:00"), snap("dddd4445", "02:00:07.987654321")
	checkpoint := snap("99990000", "00:30:00.75", ReleaseCheckpointTag)
	const deferred, left = "the policy kept a snapshot without a full local capture record", "prune deferred"
	for _, tc := range []struct {
		name      string
		policy    []policyGroup
		captured  Captured
		forget    []Snapshot
		want      Forgotten
		wantError string
	}{
		{name: "kept and removed, beside full ids", policy: []policyGroup{{Keep: []Snapshot{newest, kept}, Remove: []Snapshot{old, whole, older}}},
			captured: Captured{full, []ShortCapture{short(older, 0), short(old, 0), short(kept, 0)}},
			forget:   []Snapshot{old, whole, older}, want: Forgotten{Snapshots: 3}},
		{name: "without any full id", policy: []policyGroup{{Keep: []Snapshot{kept}, Remove: []Snapshot{old}}},
			captured: Captured{nil, []ShortCapture{short(old, 0), short(kept, 0)}},
			forget:   []Snapshot{old}, want: Forgotten{Snapshots: 1}},
		{name: "nothing on record", policy: []policyGroup{{Keep: []Snapshot{kept}, Remove: []Snapshot{old}}},
			wantError: deferred},
		{name: "kept, recorded a millisecond early", policy: []policyGroup{{Keep: []Snapshot{newest, kept}, Remove: []Snapshot{old}}},
			captured: Captured{full, []ShortCapture{short(old, 0), short(kept, -time.Millisecond)}}, wantError: deferred},
		{name: "kept, recorded a millisecond late", policy: []policyGroup{{Keep: []Snapshot{newest, kept}, Remove: []Snapshot{old}}},
			captured: Captured{full, []ShortCapture{short(old, 0), short(kept, time.Millisecond)}}, wantError: deferred},
		{name: "removed, recorded a millisecond late", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{old, whole}}},
			captured: Captured{full, []ShortCapture{short(old, time.Millisecond)}},
			forget:   []Snapshot{whole}, want: Forgotten{Snapshots: 1}, wantError: left},
		{name: "another machine's that starts as a recorded one did", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{twin, whole}}},
			captured: Captured{full, []ShortCapture{short(old, 0)}},
			forget:   []Snapshot{whole}, want: Forgotten{Snapshots: 1}, wantError: left},
		{name: "another machine's that starts as a recorded one does", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{old, twin, whole}}},
			captured: Captured{full, []ShortCapture{short(old, 0)}},
			forget:   []Snapshot{whole}, want: Forgotten{Snapshots: 1}, wantError: left},
		{name: "another machine's of the recorded time that starts almost as a recorded one did", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{near, whole}}},
			captured: Captured{full, []ShortCapture{short(old, 0)}},
			forget:   []Snapshot{whole}, want: Forgotten{Snapshots: 1}, wantError: left},
		{name: "two that start the same, one kept", policy: []policyGroup{{Keep: []Snapshot{newest, twin}, Remove: []Snapshot{old}}},
			captured: Captured{full, []ShortCapture{short(old, 0), short(twin, 0)}}, wantError: deferred},
		{name: "one that starts as another on record in full does", policy: []policyGroup{{Keep: []Snapshot{newest, twin}, Remove: []Snapshot{old}}},
			captured: Captured{map[string]bool{newest.ID: true, twin.ID: true}, []ShortCapture{short(old, 0)}}, wantError: left},
		{name: "two that start the same in different groups", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{old}}, {Keep: []Snapshot{whole}, Remove: []Snapshot{twin}}},
			captured: Captured{full, []ShortCapture{short(old, 0), short(twin, 0)}}, wantError: left},
		{name: "a checkpoint", policy: []policyGroup{{Keep: []Snapshot{newest}, Remove: []Snapshot{checkpoint, old}}},
			captured: Captured{full, []ShortCapture{short(checkpoint, 0), short(old, 0)}},
			forget:   []Snapshot{old}, want: Forgotten{Snapshots: 1, CheckpointsKept: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dryRun, err := json.Marshal(tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			commands := forgetting(t, string(dryRun))
			// The app's rule lets only a checkpoint recorded in full expire.
			got, err := runner(t).Forget(context.Background(), "site", Keep{Daily: 7}, tc.captured, func(s Snapshot) bool { return full[s.ID] })
			if (err != nil) != (tc.wantError != "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want an error with %q", err, tc.wantError)
			}
			var forgotten []string
			for _, command := range (*commands)[1:] {
				forgotten = append(forgotten, command[2:]...)
			}
			var want []string
			for _, s := range tc.forget {
				want = append(want, s.ID)
			}
			if got != tc.want || !slices.Equal(forgotten, want) {
				t.Fatalf("forgot %v as %+v, want %v as %+v", forgotten, got, want, tc.want)
			}
		})
	}
}

func TestForgetRemovesNothingItCouldNotRead(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct{ name, dryRun, wantError string }{
		{"a short id", `[{"remove":[{"id":"` + id + `"},{"id":"abcd1234"}]}]`, "without a full id"},
		{"something that is not an id", `[{"remove":[{"id":"--prune"}]}]`, "without a full id"},
		{"a broken answer", `[{"remove":[{"id":"` + id + `"}`, "cannot read"},
		{"no answer", "", "no policy result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := forgetting(t, tc.dryRun)
			got, err := runner(t).Forget(context.Background(), "site", Keep{Daily: 7}, Captured{Full: map[string]bool{id: true}}, func(Snapshot) bool { return true })
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %+v, %v; want an error with %q", got, err, tc.wantError)
			}
			if got.Snapshots != 0 || len(*commands) != 1 {
				t.Fatalf("something was forgotten: %+v %v", got, *commands)
			}
		})
	}
}

func TestForgetWithNothingToRemoveOrNoPolicyRunsNoRemoval(t *testing.T) {
	commands := forgetting(t, `[{"keep":[{"id":"`+strings.Repeat("a", 64)+`"}],"remove":null}]`)
	got, err := runner(t).Forget(context.Background(), "site", Keep{Monthly: 6}, Captured{Full: map[string]bool{strings.Repeat("a", 64): true}}, nil)
	if err != nil || got != (Forgotten{}) || len(*commands) != 1 {
		t.Fatalf("nothing to remove: %+v %v %v", got, err, *commands)
	}
	// A policy that keeps nothing must not read as "remove everything".
	commands = forgetting(t, `[]`)
	got, err = runner(t).Forget(context.Background(), "site", Keep{}, Captured{}, func(Snapshot) bool { return true })
	if err != nil || got != (Forgotten{}) || len(*commands) != 0 {
		t.Fatalf("no policy: %+v %v %v", got, err, *commands)
	}
}

func TestForgetNamesManySnapshotsInBatches(t *testing.T) {
	var b strings.Builder
	keeper := strings.Repeat("f", 64)
	fmt.Fprintf(&b, `[{"keep":[{"id":"%s"}],"remove":[`, keeper)
	made := map[string]bool{keeper: true}
	for i := 0; i < forgetBatch+5; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		id := fmt.Sprintf("%064x", i)
		made[id] = true
		fmt.Fprintf(&b, `{"id":"%s"}`, id)
	}
	b.WriteString(`]}]`)
	commands := forgetting(t, b.String())
	got, err := runner(t).Forget(context.Background(), "site", Keep{Daily: 1}, Captured{Full: made}, nil)
	if err != nil || got.Snapshots != forgetBatch+5 {
		t.Fatalf("forgotten %+v, %v", got, err)
	}
	if len(*commands) != 3 || len((*commands)[1]) != 2+forgetBatch || len((*commands)[2]) != 2+5 {
		t.Fatalf("unexpected batches: %d runs", len(*commands))
	}
}

func TestRepositoryStatisticsTakeNoLock(t *testing.T) {
	fake := dockertest.New(t)
	var commands [][]string
	fake.OnCreate = func(c dockertest.Container) {
		commands = append(commands, append([]string(nil), c.Cmd...))
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			if c.Cmd[0] == "stats" {
				c.Logs = `{"total_size":4001329,"total_uncompressed_size":4001778,"total_blob_count":8,"snapshots_count":2}`
			} else {
				c.Logs = `[{"id":"` + strings.Repeat("a", 64) + `","time":"2026-11-01T10:00:00Z","hostname":"site","tags":["bedrock","bedrock-release-checkpoint"],"summary":{"total_bytes_processed":3000000}},` +
					`{"id":"` + strings.Repeat("b", 64) + `","time":"2026-11-03T10:00:00Z","hostname":"site","tags":["bedrock"],"summary":{"total_bytes_processed":1000000}}]`
			}
		})
	}
	r := runner(t)
	used, err := r.UsedBytes(context.Background())
	if err != nil || used != 4001329 {
		t.Fatalf("used %d, %v", used, err)
	}
	snaps, err := r.AllSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 || snaps[0].ID != strings.Repeat("b", 64) || snaps[0].Summary.TotalBytes != 1000000 || !snaps[1].IsCheckpoint() || snaps[0].IsCheckpoint() {
		t.Fatalf("snapshots: %+v", snaps)
	}
	want := [][]string{{"stats", "--mode", "raw-data", "--json", "--no-lock"}, {"snapshots", "--json", "--no-lock"}}
	if !slices.Equal(commands[0], want[0]) || !slices.Equal(commands[1], want[1]) {
		t.Fatalf("restic ran %v", commands)
	}
}

func TestRepositoryStatisticsFailInsteadOfGuessing(t *testing.T) {
	fake := dockertest.New(t)
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) { c.ExitAfter, c.Logs = 1, `{"message_type":"status"}` })
	}
	r := runner(t)
	if _, err := r.UsedBytes(context.Background()); err == nil {
		t.Fatal("a used size was made up")
	}
	if _, err := r.AllSnapshots(context.Background()); err == nil {
		t.Fatal("an empty repository was made up")
	}
}

func TestRestoreSizeCountsWhatARestoreWouldWrite(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, snapshot, logs, wantError string
		code                            int
		want                            Size
		wantArgs                        []string
	}{
		{name: "a pinned snapshot", snapshot: id, logs: `{"total_size":96636764160,"total_file_count":120,"snapshots_count":1}`, want: Size{Bytes: 96636764160, Files: 120}, wantArgs: []string{"stats", id, "--mode", "restore-size", "--json"}},
		{name: "the latest of a host", snapshot: "latest", logs: `{"total_size":5,"total_file_count":1,"snapshots_count":1}`, want: Size{Bytes: 5, Files: 1}, wantArgs: []string{"stats", "latest", "--mode", "restore-size", "--json", "--host", "test", "--tag", Tag}},
		{name: "an empty snapshot", snapshot: id, logs: `{"total_size":0,"snapshots_count":1}`, want: Size{}, wantArgs: []string{"stats", id, "--mode", "restore-size", "--json"}},
		{name: "no count", snapshot: id, logs: `{"snapshots_count":1}`, wantError: "no restore size"},
		{name: "a negative count", snapshot: id, logs: `{"total_size":5,"total_file_count":-1}`, wantError: "in -1 files"},
		{name: "a failed count", snapshot: id, code: 1, logs: `Fatal: no matching ID found for prefix "aaaa"`, wantError: "no matching ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := dockertest.New(t)
			var created dockertest.Container
			fake.OnCreate = func(c dockertest.Container) {
				created = c
				fake.Update(c.Name, func(c *dockertest.Container) {
					c.Logs, c.ExitCode, c.ExitAfter = tc.logs, tc.code, 1
				})
			}
			got, err := runner(t).RestoreSize(context.Background(), tc.snapshot, "test")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got %+v, %v; want an error with %q", got, err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("restore size %+v, want %+v", got, tc.want)
			}
			if !slices.Equal(created.Cmd, tc.wantArgs) {
				t.Errorf("restic ran %v, want %v", created.Cmd, tc.wantArgs)
			}
		})
	}
}

func TestRestoreRequiresVerifiedSuccessAndKeepsRawProgressCounters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		logs      string
		code      int
		wantError string
		want      RestoreSummary
	}{
		{name: "included ancestors", logs: `{"message_type":"summary","total_files":6,"files_restored":8,"total_bytes":671,"bytes_restored":671}`, want: RestoreSummary{TotalFiles: 6, FilesRestored: 8, TotalBytes: 671, BytesRestored: 671}},
		{name: "already restored files", logs: `{"message_type":"summary","total_files":3,"files_restored":5,"files_skipped":3,"bytes_skipped":671}`, want: RestoreSummary{TotalFiles: 3, FilesRestored: 5}},
		{name: "partial restore", code: 3, logs: `{"message_type":"error","error":{"message":"file restore failed"}}` + "\n" + summary, wantError: "file restore failed"},
		{name: "verification failure", code: 1, logs: summary + `{"message_type":"exit_error","message":"verification failed"}`, wantError: "verification failed"},
		{name: "missing summary", logs: `{"message_type":"status"}`, wantError: "no summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := dockertest.New(t)
			var created dockertest.Container
			var secretsDir string
			fake.OnCreate = func(c dockertest.Container) {
				created = c
				for _, bind := range c.HostConfig.Binds {
					src, dst, _ := strings.Cut(bind, ":")
					if dst == secretsInside+":ro" {
						secretsDir = src
					}
				}
				fake.Update(c.Name, func(c *dockertest.Container) {
					c.Logs, c.ExitCode, c.ExitAfter = tc.logs, tc.code, 1
				})
			}
			got, err := runner(t).Restore(context.Background(), strings.Repeat("a", 64), "test", nil, "/data/app-data/notes")
			if !slices.Contains(created.Cmd, "--verify") {
				t.Errorf("restore must verify restored content: %v", created.Cmd)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || got != nil {
					t.Errorf("failed restore returned a usable summary: %+v, %v", got, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if *got != tc.want {
					t.Errorf("raw progress counters were changed: got %+v, want %+v", got, tc.want)
				}
			}
			if _, exists := fake.Container(created.Name); exists {
				t.Error("restore container outlived the completed run")
			}
			if secretsDir == "" {
				t.Error("restore had no credential mount")
			} else if _, err := os.Stat(secretsDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("restore credential file outlived the completed run: %v", err)
			}
		})
	}
}
