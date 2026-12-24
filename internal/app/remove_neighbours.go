package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/kylebegeman/helios/internal/edge"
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

// resolves asks the world's DNS where a host points. Tests replace it.
var resolves = edge.Resolves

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

// leadsAway reports whether a host is known to lead to another machine, as the
// name of an app that was moved does while its old copy still runs here.
// Cloudflare says what a record names, behind its proxy or not, and otherwise
// there is what the world finds. An address of the proxy says nothing, and
// whatever can't be told counts as leading here.
func (r Remove) leadsAway(ctx context.Context, host string) bool {
	if r.Addresses == nil {
		return false
	}
	addrs := r.Addresses(ctx)
	if len(addrs) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if r.Secrets != nil {
		if mgr, err := DNSManager(r.Secrets, addrs); err == nil {
			if here, known := mgr.Leads(ctx, host); known {
				return !here
			}
		}
	}
	here, pointsAt, err := resolves(ctx, host, addrs)
	proxies := cloudflareProxies()
	if err != nil || here || len(pointsAt) == 0 || len(proxies) == 0 {
		return false
	}
	return !slices.ContainsFunc(pointsAt, func(address string) bool {
		ip, err := netip.ParseAddr(address)
		return err != nil || slices.ContainsFunc(proxies, func(proxy string) bool {
			prefix, err := netip.ParsePrefix(proxy)
			return err != nil || prefix.Contains(ip)
		})
	})
}

// signIn refuses to take away the app that answers the sign-in for others. The
// edge asks the loom integration's verify_url about every request to a route
// marked auth: loom, and lets none through that it gets no answer to. A move to
// this machine that is givenUp goes back to where the app came from, and only the
// removal here lets it answer there again, so that is said and not refused.
func (r Remove) signIn(ctx context.Context, app string, active *manifest.Manifest, others []neighbour, givenUp bool) (note string, err error) {
	if r.Secrets == nil {
		return "", nil
	}
	loom, err := integration.LoadLoom(r.Secrets)
	if errors.Is(err, integration.ErrNotSet) || err == nil && loom == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	verify, err := integration.ParseVerifyURL(loom.VerifyURL)
	if err != nil {
		return "", fmt.Errorf("the loom integration's verify_url: %w", err)
	}
	host := strings.ToLower(verify.Host)
	path, _, _ := strings.Cut(verify.Path, "?")
	reach := routeReach(active, host, path)
	var guarded []string
	for _, other := range others {
		if routeReach(&other.m, host, path) > reach {
			return "", nil
		}
		if len(other.m.GuardedRoutes()) > 0 {
			guarded = append(guarded, other.app)
		}
	}
	if reach == 0 || len(guarded) == 0 || r.leadsAway(ctx, host) {
		return "", nil
	}
	names := strings.Join(guarded, ", ")
	if givenUp {
		return fmt.Sprintf("nobody gets in to %s until %s answers at %s again, from the machine it came from", names, app, host), nil
	}
	return "", fmt.Errorf("%[1]s answers the sign-in for %[2]s: the edge asks it at %[3]s%[4]s about every request to a route marked auth: loom, so nobody would get in without it. First remove them, or deploy them without auth: loom, which opens them to everyone, or point the integration elsewhere with helios integration set loom: at another Core, or at any address while %[1]s only makes way, as for a restore. Set it back before %[1]s is deployed again; until then nobody gets in",
		app, names, host, path)
}

// HostUse is something helios itself reaches at a public host, which an app on
// this machine can be the one to answer for.
type HostUse struct {
	// At is where it is reached. When there are several, one that answers is
	// enough.
	At []HostPath
	// Stops says what stops working when none of them answers, and Until which
	// command has helios use another host.
	Stops, Until string
}

// HostPath is a host, and the path there for what is reached through the edge. A
// mail server has none.
type HostPath struct{ Host, Path string }

func (at HostPath) servedBy(m *manifest.Manifest) bool {
	if at.Path == "" {
		return slices.Contains(m.Hosts(), at.Host)
	}
	return routeReach(m, at.Host, at.Path) > 0
}

// usesNote says what helios itself loses with an app: whatever it uses that
// only the app's routes answer for, at a host that leads here. That is said and
// not refused, because a person can mean to replace what the app was for.
func (r Remove) usesNote(ctx context.Context, app string, active *manifest.Manifest, others []neighbour) string {
	if r.Uses == nil || len(active.Hosts()) == 0 {
		return ""
	}
	uses, err := r.Uses()
	note := ""
	for _, use := range uses {
		var hosts []string
		lost := 0
		for _, at := range use.At {
			elsewhere := func(other neighbour) bool { return at.servedBy(&other.m) }
			if !at.servedBy(active) || slices.ContainsFunc(others, elsewhere) || r.leadsAway(ctx, at.Host) {
				continue
			}
			lost++
			if !slices.Contains(hosts, at.Host) {
				hosts = append(hosts, at.Host)
			}
		}
		if lost > 0 && lost == len(use.At) {
			note = notes(note, fmt.Sprintf("without %s nothing answers at %s, so %s until %s", app, strings.Join(hosts, ", "), use.Stops, use.Until))
		}
	}
	if err != nil {
		note = notes(note, fmt.Sprintf("what else helios itself needs %s for can't be told: %s", app, strings.ReplaceAll(err.Error(), "\n", ", ")))
	}
	return note
}

// originPullNote says which hosts ask less of a connection once an app is gone.
// The edge checks a host by the strictest origin-pull mode any of its apps asks
// for, so the one that leaves can open it for the others.
func originPullNote(app string, active *manifest.Manifest, others []neighbour) string {
	note := ""
	asked := active.OriginPullHosts()
	for _, host := range sortedKeys(asked) {
		left := manifest.OriginPullOff
		var sharing []string
		for i := range others {
			if !slices.Contains(others[i].m.Hosts(), host) {
				continue
			}
			sharing = append(sharing, others[i].app)
			if mode := others[i].m.OriginPullHosts()[host]; mode.Stricter(left) {
				left = mode
			}
		}
		if len(sharing) == 0 || !asked[host].Stricter(left) {
			continue
		}
		stops, set := "asking for", "origin_pull"
		if left != manifest.OriginPullOff {
			stops, set = "requiring", "origin_pull: required"
		}
		note = notes(note, fmt.Sprintf("%s stops %s Cloudflare's certificate for %s, since only %s set %s there", host, stops, strings.Join(sharing, ", "), app, set))
	}
	return note
}
