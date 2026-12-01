package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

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

func TestRecoveryChecksAppCaptureAgainstResealedSourceKeys(t *testing.T) {
	r, source := recoveryFixture(t)
	in := recoveryInput(false)
	x := machineRecovering{r: r, in: in, dir: RecoveryDirectory(r.StateDir, in.ID)}
	source.Dir = filepath.Join(x.stage(), "secrets")
	const repoPassword = "fixture-backup-password"
	if _, _, err := integration.Set(source, integration.StorageName, map[string]string{"kind": "s3", "endpoint": "https://storage.example.test", "key_id": "fixture", "key": "fixture", "bucket_prefix": "source", "password": repoPassword}); err != nil {
		t.Fatal(err)
	}
	version, err := source.Set("hello", "DATA_KEY", "sealed-source-value")
	if err != nil {
		t.Fatal(err)
	}
	m := recoveryManifest()
	w := m.Workloads["web"]
	w.Secrets = []string{"DATA_KEY"}
	m.Workloads["web"] = w
	m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"files": {}}}
	body, _ := json.Marshal(m)
	rev := state.Revision{App: m.App, ID: "pinned", SecretsVersion: version, Manifest: body}
	key, err := os.ReadFile(source.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	x.in.IdentitySHA256, err = SealRecoveryIdentity(r.Secrets, r.StateDir, in.ID, bytes.NewReader(key))
	if err != nil {
		t.Fatal(err)
	}
	p := newAppBackupProvenance(rev, time.Now().UTC())
	rec := machineRecoveryRecord{Input: x.in, Catalog: machineRecoveryCatalog{Revisions: []state.Revision{rev}, AppData: map[string]appBackupProvenance{}}}
	for _, tc := range []struct {
		value     string
		wantReady bool
	}{{"foreign-source-key", false}, {"sealed-source-value", true}} {
		mac, err := snapshotSecretMAC(p, []string{"DATA_KEY"}, map[string]string{"DATA_KEY": tc.value}, repoPassword)
		if err != nil {
			t.Fatal(err)
		}
		// Decode the actual JSON exchanged with a portable capture writer.
		p.SecretMAC = hex.EncodeToString(mac)
		wire, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var recorded appBackupProvenance
		if err := json.Unmarshal(wire, &recorded); err != nil {
			t.Fatal(err)
		}
		rec.Catalog.AppData[m.App] = recorded
		if err := x.save(&rec); err != nil {
			t.Fatal(err)
		}
		err = x.reseal(context.Background(), io.Discard)
		if tc.wantReady && err != nil || !tc.wantReady && (err == nil || !strings.Contains(err.Error(), "do not match the snapshot")) {
			t.Fatalf("recovery key check (want ready %v): %v", tc.wantReady, err)
		}
		got, err := x.load()
		if err != nil || got.SecretsReady != tc.wantReady || got.ResourcesClaimed || got.StateInstalled {
			t.Fatalf("unexpected recovery progress (want ready %v): %v", tc.wantReady, err)
		}
		if current, err := r.Secrets.Current(m.App); err != nil || current != 0 {
			t.Fatal("verification installed target secrets")
		}
	}
}
