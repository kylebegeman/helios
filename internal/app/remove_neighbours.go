package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

// neighbour is an app that goes on running here when another one leaves.
type neighbour struct {
	app string
	m   manifest.Manifest
}

// neighboursOf are the apps that stay when app leaves, in order. going are the
// ones that the same run takes away.
func neighboursOf(ctx context.Context, store *state.Store, app string, going map[string]bool) ([]neighbour, error) {
	active, err := store.ActiveRevisions(ctx)
	if err != nil {
		return nil, err
	}
	var out []neighbour
	for _, rev := range active {
		if rev.App == app || going[rev.App] {
			continue
		}
		n := neighbour{app: rev.App}
		if err := json.Unmarshal(rev.Manifest, &n.m); err != nil {
			return nil, fmt.Errorf("revision %s/%s manifest: %w", rev.App, rev.ID, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// routeReach is how closely an app's routes fit a URL: the length of the path
// prefix that takes it, or zero when none does. Between apps that share a host
// the edge goes by the longest.
func routeReach(m *manifest.Manifest, host, path string) int {
	_, _, route, ok := m.RouteFor(host, path)
	if !ok {
		return 0
	}
	return len(route.NormalizedPath())
}

// checkSignIn refuses to take away the app that answers the sign-in for others.
// The edge asks the loom integration's verify_url about every request to a
// route marked auth: loom, and lets none through that it gets no answer to.
func (r Remove) checkSignIn(app string, active *manifest.Manifest, others []neighbour) error {
	if r.Secrets == nil {
		return nil
	}
	loom, err := integration.LoadLoom(r.Secrets)
	if errors.Is(err, integration.ErrNotSet) || err == nil && loom == nil {
		return nil
	}
	if err != nil {
		return err
	}
	verify, err := integration.ParseVerifyURL(loom.VerifyURL)
	if err != nil {
		return fmt.Errorf("the loom integration's verify_url: %w", err)
	}
	host := strings.ToLower(verify.Host)
	path, _, _ := strings.Cut(verify.Path, "?")
	reach := routeReach(active, host, path)
	var guarded []string
	for _, other := range others {
		if routeReach(&other.m, host, path) > reach {
			return nil
		}
		if len(other.m.GuardedRoutes()) > 0 {
			guarded = append(guarded, other.app)
		}
	}
	if reach == 0 || len(guarded) == 0 {
		return nil
	}
	return fmt.Errorf("%s answers the sign-in for %s: the edge asks it at %s%s about every request to a route marked auth: loom, so nobody would get in without it. First remove them, deploy them without auth: loom, or point the integration at another Core with helios integration set loom",
		app, strings.Join(guarded, ", "), host, path)
}
