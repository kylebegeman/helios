package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/kernel"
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
				// A local restore read this one, and successful older captures
				// recorded its short prefix, one without the time it was taken and
				// one with another time. None proves who wrote the full ID.
				now := time.Now().UTC()
				for _, record := range []state.BackupRun{
					{Kind: state.BackupRunRestore, Snapshot: foreign}, {Kind: state.BackupRunBackup, Snapshot: foreign[:8]},
					{Kind: state.BackupRunBackup, Snapshot: foreign[:8], SnapshotAt: now.Add(-time.Minute)},
				} {
					id, err := b.Store.StartBackupRun(t.Context(), in.App, record.Kind, now.Add(-time.Hour))
					if err != nil {
						t.Fatal(err)
					}
					record.OK, record.FinishedAt = true, now
					if err := b.Store.FinishBackupRun(t.Context(), id, record); err != nil {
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

// An installation from before 0.7.10 recorded its backups by a short prefix and
// the time each was taken. Retention knows those snapshots as this machine's,
// so it clears and prunes again. A backup such a release resumed may have
// recorded another machine's snapshot, and its own log then names a different
// one.
func TestBackupRetentionClearsCapturesRecordedByAShortPrefix(t *testing.T) {
	for _, machine := range []bool{false, true} {
		for _, resumed := range []bool{false, true} {
			t.Run(map[bool]string{false: "app", true: "machine"}[machine]+"/"+map[bool]string{false: "own captures", true: "another machine's"}[resumed], func(t *testing.T) {
				b, raw := backupIdentityFixture(t, machine)
				var in BackupInput
				if err := json.Unmarshal(raw, &in); err != nil {
					t.Fatal(err)
				}
				at := time.Now().UTC()
				taken := func(digit string, days int) restic.Snapshot {
					return restic.Snapshot{ID: strings.Repeat(digit, 64), Time: at.AddDate(0, 0, -days)}
				}
				current, monthly, old, older := taken("b", 0), taken("1", 40), taken("2", 41), taken("3", 42)
				for _, snap := range []restic.Snapshot{monthly, old, older} {
					id, err := b.Store.StartBackupRun(t.Context(), in.App, state.BackupRunBackup, snap.Time.Add(-time.Second))
					if err != nil {
						t.Fatal(err)
					}
					if err := b.Store.FinishBackupRun(t.Context(), id, state.BackupRun{OK: true, Snapshot: short(snap.ID), SnapshotAt: snap.Time, FinishedAt: snap.Time.Add(time.Minute)}); err != nil {
						t.Fatal(err)
					}
					logged := short(snap.ID)
					if resumed && snap.ID == monthly.ID {
						logged = "99999999"
					}
					op := state.NewOperation{ID: "op-" + short(snap.ID), Kind: BackupKind, Target: in.App, Input: raw, Plan: json.RawMessage(`{}`),
						Recovery: string(kernel.Resume), StepNames: []string{"snapshot"}, CreatedAt: snap.Time}
					if err := b.Store.CreateOperation(t.Context(), op); err != nil {
						t.Fatal(err)
					}
					if err := b.Store.StepFinished(t.Context(), op.ID, 0, state.StepSucceeded, "", "snapshot "+logged+": 3 files, 30 B\n", snap.Time); err != nil {
						t.Fatal(err)
					}
				}
				dryRun, err := json.Marshal([]map[string][]restic.Snapshot{{"keep": {current, monthly}, "remove": {old, older}}})
				if err != nil {
					t.Fatal(err)
				}
				commands := resticRuns(t, restic.Summary{SnapshotID: current.ID, BackupStart: at, BackupEnd: at.Add(time.Second), TotalFiles: 1}, string(dryRun), nil)
				output := runBackup(t, b, raw)
				forgets, prunes := commandsNamed(*commands, "forget"), commandsNamed(*commands, "prune")
				last, err := b.Store.LastBackupRun(t.Context(), in.App, state.BackupRunBackup)
				if err != nil || last == nil || last.Snapshot != current.ID {
					t.Fatalf("the backup's own run: %+v %v", last, err)
				}
				if resumed {
					if len(forgets) != 1 || len(prunes) != 0 || !strings.Contains(last.Detail, RetentionDeferred) {
						t.Fatalf("retention went on past a snapshot no backup logged as its own: %v %v %+v", forgets, prunes, last)
					}
					return
				}
				if len(forgets) != 2 || !slices.Equal(forgets[1], []string{"forget", "--json", old.ID, older.ID}) || len(prunes) != 1 || strings.Contains(last.Detail, RetentionDeferred) {
					t.Fatalf("retention did not clear: forgot %v, pruned %v, run %+v\n%s", forgets, prunes, last, output)
				}
				if !strings.Contains(output, "removed 2 old snapshot(s)") {
					t.Fatalf("output does not say what was removed:\n%s", output)
				}
			})
		}
	}
}
