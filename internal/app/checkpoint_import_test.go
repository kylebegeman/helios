package app

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/state"
)

func TestRetentionPreservesCheckpointsFromImportedBackupHistory(t *testing.T) {
	b, raw := backupIdentityFixture(t, false)
	var in BackupInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	capture := func(store *state.Store, snapshot string) {
		t.Helper()
		id, err := store.StartBackupRun(t.Context(), in.App, releaseCheckpointRun, at)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.FinishBackupRun(t.Context(), id, state.BackupRun{OK: true, Snapshot: snapshot, FinishedAt: at}); err != nil {
			t.Fatal(err)
		}
	}

	source := releaseTestStore(t)
	capture(source, checkpointA)
	capture(source, checkpointC)
	// The imported database may also contain the boundary. Its status
	// can change here independently of the source machine.
	const importedRevision = "source-release"
	boundary := state.ReleaseBoundary{App: in.App, Revision: importedRevision, PreviousRevision: "prior", Compatibility: manifest.DataRestoreRequired, Snapshot: checkpointA, StartedAt: at.Add(-time.Hour)}
	if err := source.BeginReleaseBoundary(t.Context(), boundary); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.ImportMachineRecovery(t.Context(), source.Path(), "recovery-test", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.FinishReleaseBoundary(t.Context(), in.App, importedRevision, state.ReleaseRestored, "", at); err != nil {
		t.Fatal(err)
	}
	capture(b.Store, checkpointB)
	history, err := b.Store.BackupRuns(t.Context(), in.App, releaseCheckpointRun, 10)
	if err != nil || len(history) != 3 || history[0].Snapshot != checkpointB {
		t.Fatalf("recovered and local checkpoint history: %+v, error %v", history, err)
	}
	dryRun := `[{"remove":[{"id":"` + checkpointA + `","tags":["bedrock","bedrock-release-checkpoint"]},{"id":"` + checkpointC + `","tags":["bedrock","bedrock-release-checkpoint"]},{"id":"` + checkpointB + `","tags":["bedrock","bedrock-release-checkpoint"]}]}]`
	summary := restic.Summary{SnapshotID: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", BackupStart: at, BackupEnd: at.Add(time.Second), TotalFiles: 1}
	commands := resticRuns(t, summary, dryRun, nil)
	runBackup(t, b, raw)
	forgets := commandsNamed(*commands, "forget")
	if len(forgets) != 2 || !slices.Equal(forgets[1], []string{"forget", "--json", checkpointB}) {
		t.Fatalf("retention must forget only the local checkpoint, got %v", forgets)
	}
}
