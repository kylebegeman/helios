package watch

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/incident"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

func TestHealthProbeCannotSucceedByRedirectingOutsideItsContainer(t *testing.T) {
	var outsideRequests atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideRequests.Add(1)
	}))
	defer outside.Close()
	container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, outside.URL, http.StatusFound)
	}))
	defer container.Close()
	u, err := url.Parse(container.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	info := &docker.Info{IPs: map[string]string{docker.EdgeNetwork: u.Hostname()}}
	workload := manifest.Workload{Kind: manifest.Web, Port: port, Health: &manifest.Health{Path: "/health"}}
	problem := healthProblem(context.Background(), info, workload)
	if problem == "" {
		t.Error("a response from outside the container certified its health")
	}
	if got := outsideRequests.Load(); got != 0 {
		t.Errorf("the direct health probe made %d requests outside the container", got)
	}
}

func TestHealthProbeFollowsRedirectsWithinItsContainer(t *testing.T) {
	container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			http.Redirect(w, r, "/ready", http.StatusFound)
		case "/ready":
			w.WriteHeader(http.StatusNoContent)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer container.Close()
	u, err := url.Parse(container.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	info := &docker.Info{IPs: map[string]string{docker.EdgeNetwork: u.Hostname()}}
	workload := manifest.Workload{Kind: manifest.Web, Port: port, Health: &manifest.Health{Path: "/health"}}
	if problem := healthProblem(context.Background(), info, workload); problem != "" {
		t.Fatalf("a healthy redirect within the container failed: %s", problem)
	}
	workload.Health.Path = "/loop"
	if problem := healthProblem(context.Background(), info, workload); !strings.Contains(problem, "10 redirects") {
		t.Fatalf("a redirect loop did not report its bound: %s", problem)
	}
	workload.Health.Path = "/missing"
	if problem := healthProblem(context.Background(), info, workload); problem != "answers 404 Not Found" {
		t.Fatalf("an unsuccessful health response was accepted: %s", problem)
	}
}

func TestPublicWatchesRequire200AndMayFollowSameOriginRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	w, now := newWatcher(t, nil)
	for _, path := range []string{"/ok", "/empty", "/down", "/redirect"} {
		if err := w.Store.AddWatch(ctx, server.URL+path, *now); err != nil {
			t.Fatal(err)
		}
	}
	p := NewProber(w.Store)
	conditions := p.watches(ctx)
	if len(conditions) != 2 {
		t.Fatalf("want only the 204 and 503 watches to fail, got %+v", conditions)
	}
	byKey := map[string]Condition{}
	for _, c := range conditions {
		byKey[c.Key] = c
	}
	for _, path := range []string{"/empty", "/down"} {
		c := byKey["watch:"+server.URL+path]
		if c.Key == "" || c.Unknown || c.Severity != state.SeverityCritical || !strings.Contains(c.Message, "want 200") {
			t.Errorf("watch %s did not report its failed status assertion: %+v", path, c)
		}
	}
}

