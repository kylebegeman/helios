package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/cloudflare/cloudflaretest"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// signInAt points the loom integration at a Core's verify endpoint.
func signInAt(t *testing.T, sec *secrets.Store, url string) {
	t.Helper()
	if _, _, err := integration.Set(sec, integration.LoomName, map[string]string{"verify_url": url}); err != nil {
		t.Fatal(err)
	}
}

func planRemoval(r Remove, app string) (*kernel.Plan, error) {
	return r.Plan(context.Background(), json.RawMessage(`{"app":"`+app+`"}`))
}

// The edge asks the Core about every request to a route marked auth: loom. When
// the Core is an app here and goes, every such route of the others turns its
// visitors away, so its removal is not planned until none depends on it.
func TestTheAppThatAnswersTheSignInIsNotRemovedFromUnderTheOthers(t *testing.T) {
	const verify = "https://core.example.com/api/cloud/auth/verify"
	guarded := func(app string) *manifest.Manifest {
		return serving(t, app, manifest.Route{Host: app + ".example.com", Auth: manifest.AuthLoom})
	}
	core := serving(t, "core", manifest.Route{Host: "core.example.com"})
	for name, test := range map[string]struct {
		leaving *manifest.Manifest
		others  []*manifest.Manifest
		verify  string
		arrange func(t *testing.T, store *state.Store)
		// names are the apps the refusal lists; empty when there is none.
		names string
	}{
		"two apps ask it":                 {leaving: core, others: []*manifest.Manifest{guarded("notes"), guarded("api-pr-nav"), serving(t, "shop", manifest.Route{Host: "shop.example.com"})}, verify: verify, names: "api-pr-nav, notes"},
		"its host is spelled in capitals": {leaving: core, others: []*manifest.Manifest{guarded("notes")}, verify: "https://Core.Example.com/api/cloud/auth/verify", names: "notes"},
		"its path is one of the app's":    {leaving: serving(t, "core", manifest.Route{Host: "core.example.com", Path: "/api"}), others: []*manifest.Manifest{guarded("notes"), serving(t, "landing", manifest.Route{Host: "core.example.com"})}, verify: verify, names: "notes"},
		"another app serves its path":     {leaving: serving(t, "landing", manifest.Route{Host: "core.example.com"}), others: []*manifest.Manifest{guarded("notes"), serving(t, "core", manifest.Route{Host: "core.example.com", Path: "/api"})}, verify: verify},
		"the app serves another path":     {leaving: serving(t, "docs", manifest.Route{Host: "core.example.com", Path: "/docs"}), others: []*manifest.Manifest{guarded("notes")}, verify: verify},
		"the Core is somewhere else":      {leaving: core, others: []*manifest.Manifest{guarded("notes")}, verify: "https://core.example.net/api/cloud/auth/verify"},
		"no sign-in is set up":            {leaving: core, others: []*manifest.Manifest{serving(t, "shop", manifest.Route{Host: "shop.example.com"})}},
		"nobody else asks it":             {leaving: serving(t, "core", manifest.Route{Host: "core.example.com"}, manifest.Route{Host: "admin.example.com", Auth: manifest.AuthLoom}), others: []*manifest.Manifest{serving(t, "shop", manifest.Route{Host: "shop.example.com"})}, verify: verify},
		"only an earlier revision asked it": {leaving: core, others: []*manifest.Manifest{serving(t, "notes", manifest.Route{Host: "notes.example.com"})}, verify: verify,
			arrange: func(t *testing.T, store *state.Store) { saveAs(t, store, guarded("notes"), state.RevisionPrevious) }},
		// The fence stopped its containers, and the machine it moved to answers.
		"it moved to another machine": {leaving: core, others: []*manifest.Manifest{guarded("notes")}, verify: verify,
			arrange: func(t *testing.T, store *state.Store) {
				record := moveRecord("source")
				record.Handoff.App, record.Phase = "core", "captured"
				if err := saveMigration(store.Path(), record); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			saveActive(t, store, test.leaving)
			for _, m := range test.others {
				saveActive(t, store, m)
			}
			if test.verify != "" {
				signInAt(t, sec, test.verify)
			}
			if test.arrange != nil {
				test.arrange(t, store)
			}
			r := Remove{Store: store, Secrets: sec, StateDir: t.TempDir()}
			_, err := planRemoval(r, test.leaving.App)
			if test.names == "" {
				if err != nil {
					t.Fatalf("the removal was refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s was planned away from under %s", test.leaving.App, test.names)
			}
			for _, says := range []string{"core answers the sign-in for " + test.names + ":", "core.example.com/api/cloud/auth/verify", "remove", "without auth: loom, which opens them to everyone", "helios integration set loom", "at any address while core only makes way, as for a restore", "Set it back before core is deployed again"} {
				if !strings.Contains(err.Error(), says) {
					t.Errorf("the refusal doesn't say %q: %v", says, err)
				}
			}
			// Each way it names leads on.
			for _, m := range test.others {
				if _, err := planRemoval(r, m.App); err != nil {
					t.Errorf("%s can't be removed first: %v", m.App, err)
				}
			}
			signInAt(t, sec, "https://core.example.net/api/cloud/auth/verify")
			if _, err := planRemoval(r, test.leaving.App); err != nil {
				t.Errorf("refused with the integration pointed at another Core: %v", err)
			}
		})
	}
}

// A Core can listen at a port of its own, past the edge. The app that publishes
// the port answers the sign-in then, and not the one that serves the name on the
// web.
func TestTheSignInAtAPortIsAnsweredByTheAppThatPublishesIt(t *testing.T) {
	core := &manifest.Manifest{App: "core", Workloads: map[string]manifest.Workload{"api": {Kind: manifest.Worker, Image: "example/app:1", Singleton: true, Ports: []manifest.PublishedPort{{Port: 8443}}}}}
	if err := core.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		verify, answers string
	}{
		"a port of its own":   {"https://core.example.com:8443/api/cloud/auth/verify", "core"},
		"the edge's, spelled": {"https://core.example.com:443/api/cloud/auth/verify", "landing"},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			saveActive(t, store, core)
			saveActive(t, store, serving(t, "landing", manifest.Route{Host: "core.example.com"}))
			saveActive(t, store, serving(t, "notes", manifest.Route{Host: "notes.example.com", Auth: manifest.AuthLoom}))
			signInAt(t, sec, test.verify)
			for _, app := range []string{"core", "landing"} {
				_, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir()}, app)
				if (err != nil) != (app == test.answers) {
					t.Errorf("%s answers the sign-in, and removing %s: %v", test.answers, app, err)
				}
				at := strings.TrimPrefix(strings.Replace(test.verify, ":443/", "/", 1), "https://")
				if err != nil && !strings.Contains(err.Error(), "the edge asks it at "+at+" ") {
					t.Errorf("the refusal doesn't name %s: %v", at, err)
				}
			}
		})
	}
}

