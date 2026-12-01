package artifactrefs

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/bootstrap"
	"github.com/kylebegeman/helios/internal/host"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/remote"
	"github.com/kylebegeman/helios/internal/state"
)

func journalFixture(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func operation(t *testing.T, s *state.Store, id, kind string, in any, finish time.Time) {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	err = s.CreateOperation(t.Context(), state.NewOperation{ID: id, Kind: kind, Target: "site", Input: raw, CreatedAt: time.Unix(1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if !finish.IsZero() {
		if err := s.Finish(t.Context(), id, state.Failed, "", nil, finish); err != nil {
			t.Fatal(err)
		}
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

type references map[string]string

func (r references) visit(path, reason string) error {
	r[path] = reason
	return nil
}

func TestJournalAndCheckpointReferenceWindows(t *testing.T) {
	s := journalFixture(t)
	since := time.Unix(1000000, 0)
	operation(t, s, "old-incomplete", app.DeployKind, app.DeployInput{Source: "/source", Restore: app.Restore{
		Postgres: "/dump", Volumes: map[string]string{"media": "/media", "assets": "/assets"},
	}}, time.Time{})
	if _, err := s.Claim(t.Context(), "old-incomplete", "owner", since, since.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	operation(t, s, "planned", app.RehearseKind, app.RehearseInput{Source: "/candidate"}, time.Time{})
	operation(t, s, "relative-markers", kernel.ExerciseKind, kernel.ExerciseInput{Dir: "relative-markers"}, time.Time{})
	operation(t, s, "relative-known-hosts", bootstrap.Kind, bootstrap.Input{TargetName: "fixture", Target: remote.Target{KnownHostsFile: "known_hosts"}}, time.Time{})
	operation(t, s, "at-cutoff", host.UpgradeKind, host.UpgradeInput{Path: "/expired"}, since)
	operation(t, s, "long-running", host.UpgradeKind, host.UpgradeInput{Path: "/binary"}, since.Add(time.Millisecond))
	// Put the source operation beyond the regular history page.
	for i := range 55 {
		operation(t, s, fmt.Sprintf("backup-%d", i), app.BackupKind, app.BackupInput{App: "site"}, since.Add(time.Hour))
	}
	got := references{}
	if err := Journal(t.Context(), s.Path(), since, got.visit); err != nil {
		t.Fatal(err)
	}
	want := []string{"/assets", "/binary", "/candidate", "/dump", "/media", "/source"}
	if paths := slices.Sorted(maps.Keys(got)); !slices.Equal(paths, want) || !strings.Contains(got["/binary"], "recently finished") || !strings.Contains(got["/source"], "old-incomplete") {
		t.Fatalf("journal references %v", got)
	}
	checkpoints := filepath.Join(t.TempDir(), "checkpoints")
	checkpoint := filepath.Join(checkpoints, "state-snapshot.db")
	if err := s.Checkpoint(t.Context(), checkpoint); err != nil {
		t.Fatal(err)
	}
	got = references{}
	if err := Checkpoints(t.Context(), checkpoints, got.visit); err != nil {
		t.Fatal(err)
	}
	if paths := slices.Sorted(maps.Keys(got)); !slices.Equal(paths, []string{"/assets", "/candidate", "/dump", "/media", "/source"}) || !strings.Contains(got["/candidate"], "state-snapshot.db") {
		t.Fatalf("checkpoint references %v", got)
	}
	stop := errors.New("visitor stopped")
	if err := Journal(t.Context(), s.Path(), since, func(string, string) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("visitor result %v", err)
	}
}

func TestRecoveryReservationsAndTerminalMoveOwners(t *testing.T) {
	s := journalFixture(t)
	dir := filepath.Dir(s.Path())
	hash := strings.Repeat("a", 64)
	m := manifest.Manifest{App: "site", Workloads: map[string]manifest.Workload{"worker": {Kind: manifest.Worker, Image: "alpine"}}}
	deploy := app.DeployInput{Source: "/deployed", Revision: "rev-deploy", Restore: app.Restore{Postgres: "/reserved-dump", Volumes: map[string]string{"data": "/reserved-volume"}}}
	deployName := fmt.Sprintf("%x.json", sha256.Sum256([]byte(deploy.Source+"\x00"+deploy.Revision+"\x00"+deploy.Manifest)))
	deployManifest := m
	deployManifest.Data = &manifest.Data{Postgres: &manifest.Postgres{}, Volumes: map[string]manifest.Volume{"data": {}}}
	writeJSON(t, filepath.Join(dir, "builds", ".pending", deployName), map[string]any{
		"input": deploy, "manifest": deployManifest, "source_sha256": hash, "restore_pins": map[string]any{
			"postgres":    map[string]any{"path": "/reserved-dump", "sha256": hash},
			"volume-data": map[string]any{"path": "/reserved-volume", "sha256": hash},
		},
	})
	rehearse := app.RehearseInput{Source: "/rehearsal", Revision: "rev-rehearse"}
	rehearseName := fmt.Sprintf("%x.json", sha256.Sum256([]byte(rehearse.Source+"\x00"+rehearse.Revision)))
	writeJSON(t, filepath.Join(dir, "rehearsals", ".pending", rehearseName), map[string]any{
		"input": rehearse, "candidate": m, "active": state.Revision{App: m.App, ID: "previous"},
		"proof": app.RehearsalProof{App: m.App, Revision: rehearse.Revision, ActiveRevision: "previous", SourceSHA256: hash},
	})
	h := app.Handoff{App: m.App, Revision: "src-rev", From: "source", To: "destination", Phase: "rehearsal", Migration: "move-0123456789abcdef", ManifestDigest: hash}
	test := app.MoveStageInput{Handoff: h, Revision: "rev-test", Source: "/tested"}
	writeJSON(t, filepath.Join(dir, "moves", m.App, "tests", test.Revision+".json"), map[string]any{"input": test, "manifest": m})
	h.Phase = "final"
	stage := app.MoveStageInput{Handoff: h, Revision: "rev-stage", Source: "/staged"}
	old := time.Unix(100, 0)
	operation(t, s, "failed-stage", app.MoveStageKind, stage, old)
	stage.Source = "/different"
	stage.Revision = "other-rev"
	operation(t, s, "different-stage", app.MoveStageKind, stage, old)
	fence := map[string]any{"role": "target", "phase": "restoring", "target_revision": "rev-stage", "handoff": h}
	fencePath := filepath.Join(dir, "locks", m.App+".migration.json")
	writeJSON(t, fencePath, fence)
	got := references{}
	if err := Journal(t.Context(), s.Path(), old.Add(time.Hour), got.visit); err != nil {
		t.Fatal(err)
	}
	want := []string{"/deployed", "/rehearsal", "/reserved-dump", "/reserved-volume", "/staged", "/tested"}
	if paths := slices.Sorted(maps.Keys(got)); !slices.Equal(paths, want) || !strings.Contains(got["/staged"], "failed-stage") {
		t.Fatalf("reservation references %v", got)
	}
	fence["target_revision"] = "missing-rev"
	writeJSON(t, fencePath, fence)
	if err := Journal(t.Context(), s.Path(), old.Add(time.Hour), got.visit); err == nil || !strings.Contains(err.Error(), "no matching stage") {
		t.Fatalf("ownerless fence returned %v", err)
	}
	fence["phase"] = "staged"
	writeJSON(t, fencePath, fence)
	got = references{}
	if err := Journal(t.Context(), s.Path(), old.Add(time.Hour), got.visit); err != nil || got["/staged"] != "" {
		t.Fatalf("completed target staging: %v, %v", got, err)
	}
}

func TestDiscoveryRefusesMissingOrUnreadableRecords(t *testing.T) {
	s := journalFixture(t)
	dir := filepath.Dir(s.Path())
	missing := filepath.Join(dir, "absent")
	visit := func(string, string) error { return nil }
	if err := Journal(t.Context(), missing, time.Now(), visit); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing journal: %v", err)
	}
	if err := Checkpoints(t.Context(), missing, visit); err != nil {
		t.Fatalf("optional checkpoint directory: %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created the absent path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state-broken.db"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Checkpoints(t.Context(), dir, visit); err == nil {
		t.Fatal("corrupt checkpoint accepted")
	}
	if err := os.Symlink(missing, filepath.Join(dir, "builds")); err != nil {
		t.Fatal(err)
	}
	if err := Journal(t.Context(), s.Path(), time.Now(), visit); err == nil {
		t.Fatal("unreadable reservation directory accepted")
	}
	if err := os.Remove(filepath.Join(dir, "builds")); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, "builds", ".pending", "broken.json"), map[string]any{})
	if err := Journal(t.Context(), s.Path(), time.Now(), visit); err == nil {
		t.Fatal("empty recovery reservation accepted")
	}
}

func TestUnreadableOperationInput(t *testing.T) {
	for _, raw := range []string{`{`, `null`, `{"path":42}`, `{"path":"/binary","other_file":"/unknown"}`} {
		t.Run(raw, func(t *testing.T) {
			s := journalFixture(t)
			err := s.CreateOperation(t.Context(), state.NewOperation{ID: "unfinished", Kind: host.UpgradeKind, Input: json.RawMessage(raw)})
			if err != nil {
				t.Fatal(err)
			}
			if err := Journal(t.Context(), s.Path(), time.Now(), func(string, string) error { return nil }); err == nil {
				t.Fatal("invalid operation permitted collection")
			}
		})
	}
}
