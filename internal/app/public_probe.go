package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/kylebegeman/helios/internal/edge"
	"github.com/kylebegeman/helios/internal/publicwatch"
)

func publicWatchRedirect(next *http.Request, via []*http.Request) error {
	if len(via) >= 10 || publicwatch.Validate(next.URL.String()) != nil {
		return http.ErrUseLastResponse
	}
	return nil
}

// publicTransport uses public DNS and checks the actual destination of each
// connection, including redirects and every address tried after a DNS lookup.
// Only an operator-configured numeric endpoint can opt into a local connection.
func publicTransport(registered string) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Resolver: edge.PublicResolver, Control: publicDestination}
	transport := &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second}
	u, err := url.Parse(registered)
	if err != nil || net.ParseIP(u.Hostname()) == nil {
		return transport
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	endpoint := net.JoinHostPort(u.Hostname(), port)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == endpoint {
			literal := &net.Dialer{Timeout: dialer.Timeout}
			return literal.DialContext(ctx, network, address)
		}
		return dialer.DialContext(ctx, network, address)
	}
	return transport
}

// These special-use ranges include shared, reserved and transition networks
// which netip classifies as global unicast. IPv6 destinations must also fall
// within its currently allocated global unicast space.
var nonPublicProbePrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicDestination(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err == nil {
		ip := ap.Addr().Unmap()
		if ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || globalIPv6.Contains(ip)) {
			for _, prefix := range nonPublicProbePrefixes {
				if prefix.Contains(ip) {
					return errPrivateDestination
				}
			}
			return nil
		}
	}
	return errPrivateDestination
}

var errPrivateDestination = errors.New("public check requires a publicly routable destination")
