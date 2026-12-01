package cloudflare_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/cloudflare"
)

func TestCloudflareResponseErrorsKeepOnlyStatusAndCode(t *testing.T) {
	const note = "fixture-private-note"
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"provider refusal", `{"errors":[{"code":10000,"message":"fixture-private-note"}]}`, 403, "10000"},
		{"invalid JSON", note, 502, "502"},
		{"HTTP refusal overrides success", `{"success":true,"result":[]}`, 403, "403"},
		{"invalid result", `{"success":true,"result":[{"ttl":1e999,"name":"fixture-private-note","id":"r"}]}`, 200, "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := cloudflare.New("fixture-token")
			c.Base = srv.URL
			_, err := c.Records(context.Background(), "zone", "")
			if err == nil || strings.Contains(err.Error(), note) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected response error: %v", err)
			}
		})
	}
}

func TestCloudflareTransportErrorsOmitResponseHeadersAndKeepCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://example.invalid:fixture-private-note")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	c := cloudflare.New("")
	c.Base = srv.URL
	if _, err := c.Zones(t.Context()); err == nil || strings.Contains(err.Error(), "fixture-private-note") {
		t.Fatalf("unexpected redirect error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Zones(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestCloudflareRefusesAnOversizedAnswerWithACompleteJSONPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"success":true,"result":[]}`, strings.Repeat(" ", 4<<20))
	}))
	defer srv.Close()
	c := cloudflare.New("")
	c.Base = srv.URL
	if _, err := c.Zones(context.Background()); err == nil {
		t.Fatal("accepted an oversized response")
	}
}

func TestInvalidPublishedRangeIsKeptOutOfTheError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"success":true,"result":{"ipv4_cidrs":["fixture-private-note"]}}`)
	}))
	defer srv.Close()
	c := cloudflare.New("")
	c.Base = srv.URL
	if _, err := c.IPs(context.Background()); err == nil || strings.Contains(err.Error(), "fixture-private-note") {
		t.Fatalf("unexpected range error: %v", err)
	}
}
