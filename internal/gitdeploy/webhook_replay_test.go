package gitdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

// Hold one real local fetch at the fake deployer, so a second HTTP delivery
// arrives before the first result is known.
func TestWebhookCoalescesActiveDeliveriesAndKeepsNewPushes(t *testing.T) {
	for _, scenario := range []string{"duplicate during failure", "new push back to previous commit"} {
		t.Run(scenario, func(t *testing.T) {
			r, _ := webhookSafetyFixture(t)
			repo, original := repoWith(t, map[string]string{"helios.yaml": helloYAML})
			git := func(args ...string) string {
				t.Helper()
				args = append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.test"}, args...)
				b, err := exec.Command("git", args...).CombinedOutput()
				if err != nil {
					t.Fatalf("local git fixture: %s", b)
				}
				return strings.TrimSpace(string(b))
			}
			current := git("commit-tree", original+"^{tree}", "-p", original, "-m", "second")
			git("update-ref", "refs/heads/main", current)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r.Context = ctx
			hook, err := Configure(ctx, r.Store, r.Secrets, "hello", "file://"+repo, "main", "hello.example.com")
			if err != nil {
				t.Fatal(err)
			}
			record, err := r.Store.GitHookFor(ctx, "hello")
			if err != nil || record == nil {
				t.Fatal("missing configured webhook")
			}
			if err := r.Store.RecordGitHook(ctx, *record, original, "deployed", time.Now()); err != nil {
				t.Fatal(err)
			}
			post := func(before, after, delivery string) {
				t.Helper()
				body, err := json.Marshal(map[string]any{"ref": "refs/heads/main", "before": before, "after": after, "repository": map[string]string{"clone_url": record.Repo}})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, hook.URL, bytes.NewReader(body))
				req.Header.Set("X-GitHub-Event", "push")
				req.Header.Set("X-GitHub-Delivery", delivery)
				req.Header.Set("X-Hub-Signature-256", sign(hook.Secret, body))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusAccepted {
					t.Fatalf("webhook responded %d", w.Code)
				}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			allowFinish := sync.OnceFunc(func() { close(release) })
			defer func() {
				allowFinish()
				r.Wait(ctx)
			}()
			var count atomic.Int32
			r.Deploy = func(ctx context.Context, _ app.DeployInput, _ func(kernel.Event)) (*kernel.Receipt, error) {
				if count.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				status := state.Succeeded
				if scenario == "duplicate during failure" {
					status = state.Failed
				}
				return &kernel.Receipt{Status: status}, nil
			}
			post(original, current, "first")
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("local deployment did not start")
			}
			want := int32(1)
			if scenario == "duplicate during failure" {
				post(original, current, "second")
			} else {
				git("update-ref", "refs/heads/main", original)
				post(current, original, "second")
				want = 2
			}
			allowFinish()
			r.Wait(ctx)
			if ctx.Err() != nil || count.Load() != want {
				t.Fatalf("got %d deployments, want %d (%v)", count.Load(), want, ctx.Err())
			}
			if scenario == "new push back to previous commit" {
				result, err := r.Store.GitHookFor(ctx, "hello")
				if err != nil || result == nil || result.LastCommit != original || result.LastResult != "deployed" {
					t.Fatalf("return to earlier commit was not recorded: %+v, %v", result, err)
				}
				// A fresh receiver retains the successful result through SQLite.
				r = &Receiver{Context: ctx, Store: r.Store, Secrets: r.Secrets, Deploy: r.Deploy,
					SourcesDir: r.SourcesDir, BuildsDir: r.BuildsDir, SigningDir: r.SigningDir}
				post(current, original, "redelivered")
				r.Wait(ctx)
				if count.Load() != want || ctx.Err() != nil {
					t.Fatalf("repeated successful deployment after restart: %d, %v", count.Load(), ctx.Err())
				}
			}
		})
	}
}