func TestWatchProbeAndStoredRecoveryExposeOnlyPublicDiagnostics(t *testing.T) {
	const marker = "fixture-probe-detail"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/next?version="+marker, http.StatusFound)
	}))
	defer server.Close()
	n := &fakeNotifier{}
	w, now := newWatcher(t, n)
	if err := w.Store.AddWatch(t.Context(), server.URL, *now); err != nil {
		t.Fatal(err)
	}
	alterState(t, w.Store, "INSERT INTO watches VALUES ('"+server.URL+"/old?version="+marker+"', 0)")
	found := NewProber(w.Store).watches(t.Context())
	if requests.Load() != 1 || len(found) != 2 {
		t.Error("the prober must skip a disabled registration and stop at an invalid redirect")
	}
	for _, c := range found {
		if strings.Contains(c.Key+c.Subject+c.Message, marker) {
			t.Error("the prober returned private request or transport text")
		}
	}
	for _, raw := range []string{server.URL, server.URL + "?version=" + marker} {
		inc := state.Incident{Key: "watch:" + raw, Subject: raw, Severity: state.SeverityCritical, Message: "previous probe detail " + marker, OpenedAt: *now}
		var err error
		inc.ID, err = w.Store.OpenIncident(t.Context(), inc)
		if err != nil {
			t.Fatal(err)
		}
		inc.ResolvedAt, inc.NotifyError = now.Add(time.Minute), "retry fixture"
		if err := w.Store.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Round(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 2 {
		t.Fatal("both stored recovery notices must be delivered")
	}
	for _, notice := range n.sent {
		original := server.URL
		if notice.IncidentID == 2 {
			original += "?version=" + marker
		}
		if pushoverTag(notice) != pushoverTag(Notice{Host: w.Hostname, Key: "watch:" + original}) {
			t.Error("recovery lost the original emergency tag")
		}
		if strings.Contains(notice.Key+notice.Body+notice.Subject+notice.Message, marker) {
			t.Error("recovery replayed private fields from the stored incident")
		}
	}
}

func TestHealthCommandAlertSurfacesExitCodeTimeoutAndBoundedOutput(t *testing.T) {
	fake := dockertest.New(t)
	r := newLoomRig(t)
	r.w.OpenAfter = 1
	r.w.ResolveAfter = 1
	// Quiet container with no container logs in the window, like an idle worker.
	evidenceSources = func(src *incident.Sources) func() {
		src.Journal = nil
		src.Engine = nil
		return func() {}
	}
	const secret = "fixture-imap-password-value"
	if _, err := r.sec.Set("hello", "IMAP_PASSWORD", secret); err != nil {
		t.Fatal(err)
	}
	rev := state.Revision{
		App: "hello", ID: "r1", Status: state.RevisionActive,
		Manifest:   json.RawMessage(`{"app":"hello","workloads":{"idle":{"kind":"worker","image":"x","health":{"command":["/check-idle"]}}}}`),
		Containers: map[string]string{"idle": "bedrock-hello-idle-r1"},
		CreatedAt:  r.now.UTC(),
	}
	if err := r.w.Store.SaveRevision(t.Context(), rev); err != nil {
		t.Fatal(err)
	}
	fake.Add(dockertest.Container{Name: "bedrock-edge", Running: true})
	fake.Add(dockertest.Container{Name: "bedrock-hello-idle-r1", Running: true})

	bin := t.TempDir()
	script := `#!/bin/sh
case "$WATCH_HEALTH_CASE" in
	ok)
		exit 0
		;;
	fail)
		i=1
		while [ "$i" -le 80 ]; do
			printf 'probe trace %03d padding padding padding padding\n' "$i"
			i=$((i + 1))
		done
		printf 'imap check failed auth=%s code=503\n' "$WATCH_HEALTH_SECRET" >&2
		exit 22
		;;
	boundary_single)
		i=1
		while [ "$i" -le 50 ]; do
			printf 'xxxxxxxxxx' >&2
			i=$((i + 1))
		done
		printf '%s\n' "$WATCH_HEALTH_SECRET" >&2
		exit 22
		;;
	boundary_multi)
		printf 'xauth=%s' "$WATCH_HEALTH_SECRET" >&2
		i=1
		while [ "$i" -le 47 ]; do
			printf 'yyyyyyyyyy' >&2
			i=$((i + 1))
		done
		printf 'yyyyyyyyy\n503\n' >&2
		exit 22
		;;
	timeout)
		printf 'waiting for imap greeting\n' >&2
		if [ -n "$WATCH_HEALTH_READY" ]; then
			: > "$WATCH_HEALTH_READY"
		fi
		exec sleep 10
		;;
esac
exit 99
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WATCH_HEALTH_SECRET", secret)

	p := NewProber(r.w.Store)
	p.Root = t.TempDir()
	p.Now = r.w.Now
	p.Disk = func(string) (uint64, uint64, bool) { return 80 << 30, 100 << 30, true }
	p.Memory = func() (uint64, uint64, bool) { return 8 << 30, 16 << 30, true }

	t.Setenv("WATCH_HEALTH_CASE", "fail")
	conds := p.Observe(t.Context())
	if err := r.w.Round(t.Context(), conds); err != nil {
		t.Fatal(err)
	}
	_, failBody := r.loom.last(t)
	var failEv incident.Evidence
	if err := json.Unmarshal(failBody.Evidence, &failEv); err != nil {
		t.Fatal(err)
	}
	for label, msg := range map[string]string{"message": failBody.Message, "evidence": failEv.Incident.Message} {
		for _, want := range []string{"idle:", "exit code 22", "imap check failed", "code=503"} {
			if !strings.Contains(msg, want) {
				t.Errorf("fail %s %q missing %q", label, msg, want)
			}
		}
		if strings.Contains(msg, secret) {
			t.Errorf("fail %s leaked secret: %q", label, msg)
		}
		if len(msg) > 700 {
			t.Errorf("fail %s is not bounded: %d bytes", label, len(msg))
		}
	}

	// Recover and verify sealed secrets straddling the 512-byte boundary never
	// leak partial fragments into Loom evidence or person-facing notices.
	for _, tc := range []struct {
		name     string
		wantText string
	}{
		{name: "boundary_single", wantText: "exit code 22"},
		{name: "boundary_multi", wantText: "503"},
	} {
		*r.now = r.now.Add(time.Minute)
		t.Setenv("WATCH_HEALTH_CASE", "ok")
		if err := r.w.Round(t.Context(), p.Observe(t.Context())); err != nil {
			t.Fatal(err)
		}
		*r.now = r.now.Add(time.Minute)
		t.Setenv("WATCH_HEALTH_CASE", tc.name)
		bConds := p.Observe(t.Context())
		if len(bConds) != 1 {
			t.Fatalf("%s: got %d conditions (%+v), want 1", tc.name, len(bConds), bConds)
		}
		if err := r.w.Round(t.Context(), bConds); err != nil {
			t.Fatal(err)
		}
		_, bBody := r.loom.last(t)
		var bEv incident.Evidence
		if err := json.Unmarshal(bBody.Evidence, &bEv); err != nil {
			t.Fatal(err)
		}
		if bEv.Redaction.Status != incident.RedactionApplied {
			t.Errorf("%s: redaction status %q, want %q", tc.name, bEv.Redaction.Status, incident.RedactionApplied)
		}
		noticeSubj, noticeBody, safe := incident.NoticeText(t.Context(), incident.Sources{Store: r.w.Store, Secrets: r.sec}, bConds[0].Key, bConds[0].Subject, bConds[0].Message)
		if !safe {
			t.Fatalf("%s: NoticeText rejected boundary message %q", tc.name, bConds[0].Message)
		}
		for label, msg := range map[string]string{
			"message":  bBody.Message,
			"evidence": bEv.Incident.Message,
			"notice":   noticeSubj + " " + noticeBody,
		} {
			for _, want := range []string{"idle:", "exit code 22", tc.wantText} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s %s %q missing %q", tc.name, label, msg, want)
				}
			}
			for _, leak := range []string{secret, "fixture-imap", "password-value"} {
				if strings.Contains(msg, leak) {
					t.Errorf("%s %s leaked secret fragment %q: %q", tc.name, label, leak, msg)
				}
			}
		}
	}

	// Recover so another incident opens for the timeout case.
	*r.now = r.now.Add(time.Minute)
	t.Setenv("WATCH_HEALTH_CASE", "ok")
	if err := r.w.Round(t.Context(), p.Observe(t.Context())); err != nil {
		t.Fatal(err)
	}

	*r.now = r.now.Add(time.Minute)
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("WATCH_HEALTH_CASE", "timeout")
	t.Setenv("WATCH_HEALTH_READY", ready)
	probeCtx := newWatchManualDeadlineContext(t.Context())
	defer probeCtx.expire()
	observed := make(chan []Condition, 1)
	go func() {
		observed <- p.Observe(probeCtx)
	}()
	waitForWatchReadyFile(t, ready, 5*time.Second)
	probeCtx.expire()
	timeoutConds := <-observed
	if err := r.w.Round(t.Context(), timeoutConds); err != nil {
		t.Fatal(err)
	}
	_, timeoutBody := r.loom.last(t)
	var timeoutEv incident.Evidence
	if err := json.Unmarshal(timeoutBody.Evidence, &timeoutEv); err != nil {
		t.Fatal(err)
	}
	for label, msg := range map[string]string{"message": timeoutBody.Message, "evidence": timeoutEv.Incident.Message} {
		for _, want := range []string{"idle:", "timed out", "waiting for imap greeting"} {
			if !strings.Contains(msg, want) {
				t.Errorf("timeout %s %q missing %q", label, msg, want)
			}
		}
	}
}

type watchManualDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newWatchManualDeadlineContext(parent context.Context) *watchManualDeadlineContext {
	return &watchManualDeadlineContext{Context: parent, done: make(chan struct{})}
}

func (c *watchManualDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *watchManualDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *watchManualDeadlineContext) expire() {
	c.once.Do(func() { close(c.done) })
}

func waitForWatchReadyFile(t *testing.T, path string, timeout time.Duration) {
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
