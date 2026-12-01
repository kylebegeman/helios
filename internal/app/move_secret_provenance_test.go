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

	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
	"gopkg.in/yaml.v3"
)

func serveMoveSnapshotMetadata(t *testing.T, fake *dockertest.Server, h Handoff, rawManifest []byte, src *secrets.Store, original int, password string) func(string) {
	t.Helper()
	rev := state.Revision{App: h.App, ID: h.Revision, Manifest: rawManifest, SecretsVersion: original, CreatedAt: time.Now().Add(-time.Hour)}
	captured := t.TempDir()
	if err := os.WriteFile(filepath.Join(captured, "manifest.json"), rawManifest, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAppBackupProvenance(captured, rev, time.Now(), src, password); err != nil {
		t.Fatal(err)
	}
	metadata, err := os.ReadFile(filepath.Join(captured, appBackupProvenanceFile))
	if err != nil {
		t.Fatal(err)
	}
	stageFiles := func(dest string) {
		if err := os.MkdirAll(dest, 0700); err != nil {
			t.Error(err)
			return
		}
		if err := os.WriteFile(filepath.Join(dest, "manifest.json"), rawManifest, 0600); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(dest, appBackupProvenanceFile), metadata, 0600); err != nil {
			t.Error(err)
		}
	}
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			if c.Cmd[0] == "snapshots" {
				c.Logs = `[{"id":"` + h.Snapshot + `"}]`
			}
			if c.Cmd[0] == "restore" {
				if c.Cmd[1] != h.Snapshot {
					t.Error("read credentials from a different snapshot")
				}
				for _, bind := range c.HostConfig.Binds {
					if dest, ok := strings.CutSuffix(bind, ":"+restic.DataRoot); ok {
						stageFiles(dest)
					}
				}
				c.Logs = `{"message_type":"summary","files_restored":2}`
			}
		})
	}
	return stageFiles
}

func TestMoveRefusesWrongOriginalSecretBeforePinningRehearsalOrStage(t *testing.T) {
	for _, phase := range []string{"rehearsal", "final"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			store, m, h, dir := safeMoveFixture(t)
			m.Secrets = &manifest.Secrets{Generate: map[string]string{"TOKEN": "hex:16"}}
			m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
			body, _ := yaml.Marshal(m)
			if err := os.WriteFile(filepath.Join(dir, manifest.FileName), body, 0600); err != nil {
				t.Fatal(err)
			}
			h.Phase, h.HasData, h.Bucket, h.Snapshot, h.ManifestDigest = phase, true, "fixture-site", strings.Repeat("a", 64), manifestDigest(m)
			deploy := Deploy{Store: store, Secrets: newSecrets(t), StateDir: filepath.Dir(store.Path())}
			if _, _, err := integration.Set(deploy.Secrets, integration.StorageName, map[string]string{"kind": "s3", "endpoint": "https://storage.example.test", "bucket_prefix": "fixture", "key_id": "fixture", "key": "fixture", "password": "fixture-password"}); err != nil {
				t.Fatal(err)
			}
			src := newSecrets(t)
			original, err := src.Set(m.App, "TOKEN", "fixture-original")
			if err != nil {
				t.Fatal(err)
			}
			v, err := deploy.Secrets.Set(m.App, "TOKEN", "fixture-wrong")
			if err != nil {
				t.Fatal(err)
			}
			rawManifest, _ := json.Marshal(m)
			fake := dockertest.New(t)
			stageFiles := serveMoveSnapshotMetadata(t, fake, h, rawManifest, src, original, "fixture-password")
			id := MoveTargetRevision(h)
			raw, _ := json.Marshal(MoveStageInput{Source: dir, Revision: id, Handoff: h})
			var plan *kernel.Plan
			if phase == "rehearsal" {
				plan, err = (MoveTest{Deploy: deploy, Hostname: func() string { return h.To }}).Plan(ctx, raw)
			} else {
				plan, err = (MoveStage{Deploy: deploy, Hostname: func() string { return h.To }}).Plan(ctx, raw)
				staging := filepath.Join(deploy.StateDir, "moves", m.App, "restore")
				stageFiles(staging)
				if err := writeRestoreSnapshot(staging, &restic.Snapshot{ID: h.Snapshot}, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveRevision(ctx, state.Revision{App: m.App, ID: id, Manifest: rawManifest, Status: state.RevisionFailed, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			observed := false
			for _, step := range plan.Steps {
				if phase == "rehearsal" && step.Name != "verify-source-keys" || phase == "final" && step.Name != "secrets" {
					continue
				}
				observed = true
				err := step.Apply(ctx, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "do not match") {
					t.Errorf("accepted wrong original or failed for another reason: %v", err)
				}
			}
			if !observed {
				t.Fatal("missing pin step")
			}
			if current, err := deploy.Secrets.Current(m.App); err != nil || current != v {
				t.Fatalf("failed proof wrote a secret version: %v", err)
			}
			candidate, err := store.GetRevision(ctx, m.App, id)
			if err != nil || candidate.SecretsVersion != 0 {
				t.Fatalf("failed proof pinned the wrong candidate: %v", err)
			}
		})
	}
}

func TestMoveRehearsalChecksTheSourceRevisionEvenWithoutSecrets(t *testing.T) {
	for _, tc := range []struct{ name, failure string }{
		{"matching source", ""},
		{"different source revision", "another source revision"},
		{"snapshot outside app inventory", "was not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, m, h, dir := safeMoveFixture(t)
			m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
			data, err := yaml.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, manifest.FileName), data, 0600); err != nil {
				t.Fatal(err)
			}
			h.Phase, h.HasData, h.Bucket, h.Snapshot, h.ManifestDigest = "rehearsal", true, "fixture-site", strings.Repeat("a", 64), manifestDigest(m)
			sec := newSecrets(t)
			if _, _, err := integration.Set(sec, integration.StorageName, map[string]string{"kind": "s3", "endpoint": "https://storage.example.test", "key_id": "fixture", "key": "fixture", "bucket_prefix": "fixture", "password": "fixture"}); err != nil {
				t.Fatal(err)
			}
			archived := h
			switch tc.name {
			case "different source revision":
				archived.Revision = "other-source"
			case "snapshot outside app inventory":
				archived.Snapshot = strings.Repeat("b", 64)
			}
			rawManifest, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			fake := dockertest.New(t)
			serveMoveSnapshotMetadata(t, fake, archived, rawManifest, sec, 0, "fixture")
			rehearsal := MoveTest{Deploy: Deploy{Store: store, Secrets: sec, StateDir: filepath.Dir(store.Path())}, Hostname: func() string { return h.To }}
			raw, _ := json.Marshal(MoveStageInput{Source: dir, Revision: MoveTargetRevision(h), Handoff: h})
			plan, err := rehearsal.Plan(t.Context(), raw)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range plan.Steps {
				if step.Name == "restore" {
					if tc.failure != "" {
						t.Fatal("accepted an unverified source before restoring the scratch volumes")
					}
					return
				}
				if err := step.Apply(t.Context(), io.Discard); err != nil {
					if tc.failure == "" || !strings.Contains(err.Error(), tc.failure) {
						t.Fatalf("%s: %v", step.Name, err)
					}
					return
				}
			}
			t.Fatal("rehearsal never reached its scratch restore")
		})
	}
}

