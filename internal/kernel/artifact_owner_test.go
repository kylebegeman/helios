package kernel

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/state"
)

func TestRecoveryChecksManagedOwnerAndCanUndoWithMissingSource(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		recovery Recovery
		missing  bool
		status   state.OperationStatus
	}{
		{"app.rehearse", Resume, true, state.Failed},
		{"app.deploy", Resume, true, state.Succeeded},
		{"app.rehearse", Compensate, false, state.Failed},
		{"app.rehearse", Compensate, true, state.Compensated},
	} {
		t.Run(tc.kind+"/"+string(tc.recovery)+"/"+string(tc.status), func(t *testing.T) {
			store := newStore(t)
			owner, err := artifactcache.Identify(store.Path())
			if err != nil {
				t.Fatal(err)
			}
			name := "source-" + strings.Repeat("c", 64)
			object := filepath.Join(t.TempDir(), artifactcache.Directory, name)
			source := filepath.Join(object, "source")
			if err := os.MkdirAll(source, 0o700); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if err := artifactcache.Register(object, name, owner, false, now); err != nil {
				t.Fatal(err)
			}
			// The fixture rebuilds its steps without reading the original
			// source, as a rehearsal with a saved reservation can.
			kind := tc.kind
			markers := t.TempDir()
			raw, err := json.Marshal(map[string]any{"source": source, "dir": markers, "steps": 2, "recovery": tc.recovery})
			if err != nil {
				t.Fatal(err)
			}
			engine := New(store, Registry{kind: Exercise{}}, "fixture", WithClock(func() time.Time { return now }))
			engine.crashAfterStep = func(index int) bool { return index == 0 }
			var id string
			_, err = engine.Run(t.Context(), kind, raw, func(event Event) { id = event.Operation })
			if !errors.Is(err, errCrashed) || !exists(filepath.Join(markers, "step-1")) {
				t.Fatalf("interruption after first step: %v", err)
			}
			if tc.missing {
				if err := os.RemoveAll(object); err != nil {
					t.Fatal(err)
				}
			} else {
				other, err := artifactcache.Identify(newStore(t).Path())
				if err != nil {
					t.Fatal(err)
				}
				if err := artifactcache.Register(object, name, other, false, now); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(time.Minute)
			if n, err := engine.Recover(t.Context(), func(Event) {}); n != 1 || err != nil {
				t.Fatalf("recovered %d: %v", n, err)
			}
			receipt, err := engine.ReceiptOf(t.Context(), id)
			if err != nil || receipt.Status != tc.status || exists(filepath.Join(markers, "step-2")) != (tc.status == state.Succeeded) {
				t.Fatalf("recovery consumed an unowned source or skipped cleanup: %+v %v", receipt, err)
			}
			if exists(filepath.Join(markers, "step-1")) == (tc.status == state.Compensated) {
				t.Fatalf("first step undo disagrees with %s", tc.status)
			}
		})
	}
}
