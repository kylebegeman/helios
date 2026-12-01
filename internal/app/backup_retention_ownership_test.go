package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/state"
)

// recordRetentionCapture records the capture receipt, including a snapshot
// that is already in the repository even if its backup run never finishes.
func recordRetentionCapture(t *testing.T, store *state.Store, app, snapshot string) {
	t.Helper()
	run, err := store.StartBackupRun(t.Context(), app, state.BackupRunBackup, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSnapshotMade(t.Context(), run, snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestBackupRetentionRequiresLocalCaptureOwnership(t *testing.T) {
	local, current, foreign := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	for _, machine := range []bool{false, true} {
		for _, tc := range []struct {
			name                 string
			keep, remove, forget []string
			deferred             bool
		}{
			{"only local captures", []string{current}, []string{local}, []string{local}, false},
			{"foreign candidate", []string{current}, []string{local, foreign}, []string{local}, true},
			{"foreign capture displaces a local keeper", []string{foreign}, []string{local, current}, nil, true},
			{"policy omits its keep list", nil, []string{local}, nil, true},
		} {
			t.Run(map[bool]string{false: "app", true: "machine"}[machine]+"/"+tc.name, func(t *testing.T) {
				b, raw := backupIdentityFixture(t, machine)
				var in BackupInput
				if err := json.Unmarshal(raw, &in); err != nil {
					t.Fatal(err)
				}
				recordRetentionCapture(t, b.Store, in.App, local)
				// A local restore read this one, and a successful older capture
				// recorded its short prefix. Neither proves who wrote the full ID.
				for _, record := range []struct{ kind, id string }{
					{state.BackupRunRestore, foreign}, {state.BackupRunBackup, foreign[:8]},
				} {
					id, err := b.Store.StartBackupRun(t.Context(), in.App, record.kind, time.Now().UTC().Add(-time.Hour))
					if err != nil {
						t.Fatal(err)
					}
					if err := b.Store.FinishBackupRun(t.Context(), id, state.BackupRun{OK: true, Snapshot: record.id, FinishedAt: time.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
				}
				group := map[string][]restic.Snapshot{}
				for _, id := range tc.keep {
					group["keep"] = append(group["keep"], restic.Snapshot{ID: id})
				}
				for _, id := range tc.remove {
					group["remove"] = append(group["remove"], restic.Snapshot{ID: id})
				}
				dryRun, err := json.Marshal([]map[string][]restic.Snapshot{group})
				if err != nil {
					t.Fatal(err)
				}
				at := time.Now().UTC()
				commands := resticRuns(t, restic.Summary{SnapshotID: current, BackupStart: at, BackupEnd: at.Add(time.Second), TotalFiles: 1}, string(dryRun), nil)
				output := runBackup(t, b, raw)
				var forgotten []string
				for _, cmd := range commandsNamed(*commands, "forget") {
					if !slices.Contains(cmd, "--dry-run") {
						forgotten = append(forgotten, cmd[2:]...)
					}
				}
				if !slices.Equal(forgotten, tc.forget) {
					t.Fatalf("forgot %v, want %v", forgotten, tc.forget)
				}
				if got := strings.Contains(output, RetentionDeferred); got != tc.deferred {
					t.Fatalf("retention deferred = %v, want %v: %s", got, tc.deferred, output)
				}
				if pruned := len(commandsNamed(*commands, "prune")) != 0; pruned == tc.deferred {
					t.Fatalf("prune ran = %v after %s", pruned, output)
				}
			})
		}
	}
}
