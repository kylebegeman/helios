package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

func seedApp(t *testing.T, store *state.Store, app string) {
	t.Helper()
	seedManifest(t, store, app, `{"app":"`+app+`","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"`+app+`.example.com"}]}}}`)
}

// seedPreview records a preview the way preview up derives one: the name
// alone doesn't make it one, its preview block does.
func seedPreview(t *testing.T, store *state.Store, app, of string) {
	t.Helper()
	seedManifest(t, store, app, `{"app":"`+app+`","preview":{"of":"`+of+`","branch":"nav"},"workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"`+app+`.example.com","auth":"loom"}]}}}`)
}

func seedManifest(t *testing.T, store *state.Store, app, manifest string) {
	t.Helper()
	rev := state.Revision{App: app, ID: "r1", Status: state.RevisionActive, Manifest: json.RawMessage(manifest), CreatedAt: time.Now().UTC()}
	if err := store.SaveRevision(context.Background(), rev); err != nil {
		t.Fatal(err)
	}
}

func TestRemovingWithDataForgetsTheSecrets(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedApp(t, store, "site")
	seedPreview(t, store, "site-pr-nav", "site")
	// Named like a preview, but not one.
	seedApp(t, store, "api-pr-tools")
	r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
	forget := func(in RemoveInput) string {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.Plan(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Steps[len(plan.Steps)-1].Change
	}
	if c := forget(RemoveInput{App: "site-pr-nav", Data: true}); !strings.Contains(c, "the secrets it was given as a preview") {
		t.Fatalf("a preview removed with its data keeps its secrets: %q", c)
	}
	if c := forget(RemoveInput{App: "site-pr-nav"}); strings.Contains(c, "secrets") {
		t.Fatalf("a preview kept for its data lost its secrets: %q", c)
	}
	if c := forget(RemoveInput{App: "api-pr-tools", Data: true}); strings.Contains(c, "as a preview") {
		t.Fatalf("an app named like a preview was taken for one: %q", c)
	}
	if c := forget(RemoveInput{App: "site", Data: true}); !strings.Contains(c, ", and its sealed secrets") {
		t.Fatalf("an app removed with its data kept the secrets that opened it: %q", c)
	}
	if c := forget(RemoveInput{App: "site"}); strings.Contains(c, "secrets") {
		t.Fatalf("an app removed without its data lost its secrets: %q", c)
	}
	if c := forget(RemoveInput{App: "site", Secrets: true}); !strings.Contains(c, ", and its sealed secrets") {
		t.Fatalf("--secrets was not honoured: %q", c)
	}
}

func TestForgettingAnAppClearsWhatTheMachineKeptForIt(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	seedApp(t, store, "hello")
	if err := store.SaveGitHook(ctx, state.GitHook{App: "hello", Repo: "r", Branch: "main", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	sec := newSecrets(t)
	hook, key, storage := "hook", "key", "storage"
	if _, err := sec.SetAll(integration.App, map[string]*string{integration.WebhookSecretName("hello"): &hook, integration.LegacyWebhookSecretName("hello"): &hook, integration.DeployKeyName("hello"): &key, "STORAGE_KEY": &storage}); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Set("hello", "API_KEY", "v"); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	for _, d := range []string{"backups/hello", "restore/hello", "drills/hello", "builds/hello", "backups/other"} {
		if err := os.MkdirAll(filepath.Join(stateDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := forgetApp(ctx, store, sec, stateDir, "hello", false, nil, &out); err != nil {
		t.Fatal(err)
	}
	if revs, _ := store.Revisions(ctx, "hello"); len(revs) != 0 {
		t.Fatalf("revisions survived: %+v", revs)
	}
	if h, _ := store.GitHookFor(ctx, "hello"); h != nil {
		t.Fatalf("the webhook survived: %+v", h)
	}
	for _, d := range []string{"backups/hello", "restore/hello", "drills/hello", "builds/hello"} {
		if _, err := os.Stat(filepath.Join(stateDir, d)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "backups/other")); err != nil {
		t.Fatalf("another app's directory went: %v", err)
	}
	own, _, err := sec.LoadCurrent(integration.App)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range integration.WebhookCredentialNames("hello") {
		if _, ok := own[name]; ok {
			t.Fatalf("webhook credential %s survived", name)
		}
	}
	if own["STORAGE_KEY"] != "storage" {
		t.Fatal("an integration credential went with the app")
	}
	if v, _, _ := sec.LoadCurrent("hello"); v["API_KEY"] != "v" {
		t.Fatalf("the app's secrets went unasked: %v", v)
	}
	if !strings.Contains(out.String(), "webhook secret and deploy key") {
		t.Fatalf("output: %q", out.String())
	}
	if err := forgetApp(ctx, store, sec, stateDir, "hello", true, nil, &out); err != nil {
		t.Fatal(err)
	}
	if current, _ := sec.Current("hello"); current != 0 {
		t.Fatalf("the app's secrets survived --secrets: version %d", current)
	}
}

// The machine as it was once loom and loom-runner had been removed without
// their data, and some of their volumes cleared by hand: secrets, a volume
// or two, networks and a staging directory, and no revision of either.
func TestWhatARemovedAppLeftCanGoWithItsData(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
	for _, v := range []string{"bedrock-loom-postgres", "bedrock-loom-files", "bedrock-loom.drill.files", "bedrock-loom-runner-state", "bedrock-loomy-files", "bedrock-edge-data", "bedrock-hello-postgres"} {
		fake.AddVolume(v, owned)
	}
	for _, n := range []string{"bedrock-loom", "bedrock.edge.loom", "bedrock-loom-runner", "bedrock-hello"} {
		fake.AddNetwork(n, owned)
	}
	fake.AddNetwork("bedrock-loom.drill", nil) // not bedrock's: no label
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedApp(t, store, "hello")
	sec := newSecrets(t)
	a, b := "a", "b"
	if _, err := sec.SetAll("loom", map[string]*string{"API_KEY": &a, "BEDROCK_POSTGRES_PASSWORD": &b}); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Set("loom-runner", "TOKEN", "t"); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	for _, d := range []string{"apps/loom/postgres-init", "builds/loom", "apps/loom-runner"} {
		if err := os.MkdirAll(filepath.Join(stateDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := Remove{Store: store, Secrets: sec, StateDir: stateDir}
	plan := func(in string) (*kernel.Plan, error) {
		return r.Plan(ctx, json.RawMessage(in))
	}

	if _, err := plan(`{"app":"loom"}`); err == nil || !strings.Contains(err.Error(), "sealed secrets (2 names)") || !strings.Contains(err.Error(), "helios remove loom --data") {
		t.Fatalf("without --data: %v", err)
	}
	if _, err := plan(`{"app":"loom","secrets":true}`); err == nil || !strings.Contains(err.Error(), "--data") {
		t.Fatalf("--secrets alone: %v", err)
	}
	if _, err := plan(`{"app":"gone","data":true}`); err == nil || !strings.Contains(err.Error(), "nothing of it is left") {
		t.Fatalf("an app that left nothing: %v", err)
	}
	for _, reserved := range []string{"edge", "bedrock", "../loom"} {
		if _, err := plan(`{"app":"` + reserved + `","data":true}`); err == nil || !strings.Contains(err.Error(), "isn't the name of an app") {
			t.Fatalf("%s: %v", reserved, err)
		}
	}
	// hello is still deployed, so its remove is the ordinary one.
	if p, err := plan(`{"app":"hello","data":true}`); err != nil || p.Steps[0].Name != "unroute" {
		t.Fatalf("a deployed app took the leftovers path: %v", err)
	}

	p, err := plan(`{"app":"loom","data":true}`)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "plan-remove-leftovers", strings.ReplaceAll(planText(p), stateDir, "<state>"))
	var out strings.Builder
	for _, st := range p.Steps {
		if err := st.Apply(ctx, &out); err != nil {
			t.Fatalf("%s: %v", st.Name, err)
		}
	}
	if got := strings.Join(fake.VolumeNames(), " "); got != "bedrock-edge-data bedrock-hello-postgres bedrock-loom-runner-state bedrock-loomy-files" {
		t.Fatalf("volumes left: %s", got)
	}
	if got := strings.Join(fake.NetworkNames(), " "); got != "bedrock-hello bedrock-loom-runner bedrock-loom.drill" {
		t.Fatalf("networks left: %s", got)
	}
	if v, _ := sec.Current("loom"); v != 0 {
		t.Fatalf("loom's secrets survived: version %d", v)
	}
	if v, _ := sec.Current("loom-runner"); v == 0 {
		t.Fatal("loom-runner's secrets went with loom's")
	}
	for _, d := range []string{"apps/loom", "builds/loom"} {
		if _, err := os.Stat(filepath.Join(stateDir, d)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "apps/loom-runner")); err != nil {
		t.Fatalf("loom-runner's directory went: %v", err)
	}
	if _, err := plan(`{"app":"loom","data":true}`); err == nil || !strings.Contains(err.Error(), "nothing of it is left") {
		t.Fatalf("a second purge found something: %v", err)
	}
}

// loom-runner was removed without its data and has no secrets, so only a
// record says that it was here. Its volume fits loom's name as well, and it
// has to outlive what loom left.
func TestARemovedAppsVolumeIsNotTakenForAnotherApps(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC()
	for name, record := range map[string]func(t *testing.T, store *state.Store) error{
		"a backup run": func(t *testing.T, store *state.Store) error {
			_, err := store.StartBackupRun(ctx, "loom-runner", state.BackupRunBackup, at)
			return err
		},
		"its bucket's tombstone": func(t *testing.T, store *state.Store) error {
			return store.RemoveAppLeavingTombstone(ctx, "loom-runner", "helios-loom-runner", "key:one", at)
		},
		// All that is left of an app that was never backed up is the removal
		// itself, as the kernel wrote it down.
		"the journal": func(t *testing.T, store *state.Store) error {
			seedManifest(t, store, "loom-runner", `{"app":"loom-runner","data":{"volumes":{"state":{}}},"workloads":{"work":{"kind":"worker","image":"x"}}}`)
			reg := kernel.Registry{}
			reg.Add(Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()})
			receipt, err := kernel.New(store, reg, "test").Run(ctx, RemoveKind, json.RawMessage(`{"app":"loom-runner"}`), func(kernel.Event) {})
			if err == nil && receipt.Status != state.Succeeded {
				err = errors.New(receipt.Error)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := dockertest.New(t)
			store := releaseTestStore(t)
			owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
			fake.AddVolume("bedrock-loom-files", owned)
			fake.AddVolume("bedrock-loom-runner-state", owned)
			if err := record(t, store); err != nil {
				t.Fatal(err)
			}
			remove(t, Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}, RemoveInput{App: "loom", Data: true})
			if got := strings.Join(fake.VolumeNames(), " "); got != "bedrock-loom-runner-state" {
				t.Fatalf("clearing what loom left leaves %q", got)
			}
		})
	}
}

// Going by the longer name keeps an app's data from being cleared with another's.
// It is a guess all the same: the volume can be the shorter-named app's own, and
// whoever clears that one's data believes it gone. So the volume is named, with
// the app it is left to and what clears it.
func TestAVolumeLeftToALongerNameIsSaid(t *testing.T) {
	ctx := context.Background()
	const volume = "bedrock-loom-runner-state"
	const stays = volume + " stays, because by its name it can be loom-runner's"
	const clears = stays + ": helios remove loom-runner --data clears what that app left"
	const deployed = stays + ", which is on this machine"
	for name, test := range map[string]struct {
		// runner is loom-runner's manifest when it is deployed. Otherwise only the
		// journal knows it.
		runner string
		files  bool
		says   string
	}{
		"nothing else is left":          {says: clears},
		"loom left more":                {files: true, says: clears},
		"loom-runner is deployed":       {runner: `{"app":"loom-runner","data":{"volumes":{"cache":{}}}}`, files: true, says: deployed},
		"loom-runner's manifest has it": {runner: `{"app":"loom-runner","data":{"volumes":{"state":{}}}}`, files: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := dockertest.New(t)
			store := releaseTestStore(t)
			owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
			fake.AddVolume(volume, owned)
			if test.files {
				fake.AddVolume("bedrock-loom-files", owned)
			}
			// Neither of these can be loom's by any reading.
			fake.AddVolume("bedrock-loomy-files", owned)
			fake.AddVolume("bedrock-loom-runner.drill.state", owned)
			seedManifest(t, store, "loomy", `{"app":"loomy"}`)
			if test.runner != "" {
				seedManifest(t, store, "loom-runner", test.runner)
			} else if err := store.CreateOperation(ctx, state.NewOperation{ID: "op-1", Kind: RemoveKind, Target: "loom-runner", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
			asked := func(in string) string {
				t.Helper()
				plan, err := r.Plan(ctx, json.RawMessage(in))
				if err != nil {
					return err.Error()
				}
				for _, step := range plan.Steps {
					if strings.Contains(step.Change, "bedrock-loom-runner") {
						t.Errorf("%s takes it: %s", step.Name, step.Change)
					}
				}
				return planText(plan)
			}
			for _, in := range []string{`{"app":"loom"}`, `{"app":"loom","data":true}`} {
				said := asked(in)
				if test.says == "" && strings.Contains(said, volume) || test.says != "" && (!strings.Contains(said, test.says) || strings.Contains(said, "helios remove loom-runner --data") != (test.says == clears)) {
					t.Errorf("%s: want %q in\n%s", in, test.says, said)
				}
				if strings.Contains(said, "loomy") || strings.Contains(said, "drill") {
					t.Errorf("%s speaks of a volume that can't be loom's:\n%s", in, said)
				}
			}
			if test.says != clears {
				return
			}
			// What it says is true.
			remove(t, r, RemoveInput{App: "loom-runner", Data: true})
			if left := strings.Join(fake.VolumeNames(), " "); strings.Contains(left, volume) {
				t.Errorf("helios remove loom-runner --data leaves %s", left)
			}
		})
	}
}

// The longer name is a guess. A manifest that names the volume is not, and it
// can be the shorter-named app's, in a revision kept only for its history.
func TestAVolumeThatAnotherAppsManifestNamesIsThatApps(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	store := releaseTestStore(t)
	owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
	for _, name := range []string{"bedrock-loom-runner-state", "bedrock-loom-runner-postgres", "bedrock-loom-runner-cache"} {
		fake.AddVolume(name, owned)
	}
	for i, m := range []string{`{"app":"loom","data":{"volumes":{"runner-state":{}}}}`, `{"app":"loom"}`} {
		status := []state.RevisionStatus{state.RevisionRetired, state.RevisionActive}[i]
		if err := store.SaveRevision(ctx, state.Revision{App: "loom", ID: string(status), Status: status, Manifest: json.RawMessage(m), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
	remove(t, r, RemoveInput{App: "loom-runner", Data: true})
	if got := strings.Join(fake.VolumeNames(), " "); got != "bedrock-loom-runner-state" {
		t.Fatalf("clearing what loom-runner left leaves %q", got)
	}
	// What the other app's manifest says has to be readable before anything of
	// it is taken for a leftover.
	if err := store.SaveRevision(ctx, state.Revision{App: "loom", ID: "damaged", Status: state.RevisionRetired, Manifest: json.RawMessage(`{"app":`), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Plan(ctx, json.RawMessage(`{"app":"loom-runner","data":true}`)); err == nil || !strings.Contains(err.Error(), "revision damaged of loom") {
		t.Fatalf("a manifest nobody can read says nothing about its volumes: %v", err)
	}
}

func TestRemovingDataIncludesVolumesFromRetiredAndFailedRevisions(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	for i, rev := range []state.Revision{
		{App: "site", ID: "retired-revision", Status: state.RevisionRetired, Manifest: json.RawMessage(`{"app":"site","data":{"volumes":{"old-files":{}}}}`)},
		{App: "site", ID: "failed-revision", Status: state.RevisionFailed, Manifest: json.RawMessage(`{"app":"site","data":{"volumes":{"failed-files":{}}}}`)},
		{App: "site", ID: "active-revision", Status: state.RevisionActive, Manifest: json.RawMessage(`{"app":"site","data":{"volumes":{"files":{}}}}`)},
	} {
		rev.CreatedAt = time.Now().Add(time.Duration(i) * time.Minute)
		if err := store.SaveRevision(ctx, rev); err != nil {
			t.Fatal(err)
		}
	}
	fake := dockertest.New(t)
	owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
	for _, name := range []string{"bedrock-site-files", "bedrock-site-old-files", "bedrock-site-failed-files", "bedrock-other-files"} {
		fake.AddVolume(name, owned)
	}
	plan, err := (Remove{Store: store, StateDir: t.TempDir()}).Plan(ctx, json.RawMessage(`{"app":"site","data":true}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range plan.Steps {
		if step.Name == "data" {
			if err := step.Apply(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := strings.Join(fake.VolumeNames(), " "); got != "bedrock-other-files" {
		t.Fatalf("data removal left historical volumes or touched another app: %s", got)
	}
}

func TestRemovingDataRefusesUnreadableHistoricalManifests(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	seedApp(t, store, "site")
	if err := store.SaveRevision(ctx, state.Revision{App: "site", ID: "old-revision", Status: state.RevisionRetired, Manifest: json.RawMessage(`{"broken":`), CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := (Remove{Store: store, StateDir: t.TempDir()}).Plan(ctx, json.RawMessage(`{"app":"site","data":true}`)); err == nil {
		t.Fatal("removal cannot identify historical data safely from a malformed manifest")
	}
}

// The record of a backup's pause names containers, and a removal takes those
// away. The record goes with them, or the next daemon start looks for them.
func TestARemovalTakesTheAppsBackupPauseWithIt(t *testing.T) {
	ctx := context.Background()
	pause := func(t *testing.T, store *state.Store, app string) string {
		t.Helper()
		file := quiesceFile(store.Path(), app)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := savePausedWriters(file, []pausedWriter{{ID: app + "-id", Name: "bedrock-" + app + "-web-r1"}}); err != nil {
			t.Fatal(err)
		}
		return file
	}
	for _, in := range []string{`{"app":"site"}`, `{"app":"site","data":true}`} {
		t.Run(in, func(t *testing.T) {
			fake := dockertest.New(t)
			store := releaseTestStore(t)
			seedApp(t, store, "site")
			seedApp(t, store, "blog")
			fake.Add(dockertest.Container{ID: "site-id", Name: "bedrock-site-web-r1", Labels: imageLabels("site", "web", "r1")})
			site, blog := pause(t, store, "site"), pause(t, store, "blog")
			r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
			plan, err := r.Plan(ctx, json.RawMessage(in))
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range plan.Steps {
				if err := step.Apply(ctx, io.Discard); err != nil {
					t.Fatalf("%s: %v", step.Name, err)
				}
				// Until its containers are gone, the record is what says that a
				// backup stopped them.
				if _, err := os.Stat(site); step.Name == "unroute" && err != nil {
					t.Fatalf("the record went before the container it names: %v", err)
				}
			}
			if _, err := os.Stat(site); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the removal left the pause of a container it took away: %v", err)
			}
			if _, err := os.Stat(blog); err != nil {
				t.Fatalf("another app's pause went: %v", err)
			}
		})
	}
	// An older helios left the record behind when it removed the app.
	t.Run("left behind", func(t *testing.T) {
		dockertest.New(t)
		store := releaseTestStore(t)
		file := pause(t, store, "site")
		r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
		if _, err := r.Plan(ctx, json.RawMessage(`{"app":"site"}`)); err == nil || !strings.Contains(err.Error(), "files the machine kept for it") {
			t.Fatalf("without --data: %v", err)
		}
		plan, err := r.Plan(ctx, json.RawMessage(`{"app":"site","data":true}`))
		if err != nil {
			t.Fatal(err)
		}
		if text := planText(plan); !strings.Contains(text, file) {
			t.Fatalf("the plan doesn't name %s:\n%s", file, text)
		}
		for _, step := range plan.Steps {
			if err := step.Apply(ctx, io.Discard); err != nil {
				t.Fatalf("%s: %v", step.Name, err)
			}
		}
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the record is still there: %v", err)
		}
	})
}

// A manifest can name an image helios built for another app. A cron workload
// has no container of it between runs, nor has a revision kept for rollback,
// so Docker lets the image go and only the record says who needs it.
func TestARemovalLeavesTheImagesAnotherAppRecords(t *testing.T) {
	ctx := context.Background()
	const stays = "image test/shared:latest stays: blog uses it"
	for name, recorded := range map[string]struct {
		ref    string
		status state.RevisionStatus
	}{
		"by digest": {"test/shared@sha256:shared", state.RevisionActive},
		"by tag":    {"test/shared:latest", state.RevisionPrevious},
		"by ID":     {"sha256:shared", state.RevisionRetired},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", core already gone"}[gone], func(t *testing.T) {
				fake := dockertest.New(t)
				exists := gcImageFixture(t, fake, map[string]map[string]string{
					"sha256:shared": imageLabels("core", "api", "r1"),
					"sha256:own":    imageLabels("core", "web", "r1"),
				})
				store := releaseTestStore(t)
				blog := state.Revision{App: "blog", ID: "r1", Status: recorded.status, Manifest: json.RawMessage(`{"app":"blog"}`), Images: map[string]string{"tick": recorded.ref}, CreatedAt: time.Now()}
				core := state.Revision{App: "core", ID: "r1", Status: state.RevisionActive, Manifest: json.RawMessage(`{"app":"core"}`), Images: map[string]string{"api": "test/shared@sha256:shared", "web": "test/own@sha256:own"}, CreatedAt: time.Now()}
				if err := store.SaveRevision(ctx, blog); err != nil {
					t.Fatal(err)
				}
				if !gone {
					if err := store.SaveRevision(ctx, core); err != nil {
						t.Fatal(err)
					}
				}
				r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
				raw := json.RawMessage(`{"app":"core","data":true}`)
				plan, err := r.Plan(ctx, raw)
				if err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				for _, step := range plan.Steps {
					if err := step.Apply(ctx, &out); err != nil {
						t.Fatalf("%s: %v", step.Name, err)
					}
				}
				if !exists("sha256:shared") || exists("sha256:own") {
					t.Fatalf("blog's image is there: %t, core's own: %t", exists("sha256:shared"), exists("sha256:own"))
				}
				if !strings.Contains(out.String(), stays+"\n") {
					t.Fatalf("the removal doesn't say what stays: %q", out.String())
				}
				if !gone {
					return
				}
				// The planner looks at the images here, so the plan says it too,
				// where a neighbour that comes or goes doesn't change the plan.
				step := plan.Steps[0]
				if step.Name != "containers" || step.Note != stays || strings.Contains(step.Change, "blog") || !strings.Contains(step.Change, "2 images") {
					t.Fatalf("the plan says %q (%q)", step.Change, step.Note)
				}
				// What stays for blog is nothing core left.
				if _, err := r.Plan(ctx, raw); err == nil || !strings.Contains(err.Error(), "nothing of it is left") {
					t.Fatalf("a second time: %v", err)
				}
			})
		}
	}
}

// An edge that is down takes no configuration, and it comes back with the one
// it last took. The step says that it reached none, and sees to it that the
// app's routes are not in what the edge starts with.
func TestRemovingAnAppWhileTheEdgeIsDownKeepsItsRoutesFromComingBack(t *testing.T) {
	ctx := context.Background()
	store, sec := releaseTestStore(t), newSecrets(t)
	seedApp(t, store, "site")
	seedApp(t, store, "blog")
	boot := filepath.Join(t.TempDir(), "caddy.json")
	saved := edgeBoot
	edgeBoot = boot
	t.Cleanup(func() { edgeBoot = saved })
	before, err := EdgeConfig(ctx, store, sec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(boot, before, 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir()}, "site")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := plan.Steps[0].Apply(ctx, &out); err != nil {
		t.Fatal(err)
	}
	if said := out.String(); strings.Contains(said, "routes removed") || !strings.Contains(said, "the edge doesn't answer") {
		t.Errorf("with no edge to reach, the step says %q", said)
	}
	after, err := os.ReadFile(boot)
	if err != nil {
		t.Fatal(err)
	}
	if site, blog := strings.Contains(string(after), "site.example.com"), strings.Contains(string(after), "blog.example.com"); site || !blog {
		t.Errorf("the edge would start with site's routes: %t, with blog's: %t", site, blog)
	}
}

// answersAfter is an edge that comes back once it was asked a few times.
type answersAfter struct {
	fakeAdmin
	asks int
}

func (a *answersAfter) Answers(context.Context) bool {
	a.asks--
	return a.asks < 0
}

func TestTheUnrouteStepSaysWhatBecameOfTheEdge(t *testing.T) {
	const old, left = `{"routes":"site's and blog's"}`, `{"routes":"blog's"}`
	refused := errors.New("edge rejected the configuration")
	for name, test := range map[string]struct {
		admin edgeAdmin
		boot  func(t *testing.T, path string)
		says  string
		fails string
		loads int
		// starts is what the edge starts with afterwards. A real one that takes
		// a configuration keeps that itself.
		starts string
	}{
		"it answers":                  {admin: &fakeAdmin{answers: true}, says: "routes removed\n", loads: 1, starts: old},
		"it is down":                  {admin: &fakeAdmin{}, says: "the edge doesn't answer, so it took nothing; it starts without site's routes from now on, and one that still runs drops them when helios next loads it, at a deploy, a removal or a start of the daemon\n", starts: left},
		"it comes back meanwhile":     {admin: &answersAfter{asks: 1}, says: "routes removed\n", loads: 1, starts: left},
		"it refuses what it is given": {admin: &fakeAdmin{answers: true, refuse: refused}, fails: refused.Error(), starts: old},
		"there never was one": {admin: &fakeAdmin{}, boot: func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, says: "the edge doesn't answer, and it has no configuration to start with that could route the app\n"},
		"nothing can be written": {admin: &fakeAdmin{}, boot: func(t *testing.T, path string) {
			if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
		}, fails: "the edge doesn't answer, and would start with site's routes again", starts: old},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "nothing can be written" && os.Geteuid() == 0 {
				t.Skip("root writes anywhere")
			}
			saved := edgeBoot
			edgeBoot = filepath.Join(t.TempDir(), "caddy.json")
			t.Cleanup(func() { edgeBoot = saved })
			if err := os.WriteFile(edgeBoot, []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.boot != nil {
				test.boot(t, edgeBoot)
			}
			var out strings.Builder
			err := unrouteEdge(context.Background(), test.admin, "site", []byte(left), &out)
			if test.fails == "" && err != nil || test.fails != "" && (err == nil || !strings.Contains(err.Error(), test.fails)) {
				t.Errorf("err %v, want %q", err, test.fails)
			}
			if out.String() != test.says {
				t.Errorf("it says %q, want %q", out.String(), test.says)
			}
			loads := 0
			switch admin := test.admin.(type) {
			case *fakeAdmin:
				loads = admin.loads
			case *answersAfter:
				loads = admin.loads
			}
			if loads != test.loads {
				t.Errorf("loaded %d times, want %d", loads, test.loads)
			}
			if starts, _ := os.ReadFile(edgeBoot); string(starts) != test.starts {
				t.Errorf("the edge starts with %q, want %q", starts, test.starts)
			}
		})
	}
}
