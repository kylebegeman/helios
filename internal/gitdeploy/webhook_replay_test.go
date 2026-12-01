package gitdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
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
