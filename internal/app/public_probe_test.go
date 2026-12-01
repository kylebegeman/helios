package app

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kylebegeman/helios/internal/manifest"
)

func TestManifestPublicCheckRequiresAPublicDestination(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer srv.Close()

	err := runCheck(t.Context(), manifest.Check{URL: srv.URL})
	if err == nil || requests.Load() != 0 {
		t.Error("a manifest edge check must select a public destination")
	}
}

func TestRegisteredNumericWatchIsLimitedToItsSelectedLocalEndpoint(t *testing.T) {
	var requests atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			http.Redirect(w, r, other.URL, http.StatusFound)
		}
	}))
	defer origin.Close()

	if got := PublicWatchProblem(t.Context(), origin.URL); got != "" {
		t.Fatalf("configured local endpoint failed: %s", got)
	}
	if got := PublicWatchProblem(t.Context(), origin.URL+"/next"); got == "" || requests.Load() != 0 {
		t.Error("a redirect selected a second local endpoint")
	}
}

func TestPublicWatchMayFollowAPublicCrossOriginRedirect(t *testing.T) {
	from := httptest.NewRequest(http.MethodGet, "https://service.example.test", nil)
	next := httptest.NewRequest(http.MethodGet, "https://status.example.test/health", nil)
	if err := publicWatchRedirect(next, []*http.Request{from}); err != nil {
		t.Fatal("redirect to a public health URL was refused")
	}
}

func TestPublicProbeChecksTheResolvedAddressOfEachConnection(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "[::ffff:127.0.0.1]:443", "10.0.0.1:443",
		"100.64.0.1:443", "169.254.1.1:443", "0.0.0.0:443", "224.0.0.1:443", "[fd00::1]:443",
		"[fe80::1%eth0]:443", "[64:ff9b::1]:443", "[2002::1]:443", "198.18.0.1:443"} {
		if publicDestination("tcp", addr, nil) == nil {
			t.Errorf("accepted special-use destination %s", addr)
		}
	}
	for _, addr := range []string{"1.1.1.1:443", "[2606:4700::1111]:443"} {
		if publicDestination("tcp", addr, nil) != nil {
			t.Errorf("refused global destination %s", addr)
		}
	}
}
