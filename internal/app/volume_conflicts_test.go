package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

// keeping is an app of one worker with the data given as JSON.
func keeping(t *testing.T, app, data string) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{}
	if err := json.Unmarshal([]byte(`{"app":"`+app+`","workloads":{"work":{"kind":"worker","image":"example/app:1"}},"data":`+data+`}`), m); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func saveAs(t *testing.T, store *state.Store, m *manifest.Manifest, status state.RevisionStatus) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRevision(context.Background(), state.Revision{App: m.App, ID: "20260920-" + string(status), Status: status, Manifest: raw, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// Docker knows a volume by its app's name and its own, joined by a hyphen that
// either may hold. Two apps that come by one name read, write and in the end
// remove each other's files, so the second of them is not deployed.
func TestADeployIsRefusedAVolumeAnotherAppNames(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	loom := keeping(t, "loom", `{"volumes":{"files":{}}}`)
	saveAs(t, store, loom, state.RevisionActive)
	// Only loom's history names these. A rollback would mount them again.
	history := keeping(t, "loom", `{"volumes":{"runner-state":{},"runner-postgres":{},"runner-objects":{}}}`)
	saveAs(t, store, history, state.RevisionPrevious)
	saveAs(t, store, keeping(t, "site-blog", `{"postgres":{},"volumes":{"uploads":{}}}`), state.RevisionFailed)
	d := Deploy{Store: store, StateDir: t.TempDir()}
	for name, test := range map[string]struct{ app, data, clash string }{
		"a volume":                  {"loom-runner", `{"volumes":{"state":{}}}`, "its state and loom's runner-state are both the Docker volume bedrock-loom-runner-state"},
		"its database":              {"loom-runner", `{"postgres":{}}`, "its postgres and loom's runner-postgres are both the Docker volume bedrock-loom-runner-postgres"},
		"its object store":          {"loom-runner", `{"objects":{}}`, "its objects and loom's runner-objects are both the Docker volume bedrock-loom-runner-objects"},
		"the shorter name":          {"site", `{"volumes":{"blog-uploads":{}}}`, "its blog-uploads and site-blog's uploads are both the Docker volume bedrock-site-blog-uploads"},
		"another app's database":    {"site", `{"volumes":{"blog-postgres":{}}}`, "its blog-postgres and site-blog's postgres are both the Docker volume bedrock-site-blog-postgres"},
		"a name nobody else has":    {"loom-runner", `{"volumes":{"cache":{}}}`, ""},
		"its own volumes once more": {"loom", `{"volumes":{"files":{},"runner-state":{}}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := keeping(t, test.app, test.data)
			_, err := d.rollout(ctx, m, "20260921-120000", &buildFrom{source: t.TempDir()})
			if test.clash == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), test.app+" ") || !strings.Contains(err.Error(), test.clash) {
				t.Fatalf("got %v\nwant %s", err, test.clash)
			}
		})
	}

	// A machine can hold two such apps from before this was refused. A rollback
	// changes nothing about that, and is how a bad deploy is undone.
	saveAs(t, store, keeping(t, "loom-runner", `{"volumes":{"state":{}}}`), state.RevisionActive)
	if _, err := d.rollout(ctx, history, "20260920-previous", nil); err != nil {
		t.Fatalf("a rollback was refused: %v", err)
	}
}

// Two apps can share a volume from before a deploy was refused it, and so can an
// app and a revision its neighbour only keeps on record. The volume is in use as
// it is. Refusing the next deploy parts nobody and keeps a fix from going live,
// so only a volume that is new to the app is refused, and the plan says which
// one another app names too.
func TestAnAppGoesOnDeployingWithAVolumeAnotherAppNames(t *testing.T) {
	ctx := context.Background()
	const shared = "another app here names a volume of this one: "
	loom, runner := keeping(t, "loom", `{"volumes":{"runner-state":{}}}`), keeping(t, "loom-runner", `{"volumes":{"state":{}}}`)
	plan := func(t *testing.T, store *state.Store, m *manifest.Manifest) (*kernel.Step, error) {
		t.Helper()
		p, err := Deploy{Store: store, StateDir: t.TempDir()}.rollout(ctx, m, "20260921-120000", &buildFrom{source: t.TempDir()})
		if err != nil {
			return nil, err
		}
		return &p.Steps[slices.IndexFunc(p.Steps, func(st kernel.Step) bool { return st.Name == "data" })], nil
	}
	for name, test := range map[string]struct {
		neighbour *manifest.Manifest
		status    state.RevisionStatus
		m         *manifest.Manifest
		note      string
	}{
		"both are live":                      {loom, state.RevisionActive, runner, shared + "its state and loom's runner-state are both the Docker volume bedrock-loom-runner-state"},
		"the other one asks":                 {runner, state.RevisionActive, loom, shared + "its runner-state and loom-runner's state are both the Docker volume bedrock-loom-runner-state"},
		"the neighbour only used to name it": {loom, state.RevisionRetired, runner, shared + "its state and loom's runner-state are both the Docker volume bedrock-loom-runner-state"},
		"nobody else names it":               {keeping(t, "loom", `{"volumes":{"files":{}}}`), state.RevisionActive, runner, ""},
	} {
		t.Run(name, func(t *testing.T) {
			store := releaseTestStore(t)
			saveAs(t, store, test.m, state.RevisionActive)
			alone, err := plan(t, store, test.m)
			if err != nil {
				t.Fatal(err)
			}
			saveAs(t, store, test.neighbour, test.status)
			step, err := plan(t, store, test.m)
			if err != nil {
				t.Fatalf("the next deploy is refused what the app has: %v", err)
			}
			// The neighbour can come or go while a deploy waits to be resumed.
			if step.Note != test.note || step.Change != alone.Change {
				t.Errorf("the data step says %q (%q), want %q (%q)", step.Change, step.Note, alone.Change, test.note)
			}
		})
	}

	// What it doesn't have yet is another matter, beside the volume it shares.
	store := releaseTestStore(t)
	saveAs(t, store, runner, state.RevisionActive)
	saveAs(t, store, keeping(t, "loom", `{"volumes":{"runner-state":{},"runner-cache":{}}}`), state.RevisionActive)
	_, err := plan(t, store, keeping(t, "loom-runner", `{"volumes":{"state":{},"cache":{}}}`))
	if err == nil || !strings.Contains(err.Error(), "bedrock-loom-runner-cache") || strings.Contains(err.Error(), "bedrock-loom-runner-state") {
		t.Fatalf("a second volume of loom's: %v", err)
	}
}

// A data rollback retires the live revision before it has another. If it stops
// there, the fix is deployed onto the volume that the app has all along.
func TestAnAppGoesOnDeployingAfterADataRollbackThatStopped(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	saveAs(t, store, keeping(t, "loom", `{"volumes":{"runner-state":{}}}`), state.RevisionActive)
	runner := keeping(t, "loom-runner", `{"volumes":{"state":{}}}`)
	saveAs(t, store, runner, state.RevisionActive)
	d := Deploy{Store: store, StateDir: t.TempDir()}
	b := state.ReleaseBoundary{App: runner.App, Revision: "20260920-active", Compatibility: manifest.DataCompatibilityUnknown, Snapshot: strings.Repeat("a", 64), StartedAt: time.Now()}
	if err := store.PrepareReleaseBoundary(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginReleaseRestore(ctx, b.App, b.Revision, b.Snapshot); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteReleaseRestore(ctx, b, time.Now()); err != nil {
		t.Fatal(err)
	}
	if live, err := store.RevisionWithStatus(ctx, runner.App, state.RevisionActive); err != nil || live != nil {
		t.Fatalf("a revision is live: %v, %v", live, err)
	}
	if _, err := d.rollout(ctx, runner, "20260921-120000", &buildFrom{source: t.TempDir()}); err != nil {
		t.Fatalf("the fix is refused what the app has: %v", err)
	}

	// A deploy that failed never had the volume.
	saveAs(t, store, keeping(t, "loom", `{"volumes":{"site-files":{}}}`), state.RevisionPrevious)
	site := keeping(t, "loom-site", `{"volumes":{"files":{}}}`)
	saveAs(t, store, site, state.RevisionFailed)
	if _, err := d.rollout(ctx, site, "20260921-120000", &buildFrom{source: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "bedrock-loom-site-files") {
		t.Fatalf("a first deploy onto another app's volume: %v", err)
	}
}

// What a damaged record of one app names is unknown. That is a reason not to
// give another app a new volume, and none to stop it from deploying with those
// it has.
func TestADamagedRecordHoldsUpOnlyNewVolumes(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	store := releaseTestStore(t)
	blog := keeping(t, "blog", `{"volumes":{"files":{}}}`)
	saveAs(t, store, blog, state.RevisionActive)
	saveAs(t, store, keeping(t, "notes", `{"volumes":{"files":{}}}`), state.RevisionActive)
	if err := store.SaveRevision(ctx, state.Revision{App: "notes", ID: "20260101-000000", Status: state.RevisionRetired, Manifest: json.RawMessage(`{"app":`), CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	d := Deploy{Store: store, StateDir: t.TempDir()}
	from := &buildFrom{source: t.TempDir()}
	p, err := d.rollout(ctx, blog, "20260921-120000", from)
	if err != nil {
		t.Fatalf("a deploy with the volumes it has: %v", err)
	}
	if note := p.Steps[slices.IndexFunc(p.Steps, func(st kernel.Step) bool { return st.Name == "data" })].Note; !strings.Contains(note, "unknown: revision 20260101-000000 of notes") {
		t.Errorf("the plan doesn't say what is unknown: %q", note)
	}
	wider := keeping(t, "blog", `{"volumes":{"files":{},"drafts":{}}}`)
	if _, err = d.rollout(ctx, wider, "20260921-120000", from); err == nil || !strings.Contains(err.Error(), "helios remove notes without --data") {
		t.Fatalf("a deploy with a new volume: %v", err)
	}
	// The way on that it names is one.
	fake.AddVolume(docker.VolumeName("notes", "files"), map[string]string{docker.LabelOwner: docker.OwnerValue})
	remove(t, Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}, RemoveInput{App: "notes"})
	if got := strings.Join(fake.VolumeNames(), " "); got != docker.VolumeName("notes", "files") {
		t.Errorf("the app's volumes after its removal: %q", got)
	}
	if _, err := d.rollout(ctx, wider, "20260921-120000", from); err != nil {
		t.Fatalf("a deploy with a new volume, once the record is gone: %v", err)
	}
}

// A staged move is how an app is deployed on the machine it moves to.
func TestAMoveIsNotStagedOntoAnotherAppsVolume(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	saveAs(t, store, keeping(t, "loom", `{"volumes":{"runner-state":{}}}`), state.RevisionActive)
	m := keeping(t, "loom-runner", `{"volumes":{"state":{}}}`)
	dir := t.TempDir()
	data, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sec := newSecrets(t)
	setStorage(t, sec, "helios", "key-one")
	h := Handoff{App: m.App, From: "source", To: "target", Migration: "move-0123456789abcdef", Phase: "final", Revision: "source-r1", ManifestDigest: manifestDigest(m),
		HasData: true, Bucket: "helios-loom-runner", Snapshot: strings.Repeat("a", 64), TakenAt: time.Now()}
	raw, err := json.Marshal(MoveStageInput{Handoff: h, Source: dir, Revision: "target-r1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = MoveStage{Deploy: Deploy{Store: store, Secrets: sec, StateDir: t.TempDir()}, Hostname: func() string { return "target" }}.Plan(ctx, raw)
	if err == nil || !strings.Contains(err.Error(), "bedrock-loom-runner-state") {
		t.Fatalf("the move was staged onto loom's volume: %v", err)
	}
}

// Two apps that share a volume can be on a machine from before a deploy was
// refused it. Neither takes the other's data along, and the refusal leads to
// what does work.
func TestRemovingDataIsRefusedAVolumeAnotherAppNames(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	store := releaseTestStore(t)
	owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
	for _, name := range []string{"bedrock-loom-files", "bedrock-loom-runner-state", "bedrock-loom-runner-postgres"} {
		fake.AddVolume(name, owned)
	}
	saveAs(t, store, keeping(t, "loom", `{"volumes":{"files":{},"runner-state":{},"runner-postgres":{}}}`), state.RevisionActive)
	saveAs(t, store, keeping(t, "loom-runner", `{"volumes":{"state":{}}}`), state.RevisionActive)
	r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}
	for app, clash := range map[string]string{
		"loom":        "its runner-state and loom-runner's state are both the Docker volume bedrock-loom-runner-state",
		"loom-runner": "its state and loom's runner-state are both the Docker volume bedrock-loom-runner-state",
	} {
		_, err := r.Plan(ctx, json.RawMessage(`{"app":"`+app+`","data":true}`))
		if err == nil || !strings.Contains(err.Error(), clash) || !strings.Contains(err.Error(), "run helios remove "+app+" first, then helios remove "+app+" --data") {
			t.Fatalf("%s: %v", app, err)
		}
		// loom-runner declares no database, so the one that fits its name is
		// loom's and no clash.
		if strings.Contains(err.Error(), "postgres") {
			t.Fatalf("%s: a database it doesn't have: %v", app, err)
		}
	}
	remove(t, r, RemoveInput{App: "loom-runner"})
	if len(fake.VolumeNames()) != 3 {
		t.Fatalf("removed without its data: %v", fake.VolumeNames())
	}
	if _, err := r.Plan(ctx, json.RawMessage(`{"app":"loom-runner","data":true}`)); err == nil || !strings.Contains(err.Error(), "nothing of it is left") {
		t.Fatalf("both volumes are loom's now: %v", err)
	}
	// With loom-runner off this machine, loom's data is its own again.
	remove(t, r, RemoveInput{App: "loom", Data: true})
	if got := fake.VolumeNames(); len(got) != 0 {
		t.Fatalf("loom's data stayed: %v", got)
	}
}

// Removing an app's data also takes the volume that its database would have,
// which can be left from before the revisions on record. Another app can call a
// volume of its own that, and nothing refuses the removal over it, because the
// app that leaves declares no database.
func TestRemovingDataLeavesAVolumeThatOnlyLooksLikeTheAppsDatabase(t *testing.T) {
	const theirs = "bedrock-loom-runner-postgres"
	for _, named := range []bool{true, false} {
		t.Run(map[bool]string{true: "loom names it", false: "nobody names it"}[named], func(t *testing.T) {
			fake := dockertest.New(t)
			store := releaseTestStore(t)
			owned := map[string]string{docker.LabelOwner: docker.OwnerValue}
			for _, name := range []string{theirs, "bedrock-loom-runner-cache"} {
				fake.AddVolume(name, owned)
			}
			left := ""
			if named {
				saveAs(t, store, keeping(t, "loom", `{"volumes":{"runner-postgres":{}}}`), state.RevisionActive)
				left = theirs
			}
			saveAs(t, store, keeping(t, "loom-runner", `{"volumes":{"cache":{}}}`), state.RevisionActive)
			remove(t, Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}, RemoveInput{App: "loom-runner", Data: true})
			if got := strings.Join(fake.VolumeNames(), " "); got != left {
				t.Errorf("volumes left: %q, want %q", got, left)
			}
		})
	}
}
