package app

import (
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
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/state"
)

func restoreProvenanceFixture(t *testing.T) (*restoring, state.Revision) {
	t.Helper()
	r, _ := recoveryFixture(t)
	m := recoveryManifest()
	web := m.Workloads["web"]
	web.Secrets = []string{"ENCRYPTION_KEY"}
	m.Workloads["web"] = web
	m.Data = &manifest.Data{Volumes: map[string]manifest.Volume{"uploads": {}}}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.Secrets.Set(m.App, "ENCRYPTION_KEY", "fixture-original")
	if err != nil {
		t.Fatal(err)
	}
	rev := state.Revision{App: m.App, ID: "fixture-revision", SecretsVersion: v, Manifest: body, CreatedAt: time.Now().Add(-time.Hour)}
	x := &restoring{r: RestoreDef{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}, app: m.App, staging: t.TempDir(),
		run: &backupRun{store: r.Store, app: m.App, kind: state.BackupRunRestore}}
	if err := os.WriteFile(filepath.Join(x.staging, "manifest.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	return x, rev
}

// Someone who wants a deployed app's data back meets this refusal first, and
// does what it says. By the time a restore refuses the backup for want of the
// secrets it is checked against, the data and the secrets are gone, so the way
// it names has to end in a restore, on a machine that runs other apps too.
func TestTheAdviceOfARefusedRestoreEndsInOne(t *testing.T) {
	ctx := context.Background()
	dockertest.New(t)
	x, rev := restoreProvenanceFixture(t)
	setStorage(t, x.r.Secrets, "helios", "key-one")
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, "fixture"); err != nil {
		t.Fatal(err)
	}
	rev.Status = state.RevisionActive
	if err := x.r.Store.SaveRevision(ctx, rev); err != nil {
		t.Fatal(err)
	}
	seedApp(t, x.r.Store, "blog")
	if _, err := x.manifest(ctx); err != nil {
		t.Fatalf("the backup can't be restored to begin with: %v", err)
	}

	_, err := x.r.Plan(ctx, json.RawMessage(`{"app":"`+x.app+`"}`))
	if err == nil {
		t.Fatal("a deployed app was restored over")
	}
	refusal := err.Error()
	r := Remove{Store: x.r.Store, Secrets: x.r.Secrets, StateDir: x.r.StateDir}
	var sealed string
	type command struct {
		line string
		run  func()
	}
	commands := []command{
		{"helios move secrets " + x.app + " --to $(helios secret recipient)", func() {
			recipient, _, _, err := x.r.Secrets.EnsureKey()
			if err != nil {
				t.Fatal(err)
			}
			if sealed, err = x.r.Secrets.ExportBundle(x.app, recipient); err != nil {
				t.Fatal(err)
			}
		}},
		{"helios remove " + x.app + " --data", func() { remove(t, r, RemoveInput{App: x.app, Data: true}) }},
		{"helios move secrets " + x.app + " --accept", func() {
			if _, err := x.r.Secrets.ImportBundle(x.app, strings.NewReader(sealed)); err != nil {
				t.Fatal(err)
			}
		}},
	}
	slices.SortFunc(commands, func(a, b command) int {
		return strings.Index(refusal, a.line) - strings.Index(refusal, b.line)
	})
	for _, c := range commands {
		if strings.Contains(refusal, c.line) {
			c.run()
		}
	}
	if _, err := x.manifest(ctx); err != nil {
		t.Errorf("doing what the refusal says ends in %v\nit says: %s", err, refusal)
	}
	// A machine backup keeps the secrets, and this machine can't be recovered
	// from it while it runs an app.
	if err := (RecoverMachine{Store: x.r.Store, Secrets: x.r.Secrets}).cleanTarget(ctx); err == nil {
		t.Error("a machine with an app is a clean one")
	}
	for _, said := range []string{"helios backup helios", "recovered only onto a machine without apps", "within ten minutes", "from before helios 0.7.30", "helios drill " + x.app} {
		if !strings.Contains(refusal, said) {
			t.Errorf("the refusal doesn't say %q: %s", said, refusal)
		}
	}
}

// The removal takes the secrets that the app's backups are checked against, and
// says it before they are gone, with what keeps them.
func TestARemovalOfTheSecretsSaysWhatNeedsThem(t *testing.T) {
	ctx := context.Background()
	dockertest.New(t)
	x, rev := restoreProvenanceFixture(t)
	setStorage(t, x.r.Secrets, "helios", "key-one")
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, "fixture"); err != nil {
		t.Fatal(err)
	}
	rev.Status = state.RevisionActive
	if err := x.r.Store.SaveRevision(ctx, rev); err != nil {
		t.Fatal(err)
	}
	r := Remove{Store: x.r.Store, Secrets: x.r.Secrets, StateDir: x.r.StateDir}
	const warning = "sealed secrets (no backup of the app can be restored without them: to restore one on this machine, carry them over first as helios restore --help shows; a machine backup, helios backup helios, keeps them for a machine without apps)"
	for _, in := range []RemoveInput{{App: x.app, Secrets: true}, {App: x.app, Data: true}} {
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.Plan(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		if text := planText(plan); !strings.Contains(text, warning) {
			t.Errorf("the plan doesn't warn about the secrets:\n%s", text)
		}
	}
	// The warning is true: this is all it takes.
	remove(t, r, RemoveInput{App: x.app, Data: true})
	if _, err := x.manifest(ctx); err == nil || !strings.Contains(err.Error(), "ENCRYPTION_KEY") {
		t.Fatalf("the backup is restored without its secrets: %v", err)
	}
}

// An app that declares no secret, no database and no object store has backups
// that a restore checks against nothing. Neither its removal nor the refused
// restore sends anyone off to save what isn't there. Any revision on record can
// be the one a backup was made of, so an earlier one that had a secret counts.
func TestOnlyAnAppWithSecretsIsWarnedOfLosingThem(t *testing.T) {
	ctx := context.Background()
	wiki := keeping(t, "wiki", `{"volumes":{"pages":{}}}`)
	if err := requireRestoreSecrets(newSecrets(t), wiki); err != nil {
		t.Fatalf("a restore of it asks for secrets: %v", err)
	}
	earlier := keeping(t, "wiki", `{"volumes":{"pages":{}}}`)
	work := earlier.Workloads["work"]
	work.Secrets = []string{"TOKEN"}
	earlier.Workloads["work"] = work
	for _, had := range []bool{false, true} {
		t.Run(map[bool]string{false: "it never had any", true: "an earlier revision had one"}[had], func(t *testing.T) {
			dockertest.New(t)
			store, sec := releaseTestStore(t), newSecrets(t)
			saveAs(t, store, wiki, state.RevisionActive)
			if had {
				saveAs(t, store, earlier, state.RevisionRetired)
			}
			_, err := RestoreDef{Store: store, Secrets: sec, StateDir: t.TempDir()}.Plan(ctx, json.RawMessage(`{"app":"wiki"}`))
			if err == nil || !strings.Contains(err.Error(), "helios remove wiki --data") || !strings.Contains(err.Error(), "helios drill wiki") {
				t.Fatalf("the refused restore: %v", err)
			}
			if warned := strings.Contains(err.Error(), "secrets"); warned != had {
				t.Errorf("the refused restore speaks of secrets: %t, want %t: %v", warned, had, err)
			}
			for _, in := range []string{`{"app":"wiki","data":true}`, `{"app":"wiki","secrets":true}`} {
				plan, err := Remove{Store: store, Secrets: sec, StateDir: t.TempDir()}.Plan(ctx, json.RawMessage(in))
				if err != nil {
					t.Fatal(err)
				}
				if warned := strings.Contains(planText(plan), "restored without them"); warned != had {
					t.Errorf("%s warns of the secrets: %t, want %t:\n%s", in, warned, had, planText(plan))
				}
			}
		})
	}
}

func TestRestoreRejectsLegacySnapshotBeforeCompletingResumedRestore(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	if err := writeRecoveryJSON(filepath.Join(x.staging, appBackupProvenanceFile), newAppBackupProvenance(rev, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreSnapshot(x.staging, &restic.Snapshot{ID: strings.Repeat("a", 64)}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.manifest(context.Background()); err == nil {
		t.Error("secret names and the source version number admitted a legacy snapshot")
	}
	err := x.pinned(x.doneStep()).Apply(context.Background(), io.Discard)
	if err == nil {
		t.Fatal("resumed restore recorded success without the original value proof")
	}
}

func TestRestoreChecksOriginalPinnedValuesAcrossMachinesAndOnReplay(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	const password = "same-backup-password"
	source := x.r.Secrets
	if _, err := source.Set(x.app, "ENCRYPTION_KEY", "fixture-rotation"); err != nil {
		t.Fatal(err)
	}
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), source, password); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(x.staging, appBackupProvenanceFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "fixture-original") || strings.Contains(string(data), "fixture-rotation") || strings.Contains(string(data), password) {
		t.Fatal("private snapshot metadata contains a credential")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("snapshot metadata is not owner-private")
	}
	target, _ := recoveryFixture(t)
	x.r.Secrets = target.Secrets
	if v, err := target.Secrets.Set(x.app, "ENCRYPTION_KEY", "fixture-rotation"); err != nil || v != rev.SecretsVersion {
		t.Fatalf("fixture needs equal source and destination version numbers: %v", err)
	}
	if _, err := x.manifest(context.Background()); err == nil || strings.Contains(err.Error(), "fixture-rotation") || strings.Contains(err.Error(), string(data)) {
		t.Fatal("equal version numbers and a rotated value must fail privately")
	}
	if _, err := target.Secrets.Set(x.app, "ENCRYPTION_KEY", "fixture-original"); err != nil {
		t.Fatal(err)
	}
	v, err := target.Secrets.Set(x.app, "UNRELATED", "target-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.manifest(context.Background()); err != nil {
		t.Fatal("matching original value at a different local version:", err)
	}
	if _, err := target.Secrets.Remove(x.app, "ENCRYPTION_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreSnapshot(x.staging, &restic.Snapshot{ID: strings.Repeat("a", 64)}, ""); err != nil {
		t.Fatal(err)
	}
	for _, step := range []kernel.Step{x.volumesStep(), x.databaseStep(), x.doneStep()} {
		if err := x.pinned(step).Apply(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "original secrets") {
			t.Fatalf("%s did not refuse the missing original before using staged data: %v", step.Name, err)
		}
	}
	if current, err := target.Secrets.Current(x.app); err != nil || current != v+1 {
		t.Fatalf("restore wrote a new secret version: %d, %v", current, err)
	}
}

func TestPortableRestoreRequiresThePasswordUsedAtCapture(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	storage, err := integration.LoadStorage(x.r.Secrets)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, storage.Password); err != nil {
		t.Fatal(err)
	}

	const rotated = "rotated-fixture-password"
	if _, _, err := integration.Set(x.r.Secrets, integration.StorageName, map[string]string{"password": rotated}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.manifest(context.Background()); err == nil || !strings.Contains(err.Error(), "storage backup password") {
		t.Fatalf("old capture with the rotated password: %v", err)
	}
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, rotated); err != nil {
		t.Fatal(err)
	}
	if _, err := x.manifest(context.Background()); err != nil {
		t.Fatalf("fresh capture with the rotated password: %v", err)
	}
}

func TestRestoreComparesServiceCredentialsAndRebuiltDerivedValues(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	var m manifest.Manifest
	if err := json.Unmarshal(rev.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	m.Secrets = &manifest.Secrets{Generate: map[string]string{"MODE": "value:fixture", "TOKEN": "hex:16"},
		Derive: map[string]string{"ENCRYPTION_KEY": "{sha256:EXTERNAL}", "DSN": "{MODE}/{DATABASE_URL}"}}
	m.Data.Postgres = &manifest.Postgres{Version: "16", Secrets: []string{"DSN"}}
	m.Data.Objects = &manifest.Objects{}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	rev.Manifest = body
	if err := os.WriteFile(filepath.Join(x.staging, "manifest.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{"TOKEN": "synthetic-generated", "EXTERNAL": "synthetic-input", postgresPasswordName: "fixture-pg",
		ObjectsPasswordName: "fixture-objects", ObjectsUserName: "fixture-account"}
	source := newSecrets(t)
	sourceValues, err := restoreSecretValues(&m, base)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range sourceValues {
		rev.SecretsVersion, err = source.Set(m.App, name, value)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), source, "same-backup-password"); err != nil {
		t.Fatal(err)
	}
	// The ordinary fixture already holds a value for ENCRYPTION_KEY. In
	// this manifest it is derived, so test both absence and a stale value.
	if _, err := x.r.Secrets.Remove(m.App, "ENCRYPTION_KEY"); err != nil {
		t.Fatal(err)
	}
	for name, value := range base {
		if _, err := x.r.Secrets.Set(m.App, name, value); err != nil {
			t.Fatal(err)
		}
	}
	_, values, err := x.inputs(context.Background())
	if err != nil || values["DSN"] != sourceValues["DSN"] || values["ENCRYPTION_KEY"] != sourceValues["ENCRYPTION_KEY"] {
		t.Fatalf("database initialization did not receive verified derived values: %v", err)
	}
	for _, name := range []string{"TOKEN", "EXTERNAL", postgresPasswordName, ObjectsPasswordName, ObjectsUserName, "MODE", DatabaseURLName, "ENCRYPTION_KEY"} {
		if _, err := x.r.Secrets.Set(m.App, name, "other-fixture"); err != nil {
			t.Fatal(err)
		}
		if _, err := x.manifest(context.Background()); err == nil {
			t.Errorf("accepted changed %s", name)
		}
		if value, ok := base[name]; ok {
			if _, err := x.r.Secrets.Set(m.App, name, value); err != nil {
				t.Fatal(err)
			}
		} else if _, err := x.r.Secrets.Remove(m.App, name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestoreFetchChecksPrivateSnapshotMetadataBeforeVolumeCreation(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, "same-backup-password"); err != nil {
		t.Fatal(err)
	}
	metadata, err := os.ReadFile(filepath.Join(x.staging, appBackupProvenanceFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.r.Secrets.Set(x.app, "ENCRYPTION_KEY", "fixture-replacement"); err != nil {
		t.Fatal(err)
	}
	snapshot := strings.Repeat("a", 64)
	fake := dockertest.New(t)
	sawMetadata := false
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			switch c.Cmd[0] {
			case "snapshots":
				c.Logs = snapshotList(snapshot, `{"total_bytes_processed":1}`)
			case "restore":
				if c.Cmd[1] != snapshot {
					t.Errorf("fetch did not use the resolved snapshot ID")
				}
				if !slices.Contains(c.Cmd, restic.DataRoot+"/"+appBackupProvenanceFile) {
					t.Error("fetch omitted private metadata")
					return
				}
				sawMetadata = true
				for _, bind := range c.HostConfig.Binds {
					if dir, ok := strings.CutSuffix(bind, ":"+restic.DataRoot); ok {
						if err := os.WriteFile(filepath.Join(dir, "manifest.json"), rev.Manifest, 0600); err != nil {
							t.Error(err)
						}
						if err := os.WriteFile(filepath.Join(dir, appBackupProvenanceFile), metadata, 0600); err != nil {
							t.Error(err)
						}
					}
				}
				c.Logs = `{"message_type":"summary","files_restored":2}`
			}
		})
	}
	raw, _ := json.Marshal(RestoreInput{App: x.app, Snapshot: snapshot[:12]})
	plan, err := x.r.Plan(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = plan.Steps[0].Apply(context.Background(), &out)
	if !sawMetadata || err == nil || !strings.Contains(err.Error(), "do not match") || len(fake.VolumeNames()) != 0 {
		t.Fatalf("fetch did not reject the wrong key before volume creation: %v", err)
	}
	run, err := x.r.Store.LastBackupRun(context.Background(), x.app, state.BackupRunRestore)
	if err != nil || run == nil || run.OK {
		t.Fatalf("failed restore was not recorded: %v", err)
	}
	for _, secret := range []string{"fixture-replacement", "fixture-original", "same-backup-password"} {
		if strings.Contains(out.String()+run.Error, secret) {
			t.Fatal("restore disclosed a credential")
		}
	}
}

func TestRestoreRechecksSnapshotManifestWhenSecretDeclarationsChange(t *testing.T) {
	x, rev := restoreProvenanceFixture(t)
	if err := writeAppBackupProvenance(x.staging, rev, time.Now(), x.r.Secrets, "same-backup-password"); err != nil {
		t.Fatal(err)
	}
	m, err := x.manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	web := m.Workloads["web"]
	web.Secrets = nil
	m.Workloads["web"] = web
	if err := writeRecoveryJSON(filepath.Join(x.staging, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	if _, err := x.manifest(context.Background()); err == nil {
		t.Fatal("a changed staged manifest dropped the original secret check")
	}
}
