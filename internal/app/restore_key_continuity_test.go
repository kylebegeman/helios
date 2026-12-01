package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/state"
	"gopkg.in/yaml.v3"
)

// Capture with the normal backup steps, including its historical revision pin.
// Only the repository and container engine are fixtures.
func TestAppRestoreChecksTheKeysOfTheCapturedRevision(t *testing.T) {
	ctx := context.Background()
	source, _ := recoveryFixture(t)
	m := recoveryManifest()
	m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
	web := m.Workloads["web"]
	web.Secrets = []string{"DATA_KEY"}
	m.Workloads["web"] = web
	body, _ := json.Marshal(m)
	const original, other = "fixture-source-key", "fixture-target-key"
	version, err := source.Secrets.Set(m.App, "DATA_KEY", original)
	if err != nil {
		t.Fatal(err)
	}
	rev := state.Revision{App: m.App, ID: "capture", Manifest: body, SecretsVersion: version, CreatedAt: time.Now().UTC()}
	if err := source.Store.SaveRevision(ctx, rev); err != nil {
		t.Fatal(err)
	}
	if err := source.Store.Activate(ctx, m.App, rev.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Secrets.Set(m.App, "DATA_KEY", other); err != nil {
		t.Fatal(err)
	}
	snap := strings.Repeat("a", 64)
	retentionRepository(t, restic.Summary{SnapshotID: snap, BackupStart: time.Now().UTC()}, new(string))
	b := Backup{Store: source.Store, Secrets: source.Secrets, StateDir: source.StateDir}
	x := backingUp{b: b, owner: m.App, target: m.App, bucket: "target-hello", staging: t.TempDir(), run: &backupRun{store: source.Store, app: m.App, kind: state.BackupRunBackup}}
	if err := x.appPrepareStep(&rev, &m).Apply(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := x.appSnapshotStep(&rev, &m).Apply(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	proof, err := os.ReadFile(filepath.Join(x.staging, appBackupProvenanceFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(proof, []byte(original)) || bytes.Contains(proof, []byte(other)) {
		t.Fatal("backup metadata contains secret values")
	}
	for _, tc := range []struct {
		name, key string
		legacy    bool
	}{
		{"different value at same version", other, false},
		{"original value under target identity", original, false},
		{"old snapshot without value evidence", original, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, _ := recoveryFixture(t)
			if _, err := target.Secrets.Set(m.App, "DATA_KEY", tc.key); err != nil {
				t.Fatal(err)
			}
			if !tc.legacy && tc.key == original {
				// Import can renumber a version and retain target-only credentials.
				if _, err := target.Secrets.Set(m.App, "EXTRA", "target-only"); err != nil {
					t.Fatal(err)
				}
			}
			stage := filepath.Join(target.StateDir, "restore", m.App)
			fake := dockertest.New(t)
			fake.OnCreate = func(c dockertest.Container) {
				fake.Update(c.Name, func(c *dockertest.Container) {
					c.ExitAfter = 1
					switch c.Cmd[0] {
					case "snapshots":
						c.Logs = `[{"id":"` + snap + `","short_id":"aaaaaaaa"}]`
					case "restore":
						if err := os.WriteFile(filepath.Join(stage, "manifest.json"), body, 0o600); err != nil {
							t.Error(err)
						}
						if slices.Contains(c.Cmd, restic.DataRoot+"/"+appBackupProvenanceFile) {
							meta := proof
							if tc.legacy {
								meta, _ = json.Marshal(newAppBackupProvenance(rev, time.Now()))
							}
							if err := os.WriteFile(filepath.Join(stage, appBackupProvenanceFile), meta, 0o600); err != nil {
								t.Error(err)
							}
						}
						c.Logs = `{"message_type":"summary","files_restored":2}`
					}
				})
			}
			r := RestoreDef{Store: target.Store, Secrets: target.Secrets, StateDir: target.StateDir}
			raw, _ := json.Marshal(RestoreInput{App: m.App, Snapshot: snap})
			plan, err := r.Plan(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.key
			err = plan.Steps[0].Apply(ctx, io.Discard)
			if tc.legacy || tc.key != original {
				if err == nil || !strings.Contains(err.Error(), "original secrets") {
					t.Fatalf("restore failed to refuse unproven keys before data steps: %v", err)
				}
				if strings.Contains(err.Error(), original) || strings.Contains(err.Error(), other) {
					t.Fatal("refusal disclosed a secret")
				}
			} else {
				if err != nil {
					t.Fatalf("restore rejected the captured key after transfer: %v", err)
				}
				want = other
				if _, err := target.Secrets.Set(m.App, "DATA_KEY", other); err != nil {
					t.Fatal(err)
				}
				if err := plan.Steps[1].Apply(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "original secrets") {
					t.Fatalf("restore used a key changed after fetch: %v", err)
				}
			}
			for _, call := range fake.Calls() {
				if strings.Contains(call, "/volumes/create") {
					t.Fatal("restore created a data volume before checking keys")
				}
			}
			got, _, err := target.Secrets.LoadCurrent(m.App)
			if err != nil || got["DATA_KEY"] != want {
				t.Fatal("restore changed an existing target secret", err)
			}
		})
	}
}

func TestAppRestoreCheckpointChecksKeysBeforeReplacingLiveData(t *testing.T) {
	ctx := context.Background()
	r, source := recoveryFixture(t)
	m := releaseTestManifest()
	w := m.Workloads["web"]
	w.Secrets = []string{"DATA_KEY"}
	m.Workloads["web"] = w
	now := time.Now().UTC()
	target := releaseTestRevision(t, r.Store, m, "old", state.RevisionPrevious, now)
	sourceVersion, err := source.Set(m.App, "DATA_KEY", "fixture-source-key")
	if err != nil {
		t.Fatal(err)
	}
	target.SecretsVersion, err = r.Secrets.Set(m.App, "DATA_KEY", "fixture-target-key")
	if err != nil || target.SecretsVersion != sourceVersion {
		t.Fatal("set up equal local version numbers", err)
	}
	if err := r.Store.SaveRevision(ctx, *target); err != nil {
		t.Fatal(err)
	}
	current := releaseTestRevision(t, r.Store, m, "live", state.RevisionActive, now.Add(time.Minute))
	snap := strings.Repeat("a", 64)
	b := state.ReleaseBoundary{App: m.App, Revision: current.ID, PreviousRevision: target.ID, Compatibility: manifest.DataRestoreRequired, Snapshot: snap, StartedAt: now.Add(time.Minute)}
	if err := r.Store.BeginReleaseBoundary(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := r.Store.FinishReleaseBoundary(ctx, m.App, b.Revision, state.ReleaseFailed, "fixture", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	fake := dockertest.New(t)
	fake.Add(dockertest.Container{Name: "live-app", Running: true, Labels: map[string]string{docker.LabelOwner: docker.OwnerValue, docker.LabelApp: m.App}})
	vol := docker.VolumeName(m.App, "files")
	fake.AddVolume(vol, map[string]string{docker.LabelOwner: docker.OwnerValue})
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			switch c.Cmd[0] {
			case "snapshots":
				c.Logs = `[{"id":"` + snap + `","short_id":"aaaaaaaa"}]`
			case "restore":
				stage := filepath.Join(r.StateDir, "rollback-restores", m.App, b.Revision, "restore")
				if err := os.WriteFile(filepath.Join(stage, "manifest.json"), target.Manifest, 0o600); err != nil {
					t.Error(err)
				}
				if err := writeAppBackupProvenance(stage, *target, now, source, "same-backup-password"); err != nil {
					t.Error(err)
				}
				c.Logs = `{"message_type":"summary","files_restored":2}`
			}
		})
	}
	step := rollbackCheckpointStep(Deploy{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}, target, b)
	if err := step.Apply(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "original secrets") {
		t.Fatalf("checkpoint failed to refuse different captured keys: %v", err)
	}
	if live, ok := fake.Container("live-app"); !ok || !live.Running {
		t.Fatal("checkpoint stopped the live app")
	}
	for _, call := range fake.Calls() {
		if strings.Contains(call, "DELETE /volumes/") {
			t.Fatal("checkpoint removed a live volume")
		}
	}
	currentKeys, v, err := r.Secrets.LoadCurrent(m.App)
	if err != nil || v != target.SecretsVersion || currentKeys["DATA_KEY"] != "fixture-target-key" {
		t.Fatal("refused checkpoint wrote a secret version", err)
	}
	boundary, err := r.Store.ReleaseBoundary(ctx, m.App, b.Revision)
	if err != nil || boundary == nil || boundary.Status != state.ReleaseFailed {
		t.Fatal("refused checkpoint began replacing live data", err)
	}
}

func TestAppRestoreMoveRehearsalChecksKeysBeforeWritingScratchVolumes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
	}{{"mismatched keys", false}, {"legacy capture without a portable proof", true}} {
		t.Run(tc.name, func(t *testing.T) { testMoveKeyRefusal(t, tc.legacy) })
	}
}

func testMoveKeyRefusal(t *testing.T, legacy bool) {
	t.Helper()
	ctx := context.Background()
	store, m, h, dir := safeMoveFixture(t)
	m.Secrets = &manifest.Secrets{Generate: map[string]string{"LOCAL_FLAG": "value:expected"}}
	m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
	w := m.Workloads["web"]
	w.Secrets = []string{"DATA_KEY"}
	m.Workloads["web"] = w
	manifestYAML, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), manifestYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	h.Phase, h.HasData, h.Bucket, h.Snapshot, h.ManifestDigest = "rehearsal", true, "fixture-site", strings.Repeat("d", 64), manifestDigest(m)
	target, source := newSecrets(t), newSecrets(t)
	sourceKey := "source-fixture"
	if legacy {
		sourceKey = "target-fixture"
	}
	sourceV, err := source.Set(m.App, "DATA_KEY", sourceKey)
	if err != nil {
		t.Fatal(err)
	}
	targetV, err := target.Set(m.App, "DATA_KEY", "target-fixture")
	if err != nil {
		t.Fatal(err)
	}
	const password = "fixture-backup-password"
	if _, _, err := integration.Set(target, integration.StorageName, map[string]string{"kind": "s3", "endpoint": "https://storage.example.test", "key_id": "fixture", "key": "fixture", "bucket_prefix": "fixture", "password": password}); err != nil {
		t.Fatal(err)
	}
	rawManifest, _ := json.Marshal(m)
	rev := state.Revision{App: m.App, ID: "source", Manifest: rawManifest, SecretsVersion: sourceV}
	fake := dockertest.New(t)
	var payload bool
	fake.OnCreate = func(c dockertest.Container) {
		if len(c.Cmd) == 0 {
			return
		}
		fake.Update(c.Name, func(c *dockertest.Container) {
			switch c.Cmd[0] {
			case "snapshots":
				c.ExitAfter = 1
				c.Logs = `[{"id":"` + h.Snapshot + `","summary":{"total_bytes_processed":3}}]`
			case "restore":
				c.ExitAfter = 1
				c.Logs = `{"message_type":"summary","files_restored":2}`
				for _, bind := range c.HostConfig.Binds {
					if strings.Contains(bind, ":/data/volumes/") {
						payload = true
					}
					if stage, ok := strings.CutSuffix(bind, ":/data"); ok {
						if err := os.WriteFile(filepath.Join(stage, "manifest.json"), rawManifest, 0o600); err != nil {
							t.Error(err)
						}
						var err error
						if legacy {
							err = writeRecoveryJSON(filepath.Join(stage, appBackupProvenanceFile), newAppBackupProvenance(rev, time.Now()))
						} else {
							err = writeAppBackupProvenance(stage, rev, time.Now(), source, password)
						}
						if err != nil {
							t.Error(err)
						}
					}
				}
			}
		})
	}
	run := MoveTest{Deploy: Deploy{Store: store, Secrets: target, StateDir: filepath.Dir(store.Path())}, Hostname: func() string { return "target" }}
	input := MoveStageInput{Source: dir, Revision: "test-" + MoveTargetRevision(h), Handoff: h}
	raw, _ := json.Marshal(input)
	plan, err := run.Plan(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range plan.Steps {
		err := step.Apply(ctx, io.Discard)
		if err != nil && strings.Contains(err.Error(), "original secrets") {
			if payload {
				t.Fatalf("move checked keys after a data write or accepted mismatched keys: payload %v, error %v", payload, err)
			}
			for _, call := range fake.Calls() {
				if strings.Contains(call, "/volumes/create") {
					t.Fatal("move created a scratch volume before verifying its source keys")
				}
			}
			if current, err := target.Current(m.App); err != nil || current != targetV {
				t.Fatal("move changed the target secret version before verifying the source keys", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", step.Name, err)
		}
		if current, err := target.Current(m.App); err != nil || current != targetV {
			t.Fatal("move changed the target secret version before verifying the source keys", err)
		}
	}
	t.Fatal("move rehearsal omitted restore")
}

func TestAppRestoreHoldsWriterLockDuringPinnedDataStep(t *testing.T) {
	r, _ := recoveryFixture(t)
	x := restoring{r: RestoreDef{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}, app: "hello", asked: "latest", staging: t.TempDir(), run: &backupRun{store: r.Store, app: "hello", kind: state.BackupRunRestore}}
	if err := writeRestoreSnapshot(x.staging, &restic.Snapshot{ID: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	step := x.pinned(kernel.Step{Apply: func(context.Context, io.Writer) error {
		// A conflicting secret command attempts its ordinary read/write gate.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		unlock, err := AcquireDataAccess(ctx, r.Store.Path(), x.app)
		if err == nil {
			unlock()
			t.Fatal("a secret writer could change checked keys while the data step was applying")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		return nil
	}})
	if err := step.Apply(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
}

// Freeze the representation read by other hosts and future releases. This
// capture was calculated independently from the JSON and PBKDF2 inputs.
func TestAppRestoreReadsV1KeyEvidence(t *testing.T) {
	p := appBackupProvenance{Format: 1, App: "site", Revision: "revision", SecretsVersion: 3, ManifestSHA256: strings.Repeat("a", 64), CapturedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	const want = "a3ebedfba22e336ce336f0fda787e63d72007cf77f8d6855302376fb18f9246a"
	got, err := p.keyMAC("fixture-password", map[string]string{"DATA_KEY": "fixture-value"})
	if err != nil || got != want {
		t.Fatalf("v1 restore evidence changed: %v", err)
	}
}
