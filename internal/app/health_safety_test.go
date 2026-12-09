package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/manifest"
)

func TestHTTPReadinessProbeStopsWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())
	done := make(chan bool, 1)
	go func() {
		ok, _ := probeReady(ctx, nil, "container", &docker.Info{IPs: map[string]string{"private": u.Hostname()}}, manifest.Workload{Port: port, Health: &manifest.Health{Path: "/ready"}})
		done <- ok
	}()
	<-entered
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("cancelled readiness succeeded")
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("readiness request ignored operation cancellation")
	}
}

func TestVerificationRejectsATruncatedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("ready"))
	}))
	defer server.Close()
	check := manifest.Check{URL: server.URL, Contains: "ready"}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, check.URL, nil)
	if err := evaluateCheck(check, server.Client(), req, time.Second); err == nil || !strings.Contains(err.Error(), "response") {
		t.Fatalf("truncated response accepted: %v", err)
	}
}

func TestReadinessTimeoutBoundsAnInFlightProbe(t *testing.T) {
	fake := dockertest.New(t)
	entered := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+dockertest.APIVersion)
		if path == "/containers/slow-ready/json" {
			json.NewEncoder(w).Encode(map[string]any{"Id": "slow-id", "Name": "/slow-ready", "State": map[string]any{"Running": true}, "Config": map[string]any{}, "NetworkSettings": map[string]any{"Networks": map[string]any{"private": map[string]string{"IPAddress": "127.0.0.1"}}}})
			return
		}
		if path == "/ready" {
			close(entered)
			<-r.Context().Done()
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	t.Setenv("DOCKER_HOST", "tcp"+strings.TrimPrefix(proxy.URL, "http"))
	u, _ := url.Parse(proxy.URL)
	port, _ := strconv.Atoi(u.Port())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine, err := docker.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	done := make(chan error, 1)
	go func() {
		done <- waitReady(ctx, engine, "slow-ready", manifest.Workload{Port: port, Health: &manifest.Health{Path: "/ready", Timeout: "40ms"}})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("readiness probe did not start")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("timed out probe was ready")
		}
	case <-time.After(250 * time.Millisecond):
		cancel()
		<-done
		t.Fatal("in-flight probe exceeded the configured readiness timeout")
	}
}

