package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/artifactgc"
	"github.com/kylebegeman/helios/internal/host"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

// Files live in A. The selected Unix socket belongs to B, whose daemon
// stopped after claiming its upgrade. Both preview and apply must inspect B.
func TestArtifactCleanupKeepsInterruptedUpgradeInSecondJournal(t *testing.T) {
	cacheDir, daemonDir, checkpoints := t.TempDir(), t.TempDir(), t.TempDir()
	openStore := func(dir string) *state.Store {
		t.Helper()
		s, err := state.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	local := openStore(cacheDir)
	defer local.Close()
	other := openStore(daemonDir)
	defer other.Close()
	sockDir, err := os.MkdirTemp("", "gc-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &api.Server{Store: other, Engine: kernel.New(other, kernel.Registry{}, "fixture"), Authorize: func(*http.Request, *api.RunRequest) bool { return true }}
	server := &http.Server{Handler: endpoint.Handler()}
	go server.Serve(l)
	t.Cleanup(func() { server.Close() })
	upload := func(socket, body string) string {
		t.Helper()
		a := &app{stateDir: cacheDir, socket: socket}
		path, err := a.receiveArtifact(t.Context(), strings.NewReader(body), fmt.Sprintf("%x", sha256.Sum256([]byte(body))), "binary")
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A cache hit registers B without forgetting A.
	path := upload("", "candidate")
	if p := upload(socket, "candidate"); p != path {
		t.Fatalf("cache hit returned %s, wanted %s", p, path)
	}
	orphan := upload("", "unused")
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	raw, _ := json.Marshal(host.UpgradeInput{Path: path})
	if err := other.CreateOperation(t.Context(), state.NewOperation{ID: "interrupted", Kind: host.UpgradeKind, Input: raw, Plan: json.RawMessage("{}"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	// A recent completed deploy may already have pruned its local Git
	// checkout. That ordinary history must not hold the unused upload.
	if err := local.CreateOperation(t.Context(), state.NewOperation{ID: "pruned-source", Kind: "app.deploy", Input: json.RawMessage(`{"source":"/already-pruned"}`), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := local.Finish(t.Context(), "pruned-source", state.Succeeded, "", nil, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Claim(t.Context(), "interrupted", "daemon", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(cacheDir, artifactcache.LegacyDirectory, filepath.Base(filepath.Dir(path)))
	if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("old bytes"), 0600); err != nil {
		t.Fatal(err)
	}

	afterGrace := now.Add(artifactgc.Grace + time.Hour)
	for _, apply := range []bool{false, true} {
		r, err := artifactgc.Inspect(t.Context(), cacheDir, checkpoints, afterGrace, apply)
		if err != nil {
			t.Fatal(err)
		}
		why := ""
		for _, o := range r.Objects {
			if o.Name == filepath.Base(filepath.Dir(path)) {
				why = strings.Join(o.Reasons, " ")
			}
		}
		if !strings.Contains(why, "interrupted") {
			t.Fatalf("missing journal reference (%s)", why)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("lost interrupted upgrade: %v", err)
		}
		if _, err := os.Stat(legacy); err != nil {
			t.Fatalf("lost legacy object: %v", err)
		}
		if _, err := os.Stat(orphan); os.IsNotExist(err) != apply {
			t.Fatalf("apply=%v orphan stat: %v", apply, err)
		}
	}
	if err := other.Finish(t.Context(), "interrupted", state.Succeeded, "", nil, afterGrace); err != nil {
		t.Fatal(err)
	}
	if _, err := artifactgc.Inspect(t.Context(), cacheDir, checkpoints, afterGrace.Add(time.Hour), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("recently finished use lost its grace period")
	}
	// A checkpoint may preserve the original name on a mountpoint which
	// has since moved. Its content name still identifies the binary.
	alias := filepath.Join(t.TempDir(), "old-mount", artifactcache.Directory, filepath.Base(filepath.Dir(path)), "payload")
	savedInput, _ := json.Marshal(host.UpgradeInput{Path: alias})
	checkpoint := filepath.Join(checkpoints, "state-upgrade.db")
	saved, err := state.Open(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.CreateOperation(t.Context(), state.NewOperation{ID: "before-switch", Kind: host.UpgradeKind, Input: savedInput, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := saved.Close(); err != nil {
		t.Fatal(err)
	}
	expired := afterGrace.Add(artifactgc.Grace + time.Hour)
	r, err := artifactgc.Inspect(t.Context(), cacheDir, checkpoints, expired, true)
	if err != nil || len(r.Objects) != 1 || !strings.Contains(strings.Join(r.Objects[0].Reasons, " "), "state-upgrade.db") {
		t.Fatalf("checkpoint on previous mountpoint lost its hold: %+v, %v", r, err)
	}
	if err := os.Remove(checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := artifactgc.Inspect(t.Context(), cacheDir, checkpoints, expired, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("finished and expired object: %v", err)
	}
}

func TestArtifactCleanupHoldsUnavailableOrBusyOwner(t *testing.T) {
	dir := t.TempDir()
	body := []byte("data")
	a := &app{stateDir: dir}
	path, err := a.receiveArtifact(t.Context(), bytes.NewReader(body), fmt.Sprintf("%x", sha256.Sum256(body)), "data")
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, "state.db")
	run := func() {
		t.Helper()
		r, err := artifactgc.Inspect(t.Context(), dir, filepath.Join(dir, "checkpoints"), time.Now().Add(2*artifactgc.Grace), true)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Objects) != 1 || r.Objects[0].Action != "keep" || r.EligibleBytes != 0 {
			t.Fatalf("unavailable owner allowed removal: %+v", r)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	unlock, err := api.LockOperations(t.Context(), journal)
	if err != nil {
		t.Fatal(err)
	}
	run()
	unlock()
	if err := os.Rename(journal, journal+".saved"); err != nil {
		t.Fatal(err)
	}
	run()
	replacement, err := state.Open(journal)
	if err != nil {
		t.Fatal(err)
	}
	replacement.Close()
	run()
}

func TestArtifactCleanupLegacyOnlyDryRun(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, artifactcache.LegacyDirectory)
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "old"), []byte("1234"), 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code := run(t, dir, "artifacts", "cleanup")
	if code != 0 || !strings.Contains(out, artifactgc.LegacyPolicy+" (4 bytes)") {
		t.Fatalf("%d: %s %s", code, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, artifactcache.Directory)); !os.IsNotExist(err) {
		t.Fatalf("preview created cache: %v", err)
	}
	if _, err := os.Stat(filepath.Join(legacy, "old")); err != nil {
		t.Fatal(err)
	}
}
