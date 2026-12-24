package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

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
			for _, says := range []string{"core answers the sign-in for " + test.names + ":", "core.example.com/api/cloud/auth/verify", "remove", "without auth: loom", "helios integration set loom"} {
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

// What helios itself uses is only worth a word when the app is all that answers
// for it: not when another app serves the same address, and not when another of
// several addresses is still there.
func TestARemovalNamesWhatHeliosUsesOnlyWhenNothingElseAnswers(t *testing.T) {
	root := func(app string) *manifest.Manifest { return serving(t, app, manifest.Route{Host: "a.example.com"}) }
	const said = "without site nothing answers at a.example.com, so it stops until you run something"
	for name, test := range map[string]struct {
		leaving, other *manifest.Manifest
		at             []HostPath
		moved          bool
		err            error
		note           string
	}{
		"nothing else serves it":         {leaving: root("site"), at: []HostPath{{"a.example.com", "/"}}, note: said},
		"it isn't the app's":             {leaving: root("site"), at: []HostPath{{"b.example.com", "/"}}},
		"another app has the rest of it": {leaving: root("site"), other: serving(t, "api", manifest.Route{Host: "a.example.com", Path: "/api"}), at: []HostPath{{"a.example.com", "/"}}, note: said},
		"another app has the path":       {leaving: root("site"), other: serving(t, "api", manifest.Route{Host: "a.example.com", Path: "/api"}), at: []HostPath{{"a.example.com", "/api/health"}}},
		"another app takes it over":      {leaving: serving(t, "site", manifest.Route{Host: "a.example.com", Path: "/health"}), other: root("api"), at: []HostPath{{"a.example.com", "/health"}}},
		"a server that isn't on the web": {leaving: serving(t, "site", manifest.Route{Host: "a.example.com", Path: "/webmail"}), at: []HostPath{{Host: "a.example.com"}}, note: said},
		"an address beside it is left":   {leaving: root("site"), at: []HostPath{{"a.example.com", "/"}, {"elsewhere.example.net", "/"}}},
		"both addresses are the app's":   {leaving: serving(t, "site", manifest.Route{Host: "a.example.com"}, manifest.Route{Host: "b.example.com"}), at: []HostPath{{"a.example.com", "/"}, {"b.example.com", "/"}}, note: "without site nothing answers at a.example.com, b.example.com, so it stops until you run something"},
		"two pages of one host":          {leaving: root("site"), at: []HostPath{{"a.example.com", "/up"}, {"a.example.com", "/health"}}, note: said},
		"the app was moved away":         {leaving: root("site"), at: []HostPath{{"a.example.com", "/"}}, moved: true},
		"it has no routes":               {leaving: &manifest.Manifest{App: "site", Workloads: map[string]manifest.Workload{"work": {Kind: manifest.Worker, Image: "example/app:1"}}}, at: []HostPath{{"a.example.com", "/"}}, err: errors.New("ntfy is damaged")},
		"some of it can't be read":       {leaving: root("site"), at: []HostPath{{"a.example.com", "/"}}, err: errors.Join(errors.New("ntfy is damaged"), errors.New("so is email")), note: said + "; what else helios itself needs site for can't be told: ntfy is damaged, so is email"},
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
			plan, err := planRemoval(Remove{Store: store, Secrets: newSecrets(t), StateDir: t.TempDir(), Uses: func() ([]HostUse, error) {
				return []HostUse{{At: test.at, Stops: "it stops", Until: "you run something"}}, test.err
			}}, "site")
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
