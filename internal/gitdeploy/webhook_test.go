package gitdeploy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestAWebhookFetchesTheBranchAndDeploysIt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sec := &secrets.Store{Dir: filepath.Join(dir, "secrets"), KeyPath: filepath.Join(dir, "key")}
	if _, _, _, err := sec.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	manifestJSON := json.RawMessage(`{"app":"hello","workloads":{"web":{"kind":"web","image":"x","port":8000,"routes":[{"host":"hello.example.com"}]}}}`)
	if err := store.SaveRevision(ctx, state.Revision{App: "hello", ID: "r1", Status: state.RevisionFailed, Manifest: manifestJSON, Images: map[string]string{}, Containers: map[string]string{}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Activate(ctx, "hello", "r1", time.Now()); err != nil {
		t.Fatal(err)
	}
	bare, commit := repoWith(t, map[string]string{"helios.yaml": helloYAML, "main.go": "package main"})
	hook, err := Configure(ctx, store, sec, "hello", "file://"+bare, "main", "hello.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if hook.URL != "https://hello.example.com/_bedrock/hook" || len(hook.Secret) != 64 || hook.DeployKey != "" {
		t.Fatalf("%+v", hook)
	}
	var mu sync.Mutex
	var seen []app.DeployInput
	r := &Receiver{
		Store: store, Secrets: sec, Log: t.Logf, SigningDir: filepath.Join(dir, "git"),
		SourcesDir: filepath.Join(dir, "sources"), BuildsDir: filepath.Join(dir, "builds"),
		Deploy: func(_ context.Context, in app.DeployInput, emit func(kernel.Event)) (*kernel.Receipt, error) {
			mu.Lock()
			seen = append(seen, in)
			mu.Unlock()
			return &kernel.Receipt{Status: state.Succeeded}, nil
		},
	}
	post := func(event string, body []byte, signature string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://hello.example.com/_bedrock/hook", strings.NewReader(string(body)))
		req.Host = "hello.example.com"
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-Hub-Signature-256", signature)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	ping := []byte(`{"zen":"hi"}`)
	if w := post("ping", ping, sign(hook.Secret, ping)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hears hello's pushes to main") {
		t.Fatalf("ping: %d %s", w.Code, w.Body)
	}
	pushBody := func(repo, after string) []byte {
		b, err := json.Marshal(map[string]any{"repository": map[string]string{"clone_url": repo}, "ref": "refs/heads/main", "after": after})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	push := pushBody("file://"+bare, commit)
	if w := post("push", push, sign("wrong", push)); w.Code != http.StatusUnauthorized {
		t.Fatalf("a bad signature must be refused: %d", w.Code)
	}
	other := []byte(`{"ref":"refs/heads/feature","after":"` + commit + `"}`)
	if w := post("push", other, sign(hook.Secret, other)); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "ignored") {
		t.Fatalf("another branch: %d %s", w.Code, w.Body)
	}
	for _, body := range [][]byte{pushBody("file://"+bare, strings.Repeat("1", 40)), pushBody("https://other.example.invalid/repo.git", commit)} {
		post("push", body, sign(hook.Secret, body))
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r.Wait(ctx)
		cancel()
		mu.Lock()
		hits := len(seen)
		mu.Unlock()
		if hits != 0 {
			t.Fatal("unbound delivery reached deploy")
		}
	}
	if w := post("push", push, sign(hook.Secret, push)); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "deploying "+commit[:12]) {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r.Wait(wait)
	for _, delivery := range [][]byte{push, pushBody("file://"+bare, strings.Repeat("1", 40)), pushBody("https://other.example.invalid/repo.git", commit)} {
		post("push", delivery, sign(hook.Secret, delivery))
		r.Wait(wait)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].Commit != commit {
		t.Fatalf("deploys: %+v", seen)
	}
	if b, err := os.ReadFile(filepath.Join(seen[0].Source, "main.go")); err != nil || string(b) != "package main" {
		t.Fatalf("fetched tree: %v %q", err, b)
	}
	hooks, _ := store.GitHooks(ctx)
	if len(hooks) != 1 || hooks[0].LastResult != "deployed" || hooks[0].LastCommit != commit {
		t.Fatalf("%+v", hooks)
	}
	// Another app's host, or no webhook at all, is not found.
	req := httptest.NewRequest(http.MethodPost, "https://other.example.com/_bedrock/hook", strings.NewReader("{}"))
	req.Host = "other.example.com"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown host: %d", w.Code)
	}
	if err := Disable(ctx, store, sec, "hello"); err != nil {
		t.Fatal(err)
	}
	if w := post("push", push, sign(hook.Secret, push)); w.Code != http.StatusNotFound {
		t.Fatalf("after disable: %d", w.Code)
	}
}

// Apps can serve one host at different paths, and GitHub sends every delivery
// for them to one address. The signature says whose it is. Which app comes
// first on the host says nothing, and changes as other apps come and go.
func TestADeliveryReachesTheAppWhoseSecretSignedIt(t *testing.T) {
	ctx := t.Context()
	r, hello := webhookSafetyFixture(t)
	var logged []string
	r.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	for app, host := range map[string]string{"api": "hello.example.com", "shop": "hello.example.com", "docs": "docs.example.com"} {
		m := json.RawMessage(`{"app":"` + app + `","workloads":{"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"` + host + `","path":"/` + app + `"}]}}}`)
		if err := r.Store.SaveRevision(ctx, state.Revision{App: app, ID: "r1", Status: state.RevisionActive, Manifest: m, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	shop, err := Configure(ctx, r.Store, r.Secrets, "shop", "https://example.com/shop.git", "release", "hello.example.com")
	if err != nil {
		t.Fatal(err)
	}
	ping := func(host, secret string) (int, string) {
		body := []byte(`{"zen":"hi"}`)
		req := httptest.NewRequest(http.MethodPost, "https://"+host+"/_bedrock/hook", strings.NewReader(string(body)))
		req.Header.Set("X-GitHub-Event", "ping")
		req.Header.Set("X-Hub-Signature-256", sign(secret, body))
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	// api is the first app on the host and has no webhook at all.
	for secret, want := range map[string]string{hello: "helios hears hello's pushes to main", shop.Secret: "helios hears shop's pushes to release"} {
		if code, body := ping("hello.example.com", secret); code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("want %q, got %d %s", want, code, body)
		}
	}
	if len(logged) != 0 {
		t.Errorf("a delivery that verified was logged: %q", logged)
	}
	if code, _ := ping("hello.example.com", "neither's"); code != http.StatusUnauthorized {
		t.Errorf("a signature of neither: %d", code)
	}
	if want := "webhook for hello, shop: bad signature from 203.0.113.9"; len(logged) != 1 || logged[0] != want {
		t.Errorf("logged %q, want %q", logged, want)
	}
	// docs routes its host and has no webhook, and a secret is good only for
	// the hosts of its own app.
	if code, _ := ping("docs.example.com", hello); code != http.StatusNotFound {
		t.Errorf("a host without a webhook: %d", code)
	}
	for _, app := range []string{"hello", "shop"} {
		if err := Disable(ctx, r.Store, r.Secrets, app); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := ping("hello.example.com", hello); code != http.StatusNotFound {
		t.Errorf("after both webhooks were turned off: %d", code)
	}
}

func TestValuesFromRequestsAreBoundedBeforeTheyAreLogged(t *testing.T) {
	if got := logSafe("203.0.113.9\nfake: line"); got != "203.0.113.9 fake: line" {
		t.Fatalf("got %q", got)
	}
	if got := logSafe(strings.Repeat("x", 100)); len(got) != 83 || !strings.HasSuffix(got, "...") {
		t.Fatalf("got %q", got)
	}
}
