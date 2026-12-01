package gitdeploy

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

func TestWebhookWorkersStopAndDiscardPendingOnDaemonCancellation(t *testing.T) {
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
	bare, commit := repoWith(t, map[string]string{"helios.yaml": helloYAML})
	if _, err := Configure(context.Background(), store, sec, "hello", "file://"+bare, "main", "hello.example.com"); err != nil {
		t.Fatal(err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan context.Context, 1)
	var deployments atomic.Int32
	receiver := &Receiver{Context: lifetime, Store: store, Secrets: sec, SigningDir: filepath.Join(dir, "git"), SourcesDir: filepath.Join(dir, "sources"), BuildsDir: filepath.Join(dir, "builds"), Deploy: func(ctx context.Context, _ app.DeployInput, _ func(kernel.Event)) (*kernel.Receipt, error) {
		deployments.Add(1)
		entered <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	hook, err := store.GitHookFor(lifetime, "hello")
	if err != nil || hook == nil {
		t.Fatal("missing hook")
	}
	if queued, err := receiver.enqueue(*hook, commit, [32]byte{1}); err != nil || !queued {
		t.Fatal("active worker refused")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook did not reach deploy")
	}
	// Each accepted body remains claimed even when the bounded pending batch
	// is discarded on shutdown. An overflow delivery stays eligible for retry.
	for i := range maxPendingDeliveries {
		if queued, err := receiver.enqueue(*hook, commit, [32]byte{2, byte(i)}); err != nil || !queued {
			t.Fatalf("pending delivery %d: %v, %v", i, queued, err)
		}
	}
	if queued, err := receiver.enqueue(*hook, commit, [32]byte{1}); err != nil || queued {
		t.Fatalf("duplicate at capacity: %v, %v", queued, err)
	}
	overflow := [32]byte{3}
	if queued, err := receiver.enqueue(*hook, commit, overflow); err == nil || queued {
		t.Fatal("full pending batch admitted more work")
	}
	if claimed, err := store.GitHookDeliveryClaimed(lifetime, hook.Registration, overflow); err != nil || claimed {
		t.Fatalf("overflow consumed a claim: %v, %v", claimed, err)
	}
	cancel()
	wait, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	receiver.Wait(wait)
	if wait.Err() != nil {
		t.Fatal("webhook workers outlived daemon cancellation")
	}
	if _, err := receiver.enqueue(*hook, commit, [32]byte{2}); err == nil {
		t.Fatal("shutdown receiver accepted more work")
	}
	if deployments.Load() != 1 {
		t.Fatalf("pending deployment ran during shutdown: %d", deployments.Load())
	}
	var seen []app.DeployInput
	fresh := &Receiver{Context: wait, Store: store, Secrets: sec, Deploy: fakeDeployer(state.Succeeded, &seen),
		SourcesDir: receiver.SourcesDir, BuildsDir: receiver.BuildsDir, SigningDir: receiver.SigningDir}
	defer fresh.Wait(wait)
	for _, digest := range [][32]byte{{1}, {2, 0}, {2, maxPendingDeliveries - 1}} {
		if queued, err := fresh.enqueue(*hook, commit, digest); err != nil || queued {
			t.Fatalf("restart admitted an interrupted delivery: %v, %v", queued, err)
		}
	}

}
