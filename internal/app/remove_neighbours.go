package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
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

// leads asks where a host leads: to this machine, or to another one, as the name
// of an app that was moved does while its old copy still runs here. Cloudflare
// says what a record names, behind its proxy or not, and otherwise there is what
// the world finds. An address of the proxy says nothing. known is false when
// nobody can tell.
func (r Remove) leads(ctx context.Context, host string) (here, known bool) {
	if r.Addresses == nil {
		return false, false
	}
	addrs := r.Addresses(ctx)
	if len(addrs) == 0 {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if r.Secrets != nil {
		if mgr, err := DNSManager(r.Secrets, addrs); err == nil {
			if here, known = mgr.Leads(ctx, host); known {
				return here, true
			}
		}
	}
	here, pointsAt, err := resolves(ctx, host, addrs)
	if err != nil {
		return false, false
	}
	if here {
		return true, true
	}
	proxies := cloudflareProxies()
	return false, len(pointsAt) > 0 && len(proxies) > 0 && !slices.ContainsFunc(pointsAt, func(address string) bool {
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
	if _, err := integration.ParseVerifyURL(loom.VerifyURL); err != nil {
		return "", fmt.Errorf("the loom integration's verify_url: %w", err)
	}
	at := HostPathOf(loom.VerifyURL)
	if !at.servedBy(active) {
		return "", nil
	}
	var guarded []string
	for _, other := range others {
		// Another app's longer path is the one that is asked already.
		if at.Port == 0 && routeReach(&other.m, at.Host, at.Path) > routeReach(active, at.Host, at.Path) {
			return "", nil
		}
		if len(other.m.GuardedRoutes()) > 0 {
			guarded = append(guarded, other.app)
		}
	}
	if len(guarded) == 0 || !r.onThisMachine(ctx, at.Host, active, others) {
		return "", nil
	}
	names := strings.Join(guarded, ", ")
	if givenUp {
		return fmt.Sprintf("nobody gets in to %s until %s answers at %s again, from the machine it came from", names, app, at), nil
	}
	return "", fmt.Errorf("%[1]s answers the sign-in for %[2]s: the edge asks it at %[3]s%[4]s about every request to a route marked auth: loom, so nobody would get in without it. First remove them, or deploy them without auth: loom, which opens them to everyone, or point the integration elsewhere with helios integration set loom: at another Core, or at any address while %[1]s only makes way, as for a restore. Set it back before %[1]s is deployed again; until then nobody gets in",
		app, names, at, at.Path)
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

// HostPath is a host and what is reached there: a path through the edge, or a
// port of its own, which an app publishes past the edge.
type HostPath struct {
	Host, Path string
	// Port is zero for what the edge serves.
	Port int
}

// HostPathOf is where a URL leads. The edge serves the web's own ports, and what
// is at another one is an app that publishes it.
func HostPathOf(raw string) HostPath {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return HostPath{}
	}
	at := HostPath{Host: strings.ToLower(u.Hostname()), Path: u.Path}
	if at.Path == "" {
		at.Path = "/"
	}
	if port, err := strconv.Atoi(u.Port()); err == nil && port != 80 && port != 443 {
		at.Port = port
	}
	return at
}

func (at HostPath) String() string {
	if at.Port == 0 {
		return at.Host
	}
	return net.JoinHostPort(at.Host, strconv.Itoa(at.Port))
}

// servedBy reports whether an app is what answers there, as far as its manifest
// can say. A port says nothing of the names that lead to it.
func (at HostPath) servedBy(m *manifest.Manifest) bool {
	if at.Port == 0 {
		return routeReach(m, at.Host, at.Path) > 0
	}
	return slices.ContainsFunc(m.PublishedPorts(), func(p manifest.Published) bool {
		ip, err := netip.ParseAddr(p.Address)
		return p.OnHost() == at.Port && p.Proto() == "tcp" && (err != nil || !ip.IsLoopback())
	})
}

// onThisMachine reports whether a host is reached here, as far as anyone can
// tell. An app that routes it says so, unless its name is known to lead away.
func (r Remove) onThisMachine(ctx context.Context, host string, active *manifest.Manifest, others []neighbour) bool {
	if here, known := r.leads(ctx, host); known {
		return here
	}
	return slices.Contains(active.Hosts(), host) || slices.ContainsFunc(others, func(other neighbour) bool { return slices.Contains(other.m.Hosts(), host) })
}

// usesNote says what helios itself loses with an app: whatever it uses that only
// the app answers for, at a host that leads here. That is said and not refused,
// because a person can mean to replace what the app was for.
func (r Remove) usesNote(ctx context.Context, app string, active *manifest.Manifest, others []neighbour) string {
	if r.Uses == nil || len(active.Hosts()) == 0 && len(active.PublishedPorts()) == 0 {
		return ""
	}
	uses, err := r.Uses()
	note := ""
	for _, use := range uses {
		var lost []string
		for _, at := range use.At {
			elsewhere := func(other neighbour) bool { return at.servedBy(&other.m) }
			if at.servedBy(active) && !slices.ContainsFunc(others, elsewhere) && r.onThisMachine(ctx, at.Host, active, others) {
				lost = append(lost, at.String())
			}
		}
		if len(lost) > 0 && len(lost) == len(use.At) {
			slices.Sort(lost)
			note = notes(note, fmt.Sprintf("only %s answers what helios asks at %s, so without it %s until %s", app, strings.Join(slices.Compact(lost), ", "), use.Stops, use.Until))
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
