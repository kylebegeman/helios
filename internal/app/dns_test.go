package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/cloudflare/cloudflaretest"
	"github.com/kylebegeman/helios/internal/dns"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// The production machine after loom was removed by hand: its records
// still point here, and helios dns audit says nothing answers for them.
func TestDroppingARecordNoRouteHereKeeps(t *testing.T) {
	ctx := context.Background()
	const here = "203.0.113.208"
	fake := cloudflaretest.New("t0ken", "home.example")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "loom.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "runner.loom.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "*.loom.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "*.pr.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "hello.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "old.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "site.home.example", Content: "198.51.100.20", Comment: "helios: site on " + here})

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seedManifest(t, store, "hello", `{"app":"hello","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"hello.home.example"}]}}}`)
	// A previous revision routes old.home.example: a rollback would want it.
	old := state.Revision{App: "hello", ID: "r0", Status: state.RevisionPrevious, CreatedAt: time.Now().Add(-time.Hour).UTC(),
		Manifest: json.RawMessage(`{"app":"hello","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"old.home.example"},{"host":"a.pr.home.example"}]}}}`)}
	if err := store.SaveRevision(ctx, old); err != nil {
		t.Fatal(err)
	}
	sec := newSecrets(t)
	d := Drop{Store: store, Secrets: sec, Addresses: func(context.Context) []string { return []string{here} }}
	plan := func(host string) error {
		_, err := d.Plan(ctx, json.RawMessage(`{"host":"`+host+`"}`))
		return err
	}
	if err := plan("loom.home.example"); err == nil || !strings.Contains(err.Error(), "needs the cloudflare integration") {
		t.Fatalf("without the integration: %v", err)
	}
	if _, _, err := integration.Set(sec, integration.CloudflareName, map[string]string{"token": "t0ken", "api": srv.URL + "/client/v4"}); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{
		"hello.home.example": "hello routes hello.home.example on this machine",
		"old.home.example":   "hello routes old.home.example on this machine",
		"*.pr.home.example":  "*.pr.home.example covers a.pr.home.example, which hello routes",
		"site.home.example":  "names 198.51.100.20, not this machine",
		"gone.home.example":  "has no A or AAAA record",
		"not a host":         "isn't a hostname",
		"*.*.home.example":   "isn't a hostname",
		"loom.example.io":    "no zone",
	} {
		if err := plan(host); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", host, err, want)
		}
	}

	p, err := d.Plan(ctx, json.RawMessage(`{"host":"Loom.Home.Example."}`))
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "plan-dns-drop", planText(p))
	var out strings.Builder
	for _, st := range p.Steps {
		if err := st.Apply(ctx, &out); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out.String(), "loom.home.example's A 203.0.113.208 record deleted") {
		t.Fatalf("output: %q", out.String())
	}
	var left []string
	for _, r := range fake.Records() {
		left = append(left, r.Name)
	}
	// The wildcard over it and the name below it stay: each goes by its
	// own name only.
	if got := strings.Join(left, " "); got != "*.loom.home.example *.pr.home.example hello.home.example old.home.example runner.loom.home.example site.home.example" {
		t.Fatalf("left: %s", got)
	}
	if err := plan("*.loom.home.example"); err != nil {
		t.Fatalf("a wildcard no route falls under, named: %v", err)
	}
}

func TestDNSCleanupPreservesSharedHostsUntilTheLastAppLeaves(t *testing.T) {
	for _, retire := range []bool{false, true} {
		t.Run(map[bool]string{false: "remove", true: "retire-route"}[retire], func(t *testing.T) {
			ctx := context.Background()
			store := releaseTestStore(t)
			owner := routeFixture(t, "owner", "/", manifest.DNSProxied)
			survivor := routeFixture(t, "survivor", "/api", manifest.DNSProxied)
			saveActive(t, store, owner)
			saveActive(t, store, survivor)
			const here = "203.0.113.10"
			fake := cloudflaretest.New("fixture-token", "example.com")
			server := httptest.NewServer(fake)
			defer server.Close()
			hostname, _ := os.Hostname()
			fake.Seed(cloudflaretest.Record{Type: "A", Name: "shared.example.com", Content: here, Proxied: true, Comment: dns.Comment("owner", hostname)})
			sec := newSecrets(t)
			if _, _, err := integration.Set(sec, integration.CloudflareName, map[string]string{"token": "fixture-token", "api": server.URL + "/client/v4"}); err != nil {
				t.Fatal(err)
			}
			removeRecords := func(app string) error {
				return (&removal{r: Remove{Store: store, Secrets: sec, Addresses: func(context.Context) []string { return []string{here} }}, in: RemoveInput{App: app}, hosts: owner.Hosts()}).dnsStep().Apply(ctx, io.Discard)
			}
			var err error
			if retire {
				err = store.SetRevisionStatus(ctx, "owner", "20260920-120000", state.RevisionRetired)
				if err == nil {
					err = pruneRecords(ctx, store, sec, "owner", []string{here}, io.Discard)
				}
			} else {
				err = removeRecords("owner")
			}
			if err != nil {
				t.Fatal(err)
			}
			if records := fake.Records(); len(records) != 1 || records[0].Content != here || records[0].Comment != dns.Comment("survivor", hostname) {
				t.Fatalf("cleanup removed or orphaned a host still routed by another app: %+v", records)
			}
			if err := store.SetRevisionStatus(ctx, "owner", "20260920-120000", state.RevisionRetired); err != nil {
				t.Fatal(err)
			}
			if err := removeRecords("survivor"); err != nil {
				t.Fatal(err)
			}
			if records := fake.Records(); len(records) != 0 {
				t.Fatalf("the final app's DNS record survived cleanup: %+v", records)
			}
		})
	}
}