// lookingUp has the world's DNS answer for a while: with the addresses given for
// any host, or with none at all.
func lookingUp(t *testing.T, addresses ...string) {
	t.Helper()
	saved, ranges := resolves, cloudflareProxies
	t.Cleanup(func() { resolves, cloudflareProxies = saved, ranges })
	cloudflareProxies = func() []string { return []string{"104.16.0.0/13", "2606:4700::/32"} }
	resolves = func(_ context.Context, host string, machine []string) (bool, []string, error) {
		if len(addresses) == 0 {
			return false, nil, errors.New(host + " doesn't resolve")
		}
		return slices.ContainsFunc(addresses, func(a string) bool { return slices.Contains(machine, a) }), addresses, nil
	}
}

// The last step of helios move out and move in is to remove the app on the
// source, without a fence that says it left. Its name leads to the other machine
// by then, so that is where the edge asks and where helios finds what it uses.
// The old copy can go, and nobody loses anything. As long as nobody can say that
// the name leads away, the copy here counts as the one that answers.
func TestTheOldCopyOfAMovedAppIsNobodysCore(t *testing.T) {
	const host, other = "core.example.com", "198.51.100.7"
	record := func(content string, proxied bool) []cloudflaretest.Record {
		return []cloudflaretest.Record{{Type: "A", Name: host, Content: content, Proxied: proxied}}
	}
	for name, test := range map[string]struct {
		// zone holds what Cloudflare knows of the name; without any, the
		// integration isn't set up. world is what public DNS answers.
		zone      []cloudflaretest.Record
		world     []string
		noRanges  bool
		nameless  bool
		elsewhere bool
	}{
		"its record names the other machine":            {zone: record(other, false), elsewhere: true},
		"its record does behind the proxy":              {zone: record(other, true), world: []string{"104.16.1.1"}, elsewhere: true},
		"its record names this machine behind it":       {zone: record(thisMachine, true), world: []string{"104.16.1.1"}},
		"one of its two records names this machine":     {zone: append(record(other, false), record(thisMachine, false)...)},
		"it is a CNAME that leads to the other machine": {zone: []cloudflaretest.Record{{Type: "CNAME", Name: host, Content: "web2.example.net"}}, world: []string{other}, elsewhere: true},
		"Cloudflare has no record of it":                {zone: []cloudflaretest.Record{{Type: "A", Name: "www.example.com", Content: thisMachine}}, world: []string{other}, elsewhere: true},
		"the world finds the other machine":             {world: []string{other, "2001:db8::7"}, elsewhere: true},
		"the world finds this machine":                  {world: []string{thisMachine}},
		"the world finds only the proxy":                {world: []string{"104.16.1.1"}},
		"the proxy's addresses aren't known":            {world: []string{other}, noRanges: true},
		"the world can't be asked":                      {},
		"this machine's own address isn't known":        {world: []string{other}, nameless: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			signInAt(t, sec, "https://"+host+"/api/cloud/auth/verify")
			if test.zone != nil {
				fake := cloudflareStandIn(t, sec)
				for _, r := range test.zone {
					fake.Seed(r)
				}
			}
			lookingUp(t, test.world...)
			if test.noRanges {
				cloudflareProxies = func() []string { return nil }
			}
			saveActive(t, store, serving(t, "core", manifest.Route{Host: host}))
			saveActive(t, store, serving(t, "notes", manifest.Route{Host: "notes.example.com", Auth: manifest.AuthLoom}))
			r := Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses, Uses: func() ([]HostUse, error) {
				return []HostUse{{At: []HostPath{{Host: host, Path: "/health"}}, Stops: "it stops", Until: "you run something"}}, nil
			}}
			if test.nameless {
				r.Addresses = func(context.Context) []string { return nil }
			}
			if _, err := planRemoval(r, "core"); (err == nil) != test.elsewhere {
				t.Errorf("the name leads elsewhere: %t, and the removal: %v", test.elsewhere, err)
			}
			// With nobody asking for the sign-in, what helios uses is left to say.
			if err := store.SetRevisionStatus(context.Background(), "notes", "20260920-120000", state.RevisionRetired); err != nil {
				t.Fatal(err)
			}
			plan, err := planRemoval(r, "core")
			if err != nil {
				t.Fatal(err)
			}
			if said := plan.Steps[0].Note != ""; said == test.elsewhere {
				t.Errorf("the name leads elsewhere: %t, and the plan says %q", test.elsewhere, plan.Steps[0].Note)
			}
		})
	}
}