func TestMoveCutoverChecksTheStagedVersionAgainstTheFinalCapture(t *testing.T) {
	ctx := context.Background()
	x, source := restoreProvenanceFixture(t)
	var m manifest.Manifest
	if err := json.Unmarshal(source.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	h := Handoff{App: m.App, From: "source", To: "target", Phase: "final", Migration: "move-0123456789abcdef", Revision: source.ID,
		ManifestDigest: manifestDigest(&m), HasData: true, Bucket: "target-hello", Snapshot: strings.Repeat("a", 64)}
	d := Deploy{Store: x.r.Store, Secrets: x.r.Secrets, StateDir: x.r.StateDir}
	id := MoveTargetRevision(h)
	target := state.Revision{App: m.App, ID: id, Status: revisionStaged, Manifest: source.Manifest, CreatedAt: time.Now()}
	var err error
	target.SecretsVersion, err = d.Secrets.Set(m.App, "ENCRYPTION_KEY", "fixture-target")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Secrets.Set(m.App, "ENCRYPTION_KEY", "fixture-original"); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.SaveRevision(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := saveMigration(d.Store.Path(), &migrationRecord{Role: "target", Phase: "staged", Handoff: h, TargetRevision: id}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(MoveCutoverInput{App: m.App, Revision: id, Migration: h.Migration, Snapshot: h.Snapshot})
	cutover := MoveCutover{Deploy: d}
	if _, err := cutover.Plan(ctx, raw); err == nil || !strings.Contains(err.Error(), "snapshot identity is missing") {
		t.Fatalf("cutover admitted a stage with no final snapshot pin: %v", err)
	}
	staging := finalMoveRestore(d, h).staging
	fake := dockertest.New(t)
	serveMoveSnapshotMetadata(t, fake, h, source.Manifest, d.Secrets, source.SecretsVersion, "same-backup-password")(staging)
	if err := writeRestoreSnapshot(staging, &restic.Snapshot{ID: h.Snapshot}, "earlier-stage-operation"); err != nil {
		t.Fatal(err)
	}
	if _, err := cutover.Plan(ctx, raw); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("cutover trusted current instead of the staged revision: %v", err)
	}
	target.SecretsVersion = source.SecretsVersion
	if err := d.Store.SaveRevision(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := cutover.Plan(ctx, raw); err != nil {
		t.Fatalf("cutover refused proven stage: %v", err)
	}
}
