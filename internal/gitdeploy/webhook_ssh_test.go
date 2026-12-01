package gitdeploy

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/state"
)

func TestWebhookUsesOneKnownHostsPathForGitSSH(t *testing.T) {
	r, _ := webhookSafetyFixture(t)
	repo := state.GitHook{App: "hello", Repo: "git@example.invalid:team/hello.git", Branch: "main"}
	key := "fixture key"
	if _, err := r.Secrets.SetAll(integration.App, map[string]*string{integration.DeployKeyName(repo.App): &key}); err != nil {
		t.Fatal(err)
	}

	// Git parses GIT_SSH_COMMAND with a shell. Both executables on this PATH
	// are local recorders; the fake ssh writes its argv and exits.
	bin := t.TempDir()
	record := filepath.Join(bin, "argv")
	for name, script := range map[string]string{
		"git": "#!/bin/sh\ncase \"$1\" in init) exit 0;; esac\nexec /bin/sh -c \"$GIT_SSH_COMMAND\"\n",
		"ssh": "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$ARGV_RECORD\"\nexit 23\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("ARGV_RECORD", record)
	root := r.SourcesDir
	r.SourcesDir = filepath.Join(root, `team's "source"\files`)
	if _, _, _, err := r.fetch(t.Context(), repo, nil); err == nil {
		t.Fatal("fixture fetch should stop after recording argv")
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(bytes.TrimSuffix(data, []byte{0})), "\x00")
	want := []string{"-i", filepath.Join(r.SourcesDir, ".hello.key"), "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", `UserKnownHostsFile="` + root + `/team's \"source\"\\files/known_hosts"`}
	if !slices.Equal(args, want) {
		t.Errorf("SSH options: got %q, want %q", args, want)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"\n", "\r", "\x00"} {
		r.SourcesDir = filepath.Join(root, "invalid"+control+"path")
		if _, _, _, err := r.fetch(t.Context(), repo, nil); err == nil || !strings.Contains(err.Error(), "control character") {
			t.Errorf("expected a path validation error for %q, got %v", control, err)
		}
		if _, err := os.Stat(record); !os.IsNotExist(err) {
			t.Fatalf("transport received an invalid control character in its path: %v", err)
		}
	}
}