// Giving up a move before its cutover is complete starts with removing the app on
// the target, and until that is done the source stays down. If the app is the
// Core, nobody gets in to the apps beside it until the source answers again. The
// plan says that, and a refusal would only make it last.
func TestAMoveOfTheCoreCanBeGivenUp(t *testing.T) {
	for phase, refused := range map[string]bool{"cutting-over": false, "cutover": true} {
		t.Run(phase, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			lookingUp(t, thisMachine)
			signInAt(t, sec, "https://core.example.com/api/cloud/auth/verify")
			saveActive(t, store, serving(t, "core", manifest.Route{Host: "core.example.com"}))
			saveActive(t, store, serving(t, "notes", manifest.Route{Host: "notes.example.com", Auth: manifest.AuthLoom}))
			record := moveRecord("target")
			record.Handoff.App, record.Phase, record.TargetRevision = "core", phase, "20260920-120000"
			if err := saveMigration(store.Path(), record); err != nil {
				t.Fatal(err)
			}
			plan, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir(), Addresses: machineAddresses}, "core")
			if refused {
				if err == nil {
					t.Fatal("the Core that a finished move brought here goes from under notes")
				}
				return
			}
			if err != nil {
				t.Fatalf("the move can't be given up: %v", err)
			}
			if want := "nobody gets in to notes until core answers at core.example.com again, from the machine it came from"; plan.Steps[0].Note != want {
				t.Errorf("the plan says %q, want %q", plan.Steps[0].Note, want)
			}
		})
	}
}

