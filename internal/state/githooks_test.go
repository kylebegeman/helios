package state

import (
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"
)

func TestWebhookClaimHasOneWinnerAndExpiresOnlyWithEnrollment(t *testing.T) {
	ctx := t.Context()
	s := open(t)
	h := GitHook{App: "site", Repo: "file:///fixture", Branch: "main", CreatedAt: time.Now(), Registration: "first"}
	if err := s.SaveGitHook(ctx, h); err != nil {
		t.Fatal(err)
	}
	second, err := Open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	type result struct {
		claimed bool
		err     error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	digest := sha256.Sum256([]byte("fixture push"))
	for _, store := range []*Store{s, second} {
		go func() {
			<-start
			claimed, err := store.ClaimGitHookDelivery(ctx, h.Registration, digest)
			results <- result{claimed, err}
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.claimed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("%d claims for one signed body", winners)
	}
	// Repeating the store write with the same key must never erase claims.
	_ = s.SaveGitHook(ctx, h)
	if claimed, err := second.ClaimGitHookDelivery(ctx, h.Registration, digest); err != nil || claimed {
		t.Fatalf("reused signing key reset its claim: %v, %v", claimed, err)
	}
	old := h
	h.Registration = "replacement"
	if err := s.SaveGitHook(ctx, h); err != nil {
		t.Fatal(err)
	}
	if claimed, err := second.ClaimGitHookDelivery(ctx, old.Registration, digest); err == nil || claimed {
		t.Fatal("stale registration could consume a delivery")
	}
	if err := second.RecordGitHook(ctx, old, "old tip", "deployed", time.Now()); err != nil {
		t.Fatal(err)
	}
	current, err := s.GitHookFor(ctx, h.App)
	if err != nil || current == nil || current.LastResult != "" {
		t.Fatalf("stale result on replacement: %+v, %v", current, err)
	}
	if ok, err := s.ClaimGitHookDelivery(ctx, h.Registration, digest); err != nil || !ok {
		t.Fatalf("new enrollment claim: %v, %v", ok, err)
	}

	// A schema-v1 writer re-enrolls through the original git_hooks columns.
	if _, err := s.db.ExecContext(ctx, "UPDATE git_hooks SET repo=repo WHERE app=?", h.App); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimGitHookDelivery(ctx, h.Registration, digest); err == nil || claimed {
		t.Fatal("legacy writer retained the old enrollment")
	}
	if exists, err := s.GitHookDeliveryClaimed(ctx, h.Registration, digest); err != nil || exists {
		t.Fatalf("claim survived re-enrollment: %v, %v", exists, err)
	}
}

func TestOpeningLegacyWebhookHistoryRequiresFreshEnrollment(t *testing.T) {
	ctx := t.Context()
	s := open(t)
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER git_hook_replaced;
		DROP TABLE git_hook_deliveries; DROP TABLE git_hook_registrations;
		INSERT INTO git_hooks(app,repo,branch,created_at,last_result) VALUES('site','file:///fixture','main',100,'deployed')`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "old.db")
	if err := s.BackupTo(ctx, path); err != nil {
		t.Fatal(err)
	}
	for _, opener := range []func(string) (*Store, error){OpenReadOnly, Open} {
		db, err := opener(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := db.GitHookFor(ctx, "site")
		if err != nil || h == nil || h.LastResult != "deployed" || h.Registration != "" {
			t.Fatalf("legacy webhook: %+v, %v", h, err)
		}
		if ok, err := db.ClaimGitHookDelivery(ctx, h.Registration, sha256.Sum256(nil)); err == nil || ok {
			t.Fatal("untracked webhook accepted a claim")
		}
		v, err := db.Version(ctx)
		if err != nil || v != 1 {
			t.Fatalf("schema-v1 journal changed version: %d, %v", v, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMissingWebhookClaimsPauseTheEnrollmentOnReopen(t *testing.T) {
	ctx := t.Context()
	s := open(t)
	h := GitHook{App: "site", Repo: "file:///fixture", Branch: "main", CreatedAt: time.Now(), Registration: "enrolled"}
	if err := s.SaveGitHook(ctx, h); err != nil {
		t.Fatal(err)
	}
	body := sha256.Sum256([]byte("fixture push"))
	if ok, err := s.ClaimGitHookDelivery(ctx, h.Registration, body); err != nil || !ok {
		t.Fatalf("before restart: %v, %v", ok, err)
	}
	if _, err := s.db.ExecContext(ctx, `DROP TABLE git_hook_deliveries`); err != nil {
		t.Fatal(err)
	}
	path := s.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	current, err := reopened.GitHookFor(ctx, h.App)
	if err != nil || current == nil || current.Registration != "" {
		t.Fatalf("registration with missing claims: %+v, %v", current, err)
	}
	if ok, err := reopened.ClaimGitHookDelivery(ctx, h.Registration, body); err == nil || ok {
		t.Fatal("lost claims allowed replay")
	}
}
