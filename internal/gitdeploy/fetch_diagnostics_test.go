package gitdeploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebhookFetchReportsOnlyLocalDiagnostics(t *testing.T) {
	r, _ := webhookSafetyFixture(t)
	ctx := t.Context()
	if _, err := Configure(ctx, r.Store, r.Secrets, "hello", "file://"+t.TempDir(), "main", "hello.example.com"); err != nil {
		t.Fatal(err)
	}
	hook, err := r.Store.GitHookFor(ctx, "hello")
	if err != nil || hook == nil {
		t.Fatal("missing fixture registration")
	}

	// The stand-in for Git emits the same diagnostic a transport might forward.
	bin := t.TempDir()
	const marker = "fixture-provider-detail"
	stub := "#!/bin/sh\ncase \" $* \" in *' fetch '*) echo " + marker + " >&2; exit 23;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var logged, notice string
	r.Log = func(format string, args ...any) { logged = fmt.Sprintf(format, args...) }
	r.Notify = func(_ context.Context, app, subject, body string) {
		if app != hook.App {
			t.Error("notification lost its app credential scope")
		}
		notice = subject + "\n" + body
	}
	r.deployOnce(ctx, &pushBatch{hook: *hook, tips: map[string]bool{strings.Repeat("0", 40): true}})
	updated, err := r.Store.GitHookFor(ctx, hook.App)
	if err != nil {
		t.Fatal(err)
	}
	for channel, s := range map[string]string{"record": updated.LastResult, "log": logged, "notification": notice} {
		if !strings.Contains(s, "fetch failed") || strings.Contains(s, marker) {
			t.Errorf("%s must identify the failed fetch without quoting the transport", channel)
		}
	}
}
