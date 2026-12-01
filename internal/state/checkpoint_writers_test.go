package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestConcurrentCheckpointKeepsTheFirstCompleteSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waiting := open(t)
	writer, err := Open(waiting.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	const kept = "https://before.example.com"
	if err := writer.AddWatch(ctx, kept, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Keep a live SQLite write open on the first store's only connection.
	// Its checkpoint queues behind the write. The second store can publish
	// a checkpoint of the committed rows while both are still outstanding.
	tx, err := waiting.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO watches (url, added_at) VALUES (?, ?)", "https://pending.example.com", unix(time.Now())); err != nil {
		t.Fatal(err)
	}
	before := waiting.db.Stats().WaitCount
	dest := filepath.Join(t.TempDir(), "before.db")
	var checkpointErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		checkpointErr = waiting.Checkpoint(ctx, dest)
	}()
	defer func() {
		cancel()
		<-done
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for waiting.db.Stats().WaitCount == before {
		select {
		case <-ctx.Done():
			t.Fatal("checkpoint did not reach the occupied connection")
		case <-done:
			t.Fatalf("checkpoint finished while its connection was occupied: %v", checkpointErr)
		case <-tick.C:
		}
	}
	if err := writer.Checkpoint(ctx, dest); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if checkpointErr != nil {
		t.Fatal(checkpointErr)
	}
	saved, err := OpenReadOnly(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	rows, err := saved.Watches(ctx)
	if err != nil || len(rows) != 1 || rows[0].URL != kept {
		t.Fatalf("a later writer replaced the already complete checkpoint: %v, %v", rows, err)
	}
}
