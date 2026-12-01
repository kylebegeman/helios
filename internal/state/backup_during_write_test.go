package state

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestBackupDuringAWriteContainsExactlyCommittedState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	writer := open(t)
	// Start with a valid, empty main file. The committed row below lives in
	// its WAL, so a filesystem-only copy is valid SQLite with stale data.
	if _, err := writer.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	// Keep a reader on the previously published file throughout its replacement.
	dest := filepath.Join(t.TempDir(), "backup.db")
	if err := writer.BackupTo(ctx, dest); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	const first = "https://committed.example.com"
	const later = "https://pending.example.com"
	if err := writer.AddWatch(ctx, first, time.Now()); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(writer.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := writer.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO watches (url, added_at) VALUES (?, ?)", later, unix(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := reader.BackupTo(ctx, dest); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(held)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(old, before) {
		t.Fatal("publishing a backup changed the file an existing reader held open")
	}
	saved, err := OpenReadOnly(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	got, err := saved.Watches(ctx)
	if err != nil || len(got) != 1 || got[0].URL != first {
		t.Fatalf("backup included uncommitted changes or lost committed ones: %v, %v", got, err)
	}
	got, err = writer.Watches(ctx)
	if err != nil || len(got) != 2 {
		t.Fatalf("source writer lost changes during backup: %v, %v", got, err)
	}
}

func TestContendedJournalWriteCanRetryAfterTheOtherWriterCommits(t *testing.T) {
	ctx := t.Context()
	first := open(t)
	second, err := Open(first.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	// Return contention immediately so the test does not depend on scheduling
	// a goroutine before SQLite's normal busy timeout expires.
	if _, err := second.db.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	tx, err := first.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const pending = "https://pending.example.com"
	at := time.Now()
	if _, err := tx.ExecContext(ctx, "INSERT INTO watches (url, added_at) VALUES (?, ?)", pending, unix(at)); err != nil {
		t.Fatal(err)
	}
	op := newOp("contended", at)
	err = second.CreateOperation(ctx, op)
	var dbErr *sqlite.Error
	if !errors.As(err, &dbErr) || dbErr.Code() != sqlite3.SQLITE_BUSY {
		t.Fatalf("second write to the locked state file returned %v, want SQLITE_BUSY", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := second.CreateOperation(ctx, op); err != nil {
		t.Fatalf("retry after the other writer committed: %v", err)
	}
	_, steps, err := first.Get(ctx, op.ID)
	if err != nil || len(steps) != len(op.StepNames) {
		t.Fatalf("retried journal entry: steps %v, error %v", steps, err)
	}
	rows, err := second.Watches(ctx)
	if err != nil || len(rows) != 1 || rows[0].URL != pending {
		t.Fatalf("first writer's committed state: %v, %v", rows, err)
	}
}