// What helios itself uses is only worth a word when the app is all that answers
// for it: not when another app serves the same address, and not when another of
// several addresses is still there. What has a port of its own is answered by the
// app that publishes it, whoever serves the name on the web.
func TestARemovalNamesWhatHeliosUsesOnlyWhenNothingElseAnswers(t *testing.T) {
	root := func(app string) *manifest.Manifest { return serving(t, app, manifest.Route{Host: "a.example.com"}) }
	web := func(host, path string) HostPath { return HostPath{Host: host, Path: path} }
	mail := []HostPath{{Host: "a.example.com", Port: 587}}
	publishing := func(app string, port manifest.PublishedPort) *manifest.Manifest {
		m := &manifest.Manifest{App: app, Workloads: map[string]manifest.Workload{"work": {Kind: manifest.Worker, Image: "example/app:1", Singleton: true, Ports: []manifest.PublishedPort{port}}}}
		if err := m.Validate(); err != nil {
			t.Fatal(err)
		}
		return m
	}
	smtp := publishing("site", manifest.PublishedPort{Port: 25, HostPort: 587})
	const said = "only site answers what helios asks at a.example.com, so without it it stops until you run something"
	const saidOfMail = "only site answers what helios asks at a.example.com:587, so without it it stops until you run something"
	for name, test := range map[string]struct {
		leaving, other *manifest.Manifest
		at             []HostPath
		// world is what public DNS answers about any host. Without any, this
		// machine doesn't ask.
		world []string
		moved bool
		err   error
		note  string
	}{
		"nothing else serves it":                 {leaving: root("site"), at: []HostPath{web("a.example.com", "/")}, note: said},
		"it isn't the app's":                     {leaving: root("site"), at: []HostPath{web("b.example.com", "/")}},
		"another app has the rest of it":         {leaving: root("site"), other: serving(t, "api", manifest.Route{Host: "a.example.com", Path: "/api"}), at: []HostPath{web("a.example.com", "/")}, note: said},
		"another app has the path":               {leaving: root("site"), other: serving(t, "api", manifest.Route{Host: "a.example.com", Path: "/api"}), at: []HostPath{web("a.example.com", "/api/health")}},
		"another app takes it over":              {leaving: serving(t, "site", manifest.Route{Host: "a.example.com", Path: "/health"}), other: root("api"), at: []HostPath{web("a.example.com", "/health")}},
		"an address beside it is left":           {leaving: root("site"), at: []HostPath{web("a.example.com", "/"), web("elsewhere.example.net", "/")}},
		"both addresses are the app's":           {leaving: serving(t, "site", manifest.Route{Host: "a.example.com"}, manifest.Route{Host: "b.example.com"}), at: []HostPath{web("a.example.com", "/"), web("b.example.com", "/")}, note: "only site answers what helios asks at a.example.com, b.example.com, so without it it stops until you run something"},
		"two pages of one host":                  {leaving: root("site"), at: []HostPath{web("a.example.com", "/up"), web("a.example.com", "/health")}, note: said},
		"the app was moved away":                 {leaving: root("site"), at: []HostPath{web("a.example.com", "/")}, moved: true},
		"it has neither routes nor ports":        {leaving: &manifest.Manifest{App: "site", Workloads: map[string]manifest.Workload{"work": {Kind: manifest.Worker, Image: "example/app:1"}}}, at: []HostPath{web("a.example.com", "/")}, err: errors.New("ntfy is damaged")},
		"some of it can't be read":               {leaving: root("site"), at: []HostPath{web("a.example.com", "/")}, err: errors.Join(errors.New("ntfy is damaged"), errors.New("so is email")), note: said + "; what else helios itself needs site for can't be told: ntfy is damaged, so is email"},
		"a mail server it publishes":             {leaving: smtp, at: mail, world: []string{thisMachine}, note: saidOfMail},
		"the web beside a mail server":           {leaving: root("site"), other: publishing("post", manifest.PublishedPort{Port: 587}), at: mail, world: []string{thisMachine}},
		"a mail server whose name is another's":  {leaving: smtp, other: root("webmail"), at: mail, note: saidOfMail},
		"a mail server on another machine":       {leaving: smtp, at: mail, world: []string{"198.51.100.7"}},
		"a mail server nobody can place":         {leaving: smtp, at: mail},
		"the same number for something else":     {leaving: publishing("site", manifest.PublishedPort{Port: 587, Protocol: "udp"}), at: mail, world: []string{thisMachine}},
		"a port that only this machine can dial": {leaving: publishing("site", manifest.PublishedPort{Port: 587, Address: "127.0.0.1"}), at: mail, world: []string{thisMachine}},
	} {
		t.Run(name, func(t *testing.T) {
			store := releaseTestStore(t)
			saveActive(t, store, test.leaving)
			if test.other != nil {
				saveActive(t, store, test.other)
			}
			if test.moved {
				record := moveRecord("source")
				record.Handoff.App, record.Phase = "site", "captured"
				if err := saveMigration(store.Path(), record); err != nil {
					t.Fatal(err)
				}
			}
			r := Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir(), Uses: func() ([]HostUse, error) {
				return []HostUse{{At: test.at, Stops: "it stops", Until: "you run something"}}, test.err
			}}
			if test.world != nil {
				lookingUp(t, test.world...)
				r.Addresses = machineAddresses
			}
			plan, err := planRemoval(r, "site")
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.Steps[0]; got.Name != "unroute" || got.Note != test.note || !strings.HasPrefix(got.Change, "take the app's routes off the edge; reviewed revisions ") {
				t.Errorf("the %s step says %q (%q), want the note %q", got.Name, got.Change, got.Note, test.note)
			}
		})
	}
}