// The plan is what a person approves. It has to say which records stay for a
// neighbour, the way the step then does it, and a neighbour that comes or goes
// must not keep an interrupted removal from being resumed.
func TestARemovalPlanSaysWhichRecordsStay(t *testing.T) {
	ctx := context.Background()
	store, sec := releaseTestStore(t), newSecrets(t)
	fake := cloudflareStandIn(t, sec)
	saveActive(t, store, serving(t, "leaving", manifest.Route{Host: "own.example.com", DNS: manifest.DNSProxied}, manifest.Route{Host: "shared.example.com", DNS: manifest.DNSProxied}))
	r := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}
	says := func(note string) *kernel.Plan {
		t.Helper()
		p, err := r.Plan(ctx, json.RawMessage(`{"app":"leaving"}`))
		if err != nil {
			t.Fatal(err)
		}
		const change = "remove the DNS records helios keeps for the app: own.example.com, shared.example.com; one stays if another app here routes its host or a name that leads to it, or if it no longer points at this machine"
		if got := p.Steps[1]; got.Name != "dns" || got.Change != change || got.Note != note {
			t.Fatalf("the plan says %s: %q (%q)\nwant %q (%q)", got.Name, got.Change, got.Note, change, note)
		}
		return p
	}
	says("")
	saveActive(t, store, routeFixture(t, "survivor", "/api", manifest.DNSProxied))
	p := says("shared.example.com stays, survivor still routes it")

	// The step does what the plan said.
	for _, host := range []string{"own.example.com", "shared.example.com"} {
		fake.Seed(madeFor("leaving", host))
	}
	if err := p.Steps[1].Apply(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if records := fake.Records(); len(records) != 1 || records[0].Name != "shared.example.com" || records[0].Comment != madeFor("survivor", "").Comment {
		t.Fatalf("the step left %+v", records)
	}

	// The neighbour goes first: only the note is another one.
	if err := store.SetRevisionStatus(ctx, "survivor", "20260920-120000", state.RevisionRetired); err != nil {
		t.Fatal(err)
	}
	says("")
}

