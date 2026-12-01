package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/state"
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