// Apps can share a host and ask different things of a connection to it. The edge
// takes the strictest, so when the app that asked for Cloudflare's certificate
// leaves, the host opens for the others, and whoever approves that has to know.
func TestARemovalSaysWhichHostsStopAskingForCloudflaresCertificate(t *testing.T) {
	ctx := context.Background()
	quietEdge(t)
	const host = "shared.example.com"
	on := func(app string, mode manifest.OriginPullMode) *manifest.Manifest {
		return serving(t, app, manifest.Route{Host: host, Path: "/" + app, DNS: manifest.DNSProxied, OriginPull: mode})
	}
	const off, optional, required = manifest.OriginPullOff, manifest.OriginPullOptional, manifest.OriginPullRequired
	for name, test := range map[string]struct {
		leaving manifest.OriginPullMode
		others  []*manifest.Manifest
		moved   bool
		// after is what the edge asks for on the host once the app is gone.
		after manifest.OriginPullMode
		note  string
	}{
		"it alone required it":        {leaving: required, others: []*manifest.Manifest{on("api", off), on("docs", off)}, after: off, note: host + " stops asking for Cloudflare's certificate for api, docs, since only shop set origin_pull there"},
		"it alone asked for it":       {leaving: optional, others: []*manifest.Manifest{on("api", off)}, after: off, note: host + " stops asking for Cloudflare's certificate for api, since only shop set origin_pull there"},
		"another only asks for it":    {leaving: required, others: []*manifest.Manifest{on("api", optional), on("docs", off)}, after: optional, note: host + " stops requiring Cloudflare's certificate for api, docs, since only shop set origin_pull: required there"},
		"it was moved away":           {leaving: required, others: []*manifest.Manifest{on("api", off)}, moved: true, after: off, note: host + " stops asking for Cloudflare's certificate for api, since only shop set origin_pull there"},
		"another requires it as well": {leaving: required, others: []*manifest.Manifest{on("api", required)}, after: required},
		"another asks more":           {leaving: optional, others: []*manifest.Manifest{on("api", required)}, after: required},
		"it asked for nothing":        {leaving: off, others: []*manifest.Manifest{on("api", optional)}, after: optional},
		"the host is its own":         {leaving: required, others: []*manifest.Manifest{serving(t, "api", manifest.Route{Host: "api.example.com"})}},
	} {
		t.Run(name, func(t *testing.T) {
			store, sec := releaseTestStore(t), newSecrets(t)
			saveActive(t, store, on("shop", test.leaving))
			for _, m := range test.others {
				saveActive(t, store, m)
			}
			if test.moved {
				record := moveRecord("source")
				record.Handoff.App, record.Phase = "shop", "captured"
				if err := saveMigration(store.Path(), record); err != nil {
					t.Fatal(err)
				}
			}
			plan, err := planRemoval(Remove{Store: store, Secrets: sec, StateDir: t.TempDir()}, "shop")
			if err != nil {
				t.Fatal(err)
			}
			if plan.Steps[0].Name != "unroute" || plan.Steps[0].Note != test.note {
				t.Errorf("the %s step notes %q, want %q", plan.Steps[0].Name, plan.Steps[0].Note, test.note)
			}
			if err := plan.Steps[0].Apply(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			routes, err := edgeRoutes(ctx, store, sec, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range routes {
				if r.Host == host && r.OriginPull != string(test.after) {
					t.Errorf("%s%s asks for %q afterwards, want %q", r.Host, r.Path, r.OriginPull, test.after)
				}
			}
		})
	}
}