func TestDNSCleanupTransfersExistingOwnershipToAManagedSurvivor(t *testing.T) {
	for _, record := range []string{"owned", "absent", "foreign"} {
		t.Run(record, func(t *testing.T) {
			ctx := context.Background()
			store := releaseTestStore(t)
			for _, route := range []struct {
				app, path string
				mode      manifest.DNSMode
			}{{"owner", "/", manifest.DNSProxied}, {"amanual", "/manual", manifest.DNSManual}, {"zmanaged", "/api", manifest.DNSProxied}} {
				if record == "absent" && route.app == "amanual" {
					continue
				}
				saveActive(t, store, routeFixture(t, route.app, route.path, route.mode))
			}
			const here = "203.0.113.10"
			fake := cloudflaretest.New("fixture-token", "example.com")
			server := httptest.NewServer(fake)
			defer server.Close()
			hostname, _ := os.Hostname()
			comment := dns.Comment("owner", hostname)
			if record == "foreign" {
				comment = "managed by another system"
			}
			if record != "absent" {
				fake.Seed(cloudflaretest.Record{Type: "A", Name: "shared.example.com", Content: here, Proxied: true, Comment: comment})
			}
			sec := newSecrets(t)
			if _, _, err := integration.Set(sec, integration.CloudflareName, map[string]string{"token": "fixture-token", "api": server.URL + "/client/v4"}); err != nil {
				t.Fatal(err)
			}
			mgr, err := DNSManager(sec, []string{here})
			if err != nil {
				t.Fatal(err)
			}
			keepers, err := hostKeepers(ctx, store, "owner", nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := removeUnroutedRecords(ctx, mgr, "owner", []string{"shared.example.com"}, keepers, io.Discard); err != nil {
				t.Fatal(err)
			}
			records := fake.Records()
			if record == "absent" {
				if len(records) != 0 {
					t.Fatalf("cleanup created DNS: %+v", records)
				}
				return
			}
			want := comment
			if record == "owned" {
				want = dns.Comment("zmanaged", hostname)
			}
			if len(records) != 1 || records[0].Comment != want || records[0].Content != here || !records[0].Proxied {
				t.Fatalf("cleanup changed or orphaned DNS: %+v, want comment %q", records, want)
			}
		})
	}
}

// Several apps can share a host. Their order is theirs by name, however many
// routes there are: a sort by host alone starts to shuffle them at thirteen.
func TestRoutesAreInOrderOfHostAndThenApp(t *testing.T) {
	ctx := context.Background()
	const n = 13
	for at := range n - 1 {
		store := releaseTestStore(t)
		for i := range n {
			host := fmt.Sprintf("h%02d.example.com", i*7%n)
			if i == at || i == at+1 {
				host = "shared.example.com"
			}
			seedManifest(t, store, fmt.Sprintf("app%02d", i), fmt.Sprintf(`{"app":"app%02d","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"%s","path":"/%d"}]}}}`, i, host, i))
		}
		routes, err := Routes(ctx, store)
		if err != nil || len(routes) != n {
			t.Fatalf("%d routes, %v", len(routes), err)
		}
		for i, r := range routes[1:] {
			if before := routes[i]; before.Host > r.Host || before.Host == r.Host && before.App > r.App {
				t.Fatalf("%s's %s comes before %s's", before.App, r.Host, r.App)
			}
		}
	}
}

const thisMachine = "203.0.113.10"

func machineAddresses(context.Context) []string { return []string{thisMachine} }

// cloudflareStandIn keeps the zone example.com for the machine sec belongs to.
func cloudflareStandIn(t *testing.T, sec *secrets.Store) *cloudflaretest.Server {
	t.Helper()
	fake := cloudflaretest.New("fixture-token", "example.com")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	if _, _, err := integration.Set(sec, integration.CloudflareName, map[string]string{"token": "fixture-token", "api": server.URL + "/client/v4"}); err != nil {
		t.Fatal(err)
	}
	return fake
}

// madeFor is the record helios makes on this machine for an app's host.
func madeFor(app, host string) cloudflaretest.Record {
	hostname, _ := os.Hostname()
	return cloudflaretest.Record{Type: "A", Name: host, Content: thisMachine, Comment: dns.Comment(app, hostname)}
}

func recordNames(fake *cloudflaretest.Server) string {
	var names []string
	for _, r := range fake.Records() {
		names = append(names, r.Name)
	}
	return strings.Join(names, " ")
}

// serving is an app of one web workload with the routes given.
func serving(t *testing.T, app string, routes ...manifest.Route) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{App: app, Workloads: map[string]manifest.Workload{"web": {Kind: manifest.Web, Image: "example/app:1", Port: 8080, Routes: routes}}}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

// Taking dns: off a route hands its record to a person. The app is still
// reached by that name, so the deploy that does it leaves the record alone, and
// the plan says which records do go.
func TestADeployKeepsTheRecordOfAHostItStillRoutes(t *testing.T) {
	ctx := context.Background()
	store, sec := releaseTestStore(t), newSecrets(t)
	fake := cloudflareStandIn(t, sec)
	now := time.Now()
	earlier := serving(t, "site", manifest.Route{Host: "live.example.com", DNS: manifest.DNSDirect}, manifest.Route{Host: "old.example.com", DNS: manifest.DNSDirect}, manifest.Route{Host: "shared.example.com", DNS: manifest.DNSDirect})
	releaseTestRevision(t, store, earlier, "20260920-120000", state.RevisionActive, now.Add(-2*time.Hour))
	// It stopped after its dns step, so its record is there too.
	releaseTestRevision(t, store, serving(t, "site", manifest.Route{Host: "tried.example.com", DNS: manifest.DNSDirect}), "20260920-130000", state.RevisionFailed, now.Add(-time.Hour))
	saveActive(t, store, serving(t, "api", manifest.Route{Host: "shared.example.com", Path: "/api", DNS: manifest.DNSDirect}))
	for _, host := range []string{"live.example.com", "old.example.com", "shared.example.com", "tried.example.com"} {
		fake.Seed(madeFor("site", host))
	}

	next := serving(t, "site", manifest.Route{Host: "live.example.com"})
	d := Deploy{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}
	plan, err := d.rollout(ctx, next, "20260920-140000", &buildFrom{source: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	retire := plan.Steps[len(plan.Steps)-1]
	const note = "site no longer routes old.example.com, tried.example.com, so any DNS record helios made there goes, if it still points at this machine and no name routed here leads to it; shared.example.com stays, api still routes it"
	if retire.Name != "retire" || retire.Change != "stop the revision this one replaces" || retire.Note != note {
		t.Errorf("the plan says %s: %q (%q)\nwant the note %q", retire.Name, retire.Change, retire.Note, note)
	}

	// Without the integration the step can't remove any.
	unset := d
	unset.Secrets = newSecrets(t)
	if plan, err = unset.rollout(ctx, next, "20260920-140000", &buildFrom{source: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if got := plan.Steps[len(plan.Steps)-1].Note; !strings.HasPrefix(got, "site no longer routes old.example.com, tried.example.com, and any DNS record helios made there stays: cloudflare: not set up") {
		t.Errorf("without the integration the plan says %q", got)
	}

	// What the retire step does once the new revision is live.
	releaseTestRevision(t, store, next, "20260920-140000", state.RevisionFailed, now)
	if err := store.Activate(ctx, "site", "20260920-140000", now); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := pruneRecords(ctx, store, sec, "site", []string{thisMachine}, &out); err != nil {
		t.Fatal(err)
	}
	if got := recordNames(fake); got != "live.example.com shared.example.com" {
		t.Errorf("the deploy left the records of %s:\n%s", got, out.String())
	}
	if strings.Contains(out.String(), "live.example.com") {
		t.Errorf("the deploy says something became of the live record:\n%s", out.String())
	}
}

// wentLive records revisions of an app the way deploys leave them that went live
// one after the other.
func wentLive(t *testing.T, store *state.Store, revisions ...*manifest.Manifest) {
	t.Helper()
	first := time.Now().Add(-time.Hour)
	for i, m := range revisions {
		id, at := fmt.Sprintf("r%d", i+1), first.Add(time.Duration(i)*time.Minute)
		releaseTestRevision(t, store, m, id, state.RevisionFailed, at)
		if err := store.Activate(context.Background(), m.App, id, at); err != nil {
			t.Fatal(err)
		}
	}
}

// The README promises that a record whose route lost its dns: is the person's
// from then on. The revision that had helios keep it stays on record for a
// while, and neither the app's removal nor a later deploy may go by that one.
func TestARecordHandedToAPersonIsTheirs(t *testing.T) {
	ctx := context.Background()
	const host = "live.example.com"
	keeps := serving(t, "site", manifest.Route{Host: host, DNS: manifest.DNSDirect})
	byHand := serving(t, "site", manifest.Route{Host: host})
	moved := serving(t, "site", manifest.Route{Host: "new.example.com"})
	const yours = host + "'s record stays: site routes it without dns:, so it is yours to look after"
	for name, test := range map[string]struct {
		lived      []*manifest.Manifest
		rolledBack bool
		failed     *manifest.Manifest
		// theirs says that the record is a person's, and says what a removal
		// tells about it.
		theirs bool
		says   string
	}{
		"its route lost its dns:":                 {lived: []*manifest.Manifest{keeps, byHand}, theirs: true, says: yours},
		"the route went after that":               {lived: []*manifest.Manifest{keeps, byHand, moved}, theirs: true},
		"a failed deploy asked for it":            {lived: []*manifest.Manifest{byHand}, failed: keeps, theirs: true, says: yours},
		"a rollback brought the dns: back":        {lived: []*manifest.Manifest{keeps, byHand}, rolledBack: true},
		"a deploy brought the dns: back":          {lived: []*manifest.Manifest{keeps, byHand, keeps}},
		"a failed deploy would have handed it on": {lived: []*manifest.Manifest{keeps}, failed: byHand},
	} {
		arrange := func(t *testing.T) (Remove, *cloudflaretest.Server) {
			t.Helper()
			dockertest.New(t)
			store, sec := releaseTestStore(t), newSecrets(t)
			fake := cloudflareStandIn(t, sec)
			fake.Seed(madeFor("site", host))
			wentLive(t, store, test.lived...)
			if test.rolledBack {
				if err := store.Activate(ctx, "site", "r1", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if test.failed != nil {
				releaseTestRevision(t, store, test.failed, "r-failed", state.RevisionFailed, time.Now())
			}
			return Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}, fake
		}
		left := func(t *testing.T, fake *cloudflaretest.Server, by string) {
			t.Helper()
			if there := recordNames(fake) == host; there != test.theirs {
				t.Errorf("after %s the record is there: %t, want %t", by, there, test.theirs)
			}
		}
		t.Run(name+", the app is removed", func(t *testing.T) {
			r, fake := arrange(t)
			plan, err := planRemoval(r, "site")
			if err != nil {
				t.Fatal(err)
			}
			step := plan.Steps[1]
			if named := strings.Contains(step.Change, host); named == test.theirs || step.Note != test.says {
				t.Errorf("the plan says %q (%q), want the note %q", step.Change, step.Note, test.says)
			}
			var out strings.Builder
			if err := step.Apply(ctx, &out); err != nil {
				t.Fatal(err)
			}
			if test.says != "" && out.String() != test.says+"\n" {
				t.Errorf("the step says %q, want %q", out.String(), test.says)
			}
			left(t, fake, "the removal")
		})
		// The first step takes the live revision off, and the plan has to be the
		// same without it.
		t.Run(name+", its removal is interrupted", func(t *testing.T) {
			r, fake := arrange(t)
			if op := interruptRemoval(t, r, RemoveInput{App: "site"}, 1, func() {}); op.Status != state.Succeeded {
				t.Fatalf("the interrupted removal ended %s: %s", op.Status, op.Error)
			}
			left(t, fake, "the removal")
		})
		t.Run(name+", a deploy drops the route", func(t *testing.T) {
			r, fake := arrange(t)
			note, err := retireNote(ctx, r.Store, r.Secrets, moved)
			if err != nil {
				t.Fatal(err)
			}
			if named := strings.Contains(note, host); named == test.theirs {
				t.Errorf("the plan of the deploy says %q", note)
			}
			releaseTestRevision(t, r.Store, moved, "r-next", state.RevisionFailed, time.Now())
			if err := r.Store.Activate(ctx, "site", "r-next", time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := pruneRecords(ctx, r.Store, r.Secrets, "site", []string{thisMachine}, io.Discard); err != nil {
				t.Fatal(err)
			}
			left(t, fake, "the deploy")
		})
	}
}

// Whoever approved a removal read that a record goes unless another app routes
// its host or it points elsewhere. The step then says which it was, for every
// record that it leaves.
func TestARemovalSaysWhyItLeavesARecord(t *testing.T) {
	ctx := context.Background()
	hostname, _ := os.Hostname()
	blog := serving(t, "blog", manifest.Route{Host: "blog.example.com", DNS: manifest.DNSDirect})
	at := func(content, comment string) cloudflaretest.Record {
		return cloudflaretest.Record{Type: "A", Name: "blog.example.com", Content: content, Comment: comment}
	}
	for name, test := range map[string]struct {
		status  state.RevisionStatus
		arrange func(t *testing.T, store *state.Store, sec *secrets.Store)
		record  cloudflaretest.Record
		says    string
	}{
		"the source of a finished move": {
			status: state.RevisionActive,
			arrange: func(t *testing.T, store *state.Store, _ *secrets.Store) {
				if err := saveMigration(store.Path(), moveRecord("source")); err != nil {
					t.Fatal(err)
				}
			},
			record: at("198.51.100.7", dns.Comment("blog", "other")),
			says:   "blog.example.com's A record stays: it points at 198.51.100.7, not at this machine",
		},
		"a target given up before cutover": {
			status: revisionStaged,
			arrange: func(t *testing.T, store *state.Store, _ *secrets.Store) {
				if err := saveMigration(store.Path(), moveRecord("target")); err != nil {
					t.Fatal(err)
				}
			},
			record: at("198.51.100.7", dns.Comment("blog", "vps")),
			says:   "blog.example.com's A record stays: it points at 198.51.100.7, not at this machine",
		},
		"a neighbour whose first deploy failed after its dns step": {
			status: state.RevisionActive,
			arrange: func(t *testing.T, store *state.Store, sec *secrets.Store) {
				api := serving(t, "api", manifest.Route{Host: "blog.example.com", Path: "/api", DNS: manifest.DNSDirect})
				saveAs(t, store, api, state.RevisionFailed)
				mgr, err := DNSManager(sec, []string{thisMachine})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := mgr.Ensure(ctx, "api", "blog.example.com", manifest.DNSDirect, false); err != nil {
					t.Fatal(err)
				}
			},
			record: at(thisMachine, dns.Comment("blog", hostname)),
			says:   "blog.example.com's A record stays: helios made it for api on " + hostname,
		},
		"a record someone made since": {
			status: state.RevisionActive,
			record: at(thisMachine, "for the newsletter"),
			says:   "blog.example.com's A record stays: helios didn't make it",
		},
		"a name that leads elsewhere now": {
			status: state.RevisionActive,
			record: cloudflaretest.Record{Type: "CNAME", Name: "blog.example.com", Content: "pages.example.net"},
			says:   "blog.example.com's CNAME record stays: it leads to pages.example.net, and helios makes only A records",
		},
		// It can lead right back to this machine. Nobody has to look for that.
		"a name that leads here by another one": {
			status: state.RevisionActive,
			record: cloudflaretest.Record{Type: "CNAME", Name: "blog.example.com", Content: "www.example.com"},
			says:   "blog.example.com's CNAME record stays: it leads to www.example.com, and helios makes only A records",
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			fake := cloudflareStandIn(t, sec)
			saveAs(t, store, blog, test.status)
			fake.Seed(test.record)
			// A mail record at the same name is nothing to give a reason for.
			fake.Seed(cloudflaretest.Record{Type: "TXT", Name: "blog.example.com", Content: "v=spf1 -all"})
			if test.arrange != nil {
				test.arrange(t, store, sec)
			}
			plan, err := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}.Plan(ctx, json.RawMessage(`{"app":"blog"}`))
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := plan.Steps[1].Apply(ctx, &out); err != nil {
				t.Fatal(err)
			}
			if out.String() != test.says+"\n" {
				t.Errorf("the step says %q, want %q", out.String(), test.says)
			}
			if got := recordNames(fake); got != "blog.example.com blog.example.com" {
				t.Errorf("the step left %q", got)
			}
		})
	}
}

// The routes are off by the time a removal gets to its records, and the
// containers still run. What Cloudflare refuses to say about a host that only an
// earlier or a failed revision asked for is no reason to stop there. The live
// revision's own records are, and then the way on has to be named.
func TestARemovalStopsOnlyForTheLiveRevisionsRecords(t *testing.T) {
	ctx := context.Background()
	route := func(host string, mode manifest.DNSMode) *manifest.Manifest {
		return serving(t, "site", manifest.Route{Host: host, DNS: mode})
	}
	const refused = "cloudflare refused the request (HTTP 403, code 10000)"
	for name, test := range map[string]struct {
		lived  []*manifest.Manifest
		failed *manifest.Manifest
		says   string
		stops  bool
	}{
		"an earlier revision asked for it":       {lived: []*manifest.Manifest{route("old.example.com", manifest.DNSDirect), route("live.example.com", manifest.DNSManual)}, says: "old.example.com's record stays: " + refused + "\n"},
		"a deploy that failed asked for it":      {lived: []*manifest.Manifest{route("live.example.com", manifest.DNSManual)}, failed: route("new.example.com", manifest.DNSDirect), says: "new.example.com's record stays: " + refused + "\n"},
		"the live revision has helios keep them": {lived: []*manifest.Manifest{route("live.example.com", manifest.DNSDirect)}, failed: route("new.example.com", manifest.DNSDirect), stops: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			cloudflareStandIn(t, sec)
			if _, _, err := integration.Set(sec, integration.CloudflareName, map[string]string{"token": "revoked-token"}); err != nil {
				t.Fatal(err)
			}
			wentLive(t, store, test.lived...)
			if test.failed != nil {
				releaseTestRevision(t, store, test.failed, "r-failed", state.RevisionFailed, time.Now())
			}
			plan, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}, "site")
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			err = plan.Steps[1].Apply(ctx, &out)
			if !test.stops && err != nil {
				t.Errorf("the removal stops: %v", err)
			}
			if test.stops && (err == nil || !strings.Contains(err.Error(), refused) || !strings.Contains(err.Error(), "helios integration set cloudflare") || !strings.Contains(err.Error(), "helios integration remove cloudflare")) {
				t.Errorf("the removal goes on or doesn't name the way: %v", err)
			}
			if out.String() != test.says {
				t.Errorf("the step says %q, want %q", out.String(), test.says)
			}
			// A daemon that is told to stop hasn't learned that anything stays.
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			if err := plan.Steps[1].Apply(stopped, io.Discard); !errors.Is(err, context.Canceled) {
				t.Errorf("a cancelled step ends with %v", err)
			}
		})
	}
}

// Without the integration nothing is removed, and the machine knows that while
// it plans.
func TestARemovalPlanSaysThatRecordsStayWithoutTheIntegration(t *testing.T) {
	ctx := context.Background()
	store := releaseTestStore(t)
	saveActive(t, store, serving(t, "blog", manifest.Route{Host: "blog.example.com", DNS: manifest.DNSDirect}))
	plan, err := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir()}.Plan(ctx, json.RawMessage(`{"app":"blog"}`))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := plan.Steps[1].Apply(ctx, &out); err != nil {
		t.Fatal(err)
	}
	const why = "cloudflare: not set up; run helios integration set cloudflare"
	if plan.Steps[1].Note != "every record stays: "+why || out.String() != "records for [blog.example.com] stay: "+why+"\n" {
		t.Errorf("the plan notes %q, the step says %q", plan.Steps[1].Note, out.String())
	}
}

// A route without dns: has its record kept by hand, and that can be a CNAME to
// a host whose record helios keeps for another app. A deploy only asks what a
// name resolves to and takes it, so whoever leaves has to look.
func TestARecordStaysWhileARoutedNameLeadsToIt(t *testing.T) {
	ctx := context.Background()
	docs := serving(t, "docs", manifest.Route{Host: "docs.example.com"})
	preview := serving(t, "api-pr-nav", manifest.Route{Host: "nav.api.pr.example.com"})
	const www = "www.example.com"
	stays := func(cname, app, host string) string {
		return www + "'s A record stays: the CNAME " + cname + " leads to it, and " + app + " routes " + host
	}
	for name, test := range map[string]struct {
		cnames map[string]string
		more   []cloudflaretest.Record
		others []*manifest.Manifest
		says   string
	}{
		"straight": {
			cnames: map[string]string{"docs.example.com": www}, others: []*manifest.Manifest{docs},
			says: stays("docs.example.com", "docs", "docs.example.com"),
		},
		"through other names": {
			cnames: map[string]string{"docs.example.com": "pages.example.com", "pages.example.com": "cdn.example.com", "cdn.example.com": www}, others: []*manifest.Manifest{docs},
			says: stays("docs.example.com", "docs", "docs.example.com"),
		},
		"by a wildcard over it": {
			cnames: map[string]string{"*.pr.example.com": www}, others: []*manifest.Manifest{preview},
			says: stays("*.pr.example.com", "api-pr-nav", "nav.api.pr.example.com"),
		},
		"through a name that a wildcard covers": {
			cnames: map[string]string{"docs.example.com": "docs.pr.example.com", "*.pr.example.com": www}, others: []*manifest.Manifest{docs},
			says: stays("docs.example.com", "docs", "docs.example.com"),
		},
		"by the wildcard, past a mail record": {
			cnames: map[string]string{"*.pr.example.com": www}, others: []*manifest.Manifest{preview},
			more: []cloudflaretest.Record{{Type: "TXT", Name: "nav.api.pr.example.com", Content: "v=spf1 -all"}},
			says: stays("*.pr.example.com", "api-pr-nav", "nav.api.pr.example.com"),
		},
		"the name has a record of its own": {
			cnames: map[string]string{"*.pr.example.com": www}, others: []*manifest.Manifest{preview},
			more: []cloudflaretest.Record{madeFor("api-pr-nav", "nav.api.pr.example.com")},
		},
		"a closer wildcard has the name": {
			cnames: map[string]string{"*.pr.example.com": www}, others: []*manifest.Manifest{preview},
			more: []cloudflaretest.Record{{Type: "A", Name: "*.api.pr.example.com", Content: thisMachine}},
		},
		"nobody routes the name": {
			cnames: map[string]string{"old.example.com": www, "*.old.example.com": www}, others: []*manifest.Manifest{docs, preview},
		},
		"it leads elsewhere": {
			cnames: map[string]string{"docs.example.com": "docs.example.net", "*.pr.example.com": "pages.example.com", "pages.example.com": "docs.example.com"}, others: []*manifest.Manifest{docs, preview},
		},
		"it leads nowhere": {
			cnames: map[string]string{"docs.example.com": "pages.example.com", "pages.example.com": "docs.example.com"}, others: []*manifest.Manifest{docs},
		},
	} {
		for _, deploy := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", the app is removed", true: ", a deploy drops the host"}[deploy], func(t *testing.T) {
				store, sec := releaseTestStore(t), newSecrets(t)
				fake := cloudflareStandIn(t, sec)
				fake.Seed(madeFor("site", www))
				for name, to := range test.cnames {
					fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: name, Content: to})
				}
				for _, r := range test.more {
					fake.Seed(r)
				}
				for _, m := range test.others {
					saveActive(t, store, m)
				}
				site := serving(t, "site", manifest.Route{Host: www, DNS: manifest.DNSDirect})
				var out strings.Builder
				said := www + "'s record removed"
				if deploy {
					said += "; site no longer routes it"
					releaseTestRevision(t, store, site, "20260920-110000", state.RevisionPrevious, time.Now().Add(-time.Hour))
					saveActive(t, store, serving(t, "site", manifest.Route{Host: "site.example.com"}))
					if err := pruneRecords(ctx, store, sec, "site", []string{thisMachine}, &out); err != nil {
						t.Fatal(err)
					}
				} else {
					saveActive(t, store, site)
					plan, err := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}.Plan(ctx, json.RawMessage(`{"app":"site"}`))
					if err != nil {
						t.Fatal(err)
					}
					if err := plan.Steps[1].Apply(ctx, &out); err != nil {
						t.Fatal(err)
					}
				}
				if test.says != "" {
					said = test.says
				}
				if out.String() != said+"\n" {
					t.Errorf("the step says %q, want %q", out.String(), said)
				}
				if kept := strings.Contains(recordNames(fake), www); kept != (test.says != "") {
					t.Errorf("%s's record is there: %t; the zone holds %s", www, kept, recordNames(fake))
				}
			})
		}
	}
	// An app can drop the host that another of its own names leads to.
	t.Run("the app's own name leads to a host it drops", func(t *testing.T) {
		store, sec := releaseTestStore(t), newSecrets(t)
		fake := cloudflareStandIn(t, sec)
		fake.Seed(madeFor("site", www))
		fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "example.com", Content: www})
		releaseTestRevision(t, store, serving(t, "site", manifest.Route{Host: www, DNS: manifest.DNSDirect}, manifest.Route{Host: "example.com"}), "20260920-110000", state.RevisionPrevious, time.Now().Add(-time.Hour))
		saveActive(t, store, serving(t, "site", manifest.Route{Host: "example.com"}))
		var out strings.Builder
		if err := pruneRecords(ctx, store, sec, "site", []string{thisMachine}, &out); err != nil {
			t.Fatal(err)
		}
		if want := stays("example.com", "site", "example.com") + "\n"; out.String() != want || recordNames(fake) != "example.com "+www {
			t.Errorf("the step says %q, want %q; the zone holds %s", out.String(), want, recordNames(fake))
		}
	})
}

