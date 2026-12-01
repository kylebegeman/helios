package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

func recordLocalCapture(t *testing.T, s *state.Store, app, kind, id string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	run, err := s.StartBackupRun(ctx, app, kind, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishBackupRun(ctx, run, state.BackupRun{OK: true, Snapshot: id, SnapshotAt: at, FinishedAt: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
}

func TestAppRestoreLegacyNeedsLocalCaptureAndOriginalSealedVersion(t *testing.T) {
	ctx := context.Background()
	full := strings.Repeat("a", 64)
	for _, name := range []string{"local original", "rotated current", "same values renumbered", "only read here", "imported history", "only a prefix", "different revision", "recreated sealed version"} {
		t.Run(name, func(t *testing.T) {
			r, _ := recoveryFixture(t)
			m := recoveryManifest()
			m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
			w := m.Workloads["web"]
			w.Secrets = []string{"DATA_KEY"}
			m.Workloads["web"] = w
			body, _ := json.Marshal(m)
			v, err := r.Secrets.Set(m.App, "DATA_KEY", "original-value")
			if err != nil {
				t.Fatal(err)
			}
			captured := time.Now().UTC()
			rev := state.Revision{App: m.App, ID: "prior", Status: state.RevisionPrevious, CreatedAt: captured.Add(-time.Minute), Manifest: body, SecretsVersion: v}
			p := newAppBackupProvenance(rev, captured)
			kind, id := state.BackupRunBackup, full
			if name == "only read here" {
				kind = state.BackupRunRestore
			}
			if name == "only a prefix" {
				id = short(full)
			}
			if name == "different revision" {
				rev.ID = "other"
			}
			origin := r.Store
			if name == "imported history" {
				from, _ := recoveryFixture(t)
				origin = from.Store
			}
			if err := origin.SaveRevision(ctx, rev); err != nil {
				t.Fatal(err)
			}
			recordLocalCapture(t, origin, m.App, kind, id, captured)
			if name == "imported history" {
				if err := r.Store.ImportMachineRecovery(ctx, origin.Path(), "fixture-import", map[string]map[int]int{m.App: {v: v}}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if name == "recreated sealed version" {
				if err := r.Secrets.RemoveApp(m.App); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Secrets.Set(m.App, "DATA_KEY", "foreign-value!"); err != nil {
					t.Fatal(err)
				}
			}
			if name == "rotated current" || name == "same values renumbered" {
				value := "original-value"
				if name == "rotated current" {
					value = "rotated-value!"
				}
				if _, err := r.Secrets.Set(m.App, "DATA_KEY", value); err != nil {
					t.Fatal(err)
				}
			}
			stage := filepath.Join(r.StateDir, "restore", m.App)
			if err := writeRecoveryJSON(filepath.Join(stage, appBackupProvenanceFile), p); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, "manifest.json"), body, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeRestoreSnapshot(stage, &restic.Snapshot{ID: full, Time: captured}); err != nil {
				t.Fatal(err)
			}
			def := RestoreDef{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}
			raw, _ := json.Marshal(RestoreInput{App: m.App, Snapshot: full})
			plan, err := def.Plan(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			// A resume before database will perform the complete data preflight.
			err = plan.Steps[2].Apply(ctx, io.Discard)
			wantOK := name == "local original" || name == "same values renumbered"
			if (err == nil) != wantOK {
				t.Fatalf("legacy restore success = %v, want %v: %v", err == nil, wantOK, err)
			}
		})
	}
}

func TestAppRestoreLegacyMachineBackupChecksTheArchivedSecretCopy(t *testing.T) {
	ctx := context.Background()
	for _, mismatch := range []bool{false, true} {
		name := "original sealed copy"
		if mismatch {
			name = "differently keyed copy"
		}
		t.Run(name, func(t *testing.T) {
			r, _ := recoveryFixture(t)
			version, err := r.Secrets.Set("hello", "DATA_KEY", "original-value")
			if err != nil {
				t.Fatal(err)
			}
			size := restic.Size{Bytes: 64, Files: 1}
			activateApps(t, r, stagedApp{name: "hello", data: true, size: size})
			rev, err := r.Store.GetRevision(ctx, "hello", "active-code")
			if err != nil {
				t.Fatal(err)
			}
			var m manifest.Manifest
			if err := json.Unmarshal(rev.Manifest, &m); err != nil {
				t.Fatal(err)
			}
			w := m.Workloads["web"]
			w.Secrets = []string{"DATA_KEY"}
			m.Workloads["web"] = w
			rev.Manifest, _ = json.Marshal(m)
			rev.SecretsVersion = version
			if err := r.Store.SaveRevision(ctx, *rev); err != nil {
				t.Fatal(err)
			}
			stage := t.TempDir()
			if err := r.Store.BackupTo(ctx, filepath.Join(stage, "state.db")); err != nil {
				t.Fatal(err)
			}
			archived := secrets.Store{Dir: filepath.Join(stage, "secrets"), KeyPath: r.Secrets.KeyPath}
			if err := os.CopyFS(archived.Dir, os.DirFS(r.Secrets.Dir)); err != nil {
				t.Fatal(err)
			}
			if mismatch {
				if err := archived.RemoveApp("hello"); err != nil {
					t.Fatal(err)
				}
				if _, err := archived.Set("hello", "DATA_KEY", "changed-value!"); err != nil {
					t.Fatal(err)
				}
			}
			backedUpRepository(t, stage, *rev, size)
			roomToRestore(t)
			err = prepareCatalog(r, stage)
			if mismatch {
				if err == nil || !strings.Contains(err.Error(), "original secrets") {
					t.Fatalf("machine backup accepted a differently keyed archive: %v", err)
				}
			} else if err != nil {
				t.Fatalf("machine backup refused its local capture and keys: %v", err)
			}
		})
	}
}
