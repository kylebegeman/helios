package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