func TestHealthCommandReportsExitCodeTimeoutAndBoundedOutput(t *testing.T) {
	dockerCLI(t, `
case "$HEALTH_CASE" in
	ok)
		exit 0
		;;
	silent)
		exit 7
		;;
	nonwordy)
		printf '503\n' >&2
		exit 22
		;;
	both)
		printf 'checking idle socket\n'
		printf 'dial tcp 127.0.0.1:993: connection refused\n' >&2
		exit 3
		;;
	oversized)
		i=1
		while [ "$i" -le 100 ]; do
			printf 'noise line %03d padding padding padding padding padding\n' "$i"
			i=$((i + 1))
		done
		printf 'final failure line\n' >&2
		exit 2
		;;
	longline)
		printf 'error: ' >&2
		i=1
		while [ "$i" -le 200 ]; do
			printf 'abcdefghij' >&2
			i=$((i + 1))
		done
		printf '\n' >&2
		exit 4
		;;
	timeout)
		printf 'connecting to imap.example.com:993\n' >&2
		if [ -n "$HEALTH_READY" ]; then
			: > "$HEALTH_READY"
		fi
		exec sleep 10
		;;
esac
exit 99
`)
	var engine docker.Engine

	t.Run("healthy", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "ok")
		if err := HealthCommand(t.Context(), &engine, "c", []string{"/check"}); err != nil {
			t.Fatalf("healthy command failed: %v", err)
		}
	})

	t.Run("silent exit surfaces exit code", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "silent")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil || !strings.Contains(err.Error(), "exit code 7") {
			t.Fatalf("got %v, want exit code 7", err)
		}
	})

	t.Run("short non-wordy stderr surfaces exit code and output", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "nonwordy")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil || !strings.Contains(err.Error(), "exit code 22") || !strings.Contains(err.Error(), "503") {
			t.Fatalf("got %v, want exit code 22 and output 503", err)
		}
	})

	t.Run("stdout and stderr surface exit code and output", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "both")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil {
			t.Fatal("expected failure")
		}
		msg := err.Error()
		for _, want := range []string{"exit code 3", "checking idle socket", "connection refused"} {
			if !strings.Contains(msg, want) {
				t.Errorf("got %q, want substring %q", msg, want)
			}
		}
	})

	t.Run("oversized output is bounded and keeps trailing detail", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "oversized")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil {
			t.Fatal("expected failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "exit code 2") || !strings.Contains(msg, "final failure line") {
			t.Fatalf("got %q, want exit code 2 and trailing output", msg)
		}
		if len(msg) > 640 {
			t.Fatalf("error message is not bounded: %d bytes (%q)", len(msg), msg)
		}
	})

	t.Run("single oversized line is omitted rather than sliced", func(t *testing.T) {
		t.Setenv("HEALTH_CASE", "longline")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil {
			t.Fatal("expected failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "exit code 4") || !strings.Contains(msg, healthCommandLineOmitted) {
			t.Fatalf("got %q, want exit code 4 and omitted-line placeholder", msg)
		}
		if strings.Contains(msg, "abcdefghij") {
			t.Fatalf("oversized line was sliced instead of omitted: %q", msg)
		}
		if len(msg) > 640 {
			t.Fatalf("error message is not bounded: %d bytes", len(msg))
		}
	})

	t.Run("timeout surfaces timeout reason and partial stderr", func(t *testing.T) {
		ready := filepath.Join(t.TempDir(), "ready")
		t.Setenv("HEALTH_CASE", "timeout")
		t.Setenv("HEALTH_READY", ready)
		ctx := newManualDeadlineContext(t.Context())
		defer ctx.expire()
		done := make(chan error, 1)
		go func() {
			done <- HealthCommand(ctx, &engine, "c", []string{"/check"})
		}()
		waitForReadyFile(t, ready, 5*time.Second)
		ctx.expire()
		err := <-done
		if err == nil {
			t.Fatal("expected timeout error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "timed out") || strings.Contains(msg, "30s") || !strings.Contains(msg, "connecting to imap.example.com:993") {
			t.Fatalf("got %q, want timeout reason without 30s and partial output", msg)
		}
	})

	t.Run("built-in timeout names duration and preserves partial stderr", func(t *testing.T) {
		saved := healthCommandTimeout
		healthCommandTimeout = time.Second
		t.Cleanup(func() { healthCommandTimeout = saved })
		t.Setenv("HEALTH_CASE", "timeout")
		t.Setenv("HEALTH_READY", "")
		err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "timed out after 1s") || !strings.Contains(msg, "connecting to imap.example.com:993") {
			t.Fatalf("got %q, want built-in timeout duration and partial output", msg)
		}
	})

	t.Run("canceled context reports cancellation", func(t *testing.T) {
		ready := filepath.Join(t.TempDir(), "ready")
		t.Setenv("HEALTH_CASE", "timeout")
		t.Setenv("HEALTH_READY", ready)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- HealthCommand(ctx, &engine, "c", []string{"/check"})
		}()
		waitForReadyFile(t, ready, 5*time.Second)
		cancel()
		err := <-done
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "was canceled") || !strings.Contains(msg, "connecting to imap.example.com:993") {
			t.Fatalf("got %q, want cancellation reason and partial output", msg)
		}
	})

	t.Run("host docker execution errors keep invocation context", func(t *testing.T) {
		t.Run("missing docker binary", func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
			if err == nil {
				t.Fatal("expected missing-docker error")
			}
			msg := err.Error()
			if !strings.Contains(msg, `exec: "docker":`) {
				t.Fatalf("got %q, want host docker exec context", msg)
			}
		})
		t.Run("unexecable docker binary", func(t *testing.T) {
			badBin := t.TempDir()
			badDocker := filepath.Join(badBin, "docker")
			if err := os.WriteFile(badDocker, []byte("#!/nonexistent/helios-test-interpreter\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", badBin)
			err := HealthCommand(t.Context(), &engine, "c", []string{"/check"})
			if err == nil {
				t.Fatal("expected fork/exec error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "fork/exec") || !strings.Contains(msg, badDocker) {
				t.Fatalf("got %q, want fork/exec path context for %q", msg, badDocker)
			}
		})
	})

	t.Run("snippet never slices lines mid-line across secret boundaries", func(t *testing.T) {
		const secret = "tok_fake_boundary_secret_value"
		const prefix = "tok_fake"
		const suffix = "secret_value"

		single := strings.Repeat("x", 500) + secret
		if got := healthCommandSnippet(single); got != healthCommandLineOmitted {
			t.Fatalf("single oversized line got %q, want %q", got, healthCommandLineOmitted)
		}

		// Short trailing line after a 512-byte line must keep the whole short line
		// without slicing the preceding line from the left.
		shortTail := "xauth=" + secret + strings.Repeat("y", healthCommandOutputMax-len("xauth=")-len(secret)) + "\n503\n"
		if got := healthCommandSnippet(shortTail); got != "… 503" {
			t.Fatalf("short trailing line got %q, want %q", got, "… 503")
		}

		// Preceding fitting line is kept while trailing oversized line is omitted.
		mixed := "checking socket\n" + strings.Repeat("x", 500) + secret + "\n" + strings.Repeat("z", 600) + "\n"
		wantMixed := "checking socket | " + healthCommandLineOmitted
		if got := healthCommandSnippet(mixed); got != wantMixed || strings.Contains(got, prefix) || strings.Contains(got, suffix) {
			t.Fatalf("mixed output got %q, want %q", got, wantMixed)
		}

		// A 512-byte trailing line after earlier output fits whole without slicing.
		exact := "earlier\n" + strings.Repeat("a", healthCommandOutputMax)
		if got := healthCommandSnippet(exact); got != strings.Repeat("a", healthCommandOutputMax) {
			t.Fatalf("exact 512-byte tail got %d bytes (%q), want exact whole line", len(got), got)
		}
	})

	t.Run("snippet stays valid UTF-8 and bounded on multibyte and control input", func(t *testing.T) {
		got := healthCommandSnippet("a\x00\x1bb\r\n" + strings.Repeat("漢", 300))
		if !utf8.ValidString(got) || len(got) > healthCommandOutputMax || strings.ContainsAny(got, "\x00\x1b\r\n") {
			t.Fatalf("invalid snippet (%d bytes): %q", len(got), got)
		}
		if !strings.Contains(got, "ab") || strings.Contains(got, "漢") {
			t.Fatalf("got %q, want intact clean line and omitted oversized line", got)
		}
	})
}

type manualDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{Context: parent, done: make(chan struct{})}
}

func (c *manualDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *manualDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *manualDeadlineContext) expire() {
	c.once.Do(func() { close(c.done) })
}

func waitForReadyFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for ready marker %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
