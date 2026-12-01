package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

type localRestoreHistory struct {
	db         *state.Store
	sealed     *secrets.Store
	checkpoint *state.Revision
}

// A capture without portable evidence can use this machine's full writer
// receipt and the original revision's authenticated sealed history. A different
// machine, or a store re-created after capture, cannot supply either by name.
func (h localRestoreHistory) verify(ctx context.Context, snapshot *restic.Snapshot, m *restoreManifest, values map[string]string) error {
	unproven := fmt.Errorf("cannot verify %s's original secrets from local capture and sealed history; use a verified whole-machine recovery point or take a fresh app backup", m.App)
	if snapshot == nil || !fullSnapshotID.MatchString(snapshot.ID) {
		return unproven
	}
	kind := state.BackupRunBackup
	var revision string
	if h.checkpoint != nil {
		kind, revision = releaseCheckpointRun, h.checkpoint.ID
	} else if m.proof != nil {
		revision = m.proof.Revision
	}
	if revision == "" {
		return unproven
	}
	made, err := h.db.SnapshotsMade(ctx, m.App, kind)
	if err != nil {
		return err
	}
	if !made[snapshot.ID] {
		return unproven
	}
	rev, err := h.db.GetRevision(ctx, m.App, revision)
	if errors.Is(err, state.ErrNotFound) {
		return unproven
	}
	if err != nil {
		return err
	}
	if rev.SecretsVersion <= 0 || m.manifestHash != backupManifestHash(rev.Manifest) {
		return unproven
	}
	captured := snapshot.Time
	if m.proof != nil {
		if validateAppBackupProvenance(*rev, *m.proof) != nil {
			return unproven
		}
		captured = m.proof.CapturedAt
	}
	if captured.IsZero() || captured.Before(rev.CreatedAt) {
		return unproven
	}
	identity, err := targetRecoveryIdentity(h.sealed)
	if err != nil {
		return err
	}
	path := filepath.Join(h.sealed.Dir, m.App, fmt.Sprintf("v%d.age", rev.SecretsVersion))
	_, bundle, err := readSealedRecoveryVersion(path, identity, m.App, rev.SecretsVersion)
	if err != nil {
		return fmt.Errorf("%w: %w", unproven, err)
	}
	if bundle.At.IsZero() || bundle.At.After(captured) {
		return unproven
	}
	original := bundle.Values
	if h.checkpoint == nil {
		original, err = restoreSecretValues(m.Manifest, original)
		if err != nil {
			return err
		}
	}
	for _, name := range m.names {
		if original[name] == "" || original[name] != values[name] {
			return unproven
		}
	}
	return nil
}