func TestWebhookRetainsDeliveryAfterFailureOrInterruption(t *testing.T) {
	for _, outcome := range []string{"failed", "interrupted before result"} {
		t.Run(outcome, func(t *testing.T) {
			r, _ := webhookSafetyFixture(t)
			bare, tip := repoWith(t, map[string]string{"helios.yaml": helloYAML})
			repo := "file://" + bare
			hook, err := Configure(t.Context(), r.Store, r.Secrets, "hello", repo, "main", "hello.example.com")
			if err != nil {
				t.Fatal(err)
			}
			run, stop := context.WithCancel(t.Context())
			defer stop()
			r.Context = run
			var calls atomic.Int32
			r.Deploy = func(context.Context, app.DeployInput, func(kernel.Event)) (*kernel.Receipt, error) {
				if calls.Add(1) == 1 && outcome == "interrupted before result" {
					stop()
					return nil, errors.New("fixture interrupted")
				}
				return &kernel.Receipt{Status: state.Failed}, nil
			}
			post := func(before, key, delivery string, wantStatus int) string {
				t.Helper()
				body, err := json.Marshal(map[string]any{"ref": "refs/heads/main", "before": before, "after": tip, "repository": map[string]string{"clone_url": repo}})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, hook.URL, bytes.NewReader(body))
				req.Header.Set("X-GitHub-Event", "push")
				req.Header.Set("X-GitHub-Delivery", delivery)
				req.Header.Set("X-Hub-Signature-256", sign(key, body))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != wantStatus {
					t.Fatalf("got %d %s, want %d", w.Code, w.Body, wantStatus)
				}
				wait, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				r.Wait(wait)
				if wait.Err() != nil {
					t.Fatal(wait.Err())
				}
				return w.Body.String()
			}
			before := strings.Repeat("1", 40)
			post(before, hook.Secret, "original", http.StatusAccepted)
			if calls.Load() != 1 {
				t.Fatal("initial deployment did not run")
			}
			if outcome == "failed" {
				post(before, hook.Secret, "retry", http.StatusAccepted)
				if calls.Load() != 1 {
					t.Errorf("retry after failure ran %d deployments", calls.Load())
				}
			}
			path := r.Store.Path()
			if err := r.Store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := state.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			r = &Receiver{Store: store, Secrets: r.Secrets, Deploy: r.Deploy, SourcesDir: r.SourcesDir, BuildsDir: r.BuildsDir, SigningDir: r.SigningDir}
			message := post(before, hook.Secret, "after-restart", http.StatusAccepted)
			if calls.Load() != 1 {
				t.Fatalf("redelivery after restart ran %d deployments", calls.Load())
			}
			if !strings.Contains(message, "already accepted") || !strings.Contains(message, "helios history") {
				t.Errorf("missing duplicate and recovery guidance: %s", message)
			}
			post(strings.Repeat("2", 40), hook.Secret, "original", http.StatusAccepted)
			if calls.Load() != 2 {
				t.Fatal("a distinct signed push was lost")
			}
			replacement, err := Configure(t.Context(), store, r.Secrets, "hello", repo, "main", "hello.example.com")
			if err != nil {
				t.Fatal(err)
			}
			post(before, hook.Secret, "old registration", http.StatusUnauthorized)
			post(before, replacement.Secret, "fresh registration", http.StatusAccepted)
			if calls.Load() != 3 {
				t.Fatal("fresh registration did not accept its own delivery")
			}
		})
	}
}

func TestLegacyWebhookRequiresFreshEnrollmentAndKey(t *testing.T) {
	r, _ := webhookSafetyFixture(t)
	ctx := t.Context()
	const repo = "https://example.com/hello.git"
	legacy := "fixture-legacy-secret"
	if _, err := r.Secrets.SetAll(integration.App, map[string]*string{
		integration.LegacyWebhookSecretName("hello"): &legacy,
		integration.WebhookSecretName("hello"):       nil,
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Store.SaveGitHook(ctx, state.GitHook{App: "hello", Repo: repo, Branch: "main", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"zen":"fixture ping"}`)
	ping := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://hello.example.com/_bedrock/hook", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "ping")
		req.Header.Set("X-Hub-Signature-256", sign(key, body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := ping(legacy); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "re-enroll") {
		t.Fatalf("legacy ping: %d %s", w.Code, w.Body)
	}
	hook, err := Configure(ctx, r.Store, r.Secrets, "hello", repo, "main", "hello.example.com")
	if err != nil {
		t.Fatal(err)
	}
	values, _, err := r.Secrets.LoadCurrent(integration.App)
	if err != nil {
		t.Fatal(err)
	}
	// This is the exact key slot a pre-claim receiver uses on rollback.
	if values["WEBHOOK_SECRET_HELLO"] != "" {
		t.Fatal("legacy receiver still has a signing key")
	}
	if w := ping(legacy); w.Code != http.StatusUnauthorized {
		t.Fatalf("re-enrollment accepted the old key: %d", w.Code)
	}
	if w := ping(hook.Secret); w.Code != http.StatusOK {
		t.Fatalf("fresh registration refused: %d %s", w.Code, w.Body)
	}

	// A stopped or competing registration can leave the sealed bundle ahead
	// of the SQLite record. A valid signature under that key is insufficient.
	other := "fixture-replacement-secret"
	if _, err := r.Secrets.SetAll(integration.App, map[string]*string{integration.WebhookSecretName("hello"): &other}); err != nil {
		t.Fatal(err)
	}
	if w := ping(other); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("mismatched registration: %d", w.Code)
	}
}
