package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

func TestRemoveCleanupFailureCanRetryWithoutDeletingRetainedData(t *testing.T) {
	ctx := context.Background()
	fake := dockertest.New(t)
	store := goldenStore(t)
	seedApp(t, store, "site")
	sec := newSecrets(t)
	if _, err := sec.Set("site", "TOKEN", "retained"); err != nil {
		t.Fatal(err)
	}
	volume := docker.VolumeName("site", "files")
	fake.AddVolume(volume, map[string]string{docker.LabelOwner: docker.OwnerValue})
	stateDir := filepath.Dir(store.Path())
	blocked := filepath.Join(stateDir, "backups")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetApp(ctx, store, sec, stateDir, "site", false, nil, io.Discard); err == nil {
		t.Fatal("filesystem cleanup failure was ignored")
	}
	if revisions, err := store.Revisions(ctx, "site"); err != nil || len(revisions) != 1 {
		t.Fatalf("failed cleanup lost retryable app records: %+v, %v", revisions, err)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	r := Remove{Store: store, Secrets: sec, StateDir: stateDir}
	plan, err := r.Plan(ctx, json.RawMessage(`{"app":"site"}`))
	if err != nil || plan.Steps[0].Name != "unroute" {
		t.Fatalf("retaining-data removal could not retry: %+v, %v", plan, err)
	}
	if err := forgetApp(ctx, store, sec, stateDir, "site", false, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if values, _, err := sec.LoadCurrent("site"); err != nil || values["TOKEN"] != "retained" {
		t.Fatalf("retry deleted retained credentials: %+v, %v", values, err)
	}
	if names := fake.VolumeNames(); len(names) != 1 || names[0] != volume {
		t.Fatalf("retry deleted retained data: %v", names)
	}
}

func TestRemoveReviewedHistoryCannotCaptureALaterRevision(t *testing.T) {
	ctx := context.Background()
	store := goldenStore(t)
	seedApp(t, store, "site")
	r := Remove{Store: store, StateDir: filepath.Dir(store.Path())}
	raw := json.RawMessage(`{"app":"site"}`)
	plan, err := r.Plan(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	reg := kernel.Registry{}
	reg.Add(r)
	engine := kernel.New(store, reg, "test")
	before, err := engine.PlanOnly(ctx, RemoveKind, raw)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := store.GetRevision(ctx, "site", "r1")
	if err != nil {
		t.Fatal(err)
	}
	revision.ID, revision.CreatedAt = "r2", time.Now().UTC().Add(time.Second)
	if err := store.SaveRevision(ctx, *revision); err != nil {
		t.Fatal(err)
	}
	after, err := engine.PlanOnly(ctx, RemoveKind, raw)
	if err != nil {
		t.Fatal(err)
	}
	if before.Digest == after.Digest {
		t.Fatal("reviewed removal approval also authorized a later revision")
	}
	for _, step := range plan.Steps {
		if err := step.Apply(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "revision history changed") {
			t.Fatalf("stale %s removal touched later app state: %v", step.Name, err)
		}
	}
	if active, err := store.GetRevision(ctx, "site", "r2"); err != nil || active.Status != state.RevisionActive {
		t.Fatalf("stale removal changed the later revision: %+v, %v", active, err)
	}
}

// interruptRemoval applies the first steps of a removal, leaves the operation as
// a daemon killed right after the last of them does, lets something happen
// meanwhile, and has the next daemon recover it.
func interruptRemoval(t *testing.T, r Remove, in RemoveInput, steps int, meanwhile func()) *state.Operation {
	t.Helper()
	ctx := context.Background()
	reg := kernel.Registry{}
	reg.Add(r)
	raw, _ := json.Marshal(in)
	view, err := kernel.New(r.Store, reg, "killed").PlanOnly(ctx, RemoveKind, raw)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, step := range plan.Steps {
		names = append(names, step.Name)
	}
	recorded, _ := json.Marshal(view)
	now := time.Now().UTC()
	if err := r.Store.CreateOperation(ctx, state.NewOperation{ID: "op-killed", Kind: RemoveKind, Target: view.Target, Input: raw, Plan: recorded, PlanDigest: view.Digest, Recovery: string(plan.Recovery), StepNames: names, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Store.Claim(ctx, "op-killed", "killed", now, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, step := range plan.Steps[:steps] {
		if err := r.Store.StepStarted(ctx, "op-killed", i, now); err != nil {
			t.Fatal(err)
		}
		if err := step.Apply(ctx, io.Discard); err != nil {
			t.Fatalf("%s: %v", step.Name, err)
		}
		if err := r.Store.StepFinished(ctx, "op-killed", i, state.StepSucceeded, "", "", now); err != nil {
			t.Fatal(err)
		}
	}
	meanwhile()
	if _, err := kernel.New(r.Store, reg, "next").Recover(ctx, func(kernel.Event) {}); err != nil {
		t.Fatal(err)
	}
	op, _, err := r.Store.Get(ctx, "op-killed")
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// stopGraces is how many seconds each container was given to stop, by name.
func stopGraces(t *testing.T, fake *dockertest.Server) map[string]string {
	t.Helper()
	graces := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v"+dockertest.APIVersion+"/containers/"), "/stop"); ok {
			graces[name] = r.URL.Query().Get("t")
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp"+strings.TrimPrefix(server.URL, "http"))
	return graces
}

// The first step takes the active revision off, and the one described by then
// is the newest: one that failed, as often as not, with a host of its own. What
// goes with the app is the same before and after, so the removal finishes, and
// no revision's record is left behind.
func TestAnInterruptedRemovalFinishesWhateverTheLastDeployWas(t *testing.T) {
	ctx := context.Background()
	live := `{"app":"site","workloads":{"web":{"kind":"web","image":"x","port":80,"grace":"45s","routes":[{"host":"live.example.com","dns":"direct"}]}}}`
	for name, test := range map[string]struct {
		last      string
		in        RemoveInput
		dns, note string
	}{
		"it added a host":         {last: `{"app":"site","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"live.example.com","dns":"direct"},{"host":"new.example.com","dns":"proxied"}]}}}`, in: RemoveInput{App: "site"}, dns: "live.example.com, new.example.com"},
		"it moved to another one": {last: `{"app":"site","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"new.example.com","dns":"direct"}]}}}`, in: RemoveInput{App: "site", Data: true}, dns: "live.example.com, new.example.com"},
		"it routed nothing":       {last: `{"app":"site","workloads":{"work":{"kind":"worker","image":"x"}}}`, in: RemoveInput{App: "site"}, dns: "live.example.com"},
		"it was a preview's":      {last: `{"app":"site","preview":{"of":"shop","branch":"nav"},"workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"live.example.com","dns":"direct","auth":"loom"}]}}}`, in: RemoveInput{App: "site", Secrets: true}, dns: "live.example.com"},
		"its manifest is damaged": {last: `{"app":`, in: RemoveInput{App: "site"}, dns: "live.example.com", note: "the manifest of revision r2 doesn't parse, so a record that no other revision asked for stays"},
	} {
		steps := 4
		if test.in.Data {
			steps++
		}
		for done := 1; done < steps; done++ {
			t.Run(fmt.Sprintf("%s, stopped after %d of %d steps", name, done, steps), func(t *testing.T) {
				fake := dockertest.New(t)
				graces := stopGraces(t, fake)
				store, sec := releaseTestStore(t), newSecrets(t)
				records := cloudflareStandIn(t, sec)
				for i, m := range []string{live, test.last} {
					id, status := []string{"r1", "r2"}[i], []state.RevisionStatus{state.RevisionActive, state.RevisionFailed}[i]
					if err := store.SaveRevision(ctx, state.Revision{App: "site", ID: id, Status: status, Manifest: json.RawMessage(m), CreatedAt: time.Now().Add(time.Duration(i) * time.Minute)}); err != nil {
						t.Fatal(err)
					}
				}
				container := docker.ContainerName("site", "web", "r1")
				fake.Add(dockertest.Container{Name: container, Running: true, Labels: imageLabels("site", "web", "r1")})
				for _, host := range strings.Split(test.dns, ", ") {
					records.Seed(madeFor("site", host))
				}
				r := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}
				raw, _ := json.Marshal(test.in)
				plan, err := r.Plan(ctx, raw)
				if err != nil {
					t.Fatal(err)
				}
				if got := plan.Steps[1]; len(plan.Steps) != steps || !strings.HasPrefix(got.Change, "remove the DNS records helios keeps for the app: "+test.dns+";") || got.Note != test.note {
					t.Errorf("the plan says %q (%q) in %d steps", got.Change, got.Note, len(plan.Steps))
				}
				if op := interruptRemoval(t, r, test.in, done, func() {}); op.Status != state.Succeeded {
					t.Fatalf("the interrupted removal ended %s: %s", op.Status, op.Error)
				}
				if _, up := fake.Container(container); up {
					t.Error("the container is still there")
				}
				if graces[container] != "45" {
					t.Errorf("the container got %ss to stop, and its own manifest asks for 45", graces[container])
				}
				if left := recordNames(records); left != "" {
					t.Errorf("the records of %s are still there", left)
				}
				if revs, err := store.Revisions(ctx, "site"); err != nil || len(revs) != 0 {
					t.Errorf("the app is not forgotten: %v, %v", revs, err)
				}
			})
		}
	}
}

// What a plan says of the app's neighbours is a note, and so is what helios
// itself loses. They can change before the next daemon takes the removal up, and
// so can who depends on the app, which nobody does once its routes are gone. An
// app that asks it for the sign-in is no reason to refuse the rest of the
// removal, also when nothing else has come to answer there.
func TestNeighboursThatComeOrGoLeaveAnInterruptedRemovalToFinish(t *testing.T) {
	ctx := context.Background()
	quietEdge(t)
	const host = "shared.example.com"
	api := serving(t, "api", manifest.Route{Host: host, Path: "/api", DNS: manifest.DNSProxied})
	notes := serving(t, "notes", manifest.Route{Host: "notes.example.com", Auth: manifest.AuthLoom})
	for name, test := range map[string]struct {
		before, arrive []*manifest.Manifest
		leaves         string
		// left is the record that stays.
		left string
	}{
		"one arrives":                   {arrive: []*manifest.Manifest{api, notes}, left: host},
		"only one that is guarded does": {arrive: []*manifest.Manifest{notes}},
		"one leaves":                    {before: []*manifest.Manifest{api}, leaves: "api"},
	} {
		t.Run(name, func(t *testing.T) {
			dockertest.New(t)
			store, sec := releaseTestStore(t), newSecrets(t)
			records := cloudflareStandIn(t, sec)
			records.Seed(madeFor("site", host))
			signInAt(t, sec, "https://"+host+"/api/cloud/auth/verify")
			saveActive(t, store, serving(t, "site", manifest.Route{Host: host, DNS: manifest.DNSProxied, OriginPull: manifest.OriginPullRequired}))
			for _, m := range test.before {
				saveActive(t, store, m)
			}
			uses := []HostUse{{At: []HostPath{{Host: host, Path: "/"}}, Stops: "it stops", Until: "you run something"}}
			r := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses, Uses: func() ([]HostUse, error) { return uses, nil }}
			op := interruptRemoval(t, r, RemoveInput{App: "site"}, 1, func() {
				uses = nil
				for _, m := range test.arrive {
					saveActive(t, store, m)
				}
				if test.leaves != "" {
					if err := store.SetRevisionStatus(ctx, test.leaves, "20260920-120000", state.RevisionRetired); err != nil {
						t.Fatal(err)
					}
				}
			})
			if op.Status != state.Succeeded {
				t.Fatalf("the interrupted removal ended %s: %s", op.Status, op.Error)
			}
			if got := recordNames(records); got != test.left {
				t.Errorf("records left: %q, want %q", got, test.left)
			}
		})
	}
}