// A removal keeps a record that a routed name leads to, and then no app here
// routes that record's own name. The audit must not offer it for deletion, nor
// the drop take it. Once nothing leads to it any more, both do.
func TestARecordThatARoutedNameNeedsIsNotDropped(t *testing.T) {
	ctx := context.Background()
	const www, pr = "www.example.com", "*.pr.example.com"
	store, sec := releaseTestStore(t), newSecrets(t)
	fake := cloudflareStandIn(t, sec)
	fake.Seed(madeFor("site", www))
	fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "docs.example.com", Content: www})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: pr, Content: thisMachine})
	fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "shop.example.com", Content: "shop.pr.example.com"})
	saveActive(t, store, serving(t, "site", manifest.Route{Host: www, DNS: manifest.DNSDirect}))
	saveActive(t, store, serving(t, "docs", manifest.Route{Host: "docs.example.com"}))
	saveActive(t, store, serving(t, "shop", manifest.Route{Host: "shop.example.com"}))
	plan, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}, "site")
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Steps[1].Apply(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveApp(ctx, "site"); err != nil {
		t.Fatal(err)
	}
	audit := func() map[string]dns.Finding {
		t.Helper()
		routes, err := Routes(ctx, store)
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := DNSManager(sec, []string{thisMachine})
		if err != nil {
			t.Fatal(err)
		}
		findings, err := mgr.Audit(ctx, routes)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]dns.Finding{}
		for _, f := range findings {
			found[f.Host] = f
		}
		return found
	}
	drop := func(host string) error {
		_, err := Drop{Store: store, Secrets: sec, Addresses: machineAddresses}.Plan(ctx, json.RawMessage(`{"host":"`+host+`"}`))
		return err
	}
	needed := map[string]string{
		www: "the CNAME docs.example.com leads to it, and docs routes docs.example.com",
		pr:  "the CNAME shop.example.com leads to it, and shop routes shop.example.com",
	}
	found := audit()
	if f := found[www]; f.Droppable || !strings.Contains(f.What, "made by helios for site") || !strings.Contains(f.What, needed[www]) {
		t.Errorf("the audit says of %s: %q, to drop: %t", www, f.What, f.Droppable)
	}
	if f, listed := found[pr]; listed {
		t.Errorf("the audit lists a wildcard in use: %q, to drop: %t", f.What, f.Droppable)
	}
	for host, why := range needed {
		if err := drop(host); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("dropping %s: %v, want %q", host, err, why)
		}
	}
	// A rollback would bring these routes back.
	for _, app := range []string{"docs", "shop"} {
		if err := store.SetRevisionStatus(ctx, app, "20260920-120000", state.RevisionPrevious); err != nil {
			t.Fatal(err)
		}
	}
	for host, why := range needed {
		if err := drop(host); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("dropping %s from under a previous revision: %v, want %q", host, err, why)
		}
	}
	for _, app := range []string{"docs", "shop"} {
		if err := store.RemoveApp(ctx, app); err != nil {
			t.Fatal(err)
		}
	}
	// The audit reads the zones that hold a routed host.
	saveActive(t, store, serving(t, "blog", manifest.Route{Host: "blog.example.com"}))
	found = audit()
	for host := range needed {
		if !found[host].Droppable {
			t.Errorf("nothing leads to %s any more, and the audit says %q", host, found[host].What)
		}
		if err := drop(host); err != nil {
			t.Errorf("nothing leads to %s any more, and it can't be dropped: %v", host, err)
		}
	}
}
