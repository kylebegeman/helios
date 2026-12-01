package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/kylebegeman/helios/internal/state"
)

// A capture without portable evidence can use this machine's full writer
// receipt and the original revision's authenticated sealed history. A different
// machine, or a store re-created after capture, cannot supply either by name.
func (x *restoring) verifyLegacyKeys(ctx context.Context, m *restoreManifest, values map[string]string) error {
	unproven := fmt.Errorf("cannot verify %s's original secrets from local capture and sealed history; use a verified whole-machine recovery point or take a fresh app backup", x.app)
	if x.snapshot == nil || !fullSnapshotID.MatchString(x.snapshot.ID) {
		return unproven
	}
	sealed := x.r.Secrets
	kind := state.BackupRunBackup
	var revision string
	if x.checkpoint != nil {
		if x.asked != x.snapshot.ID || x.originalStore == nil {
			return unproven
		}
		sealed, kind, revision = x.originalStore, releaseCheckpointRun, x.checkpoint.ID
	} else if m.proof != nil {
		revision = m.proof.Revision
	}
	if revision == "" {
		return unproven
	}
	made, err := x.r.Store.SnapshotsMade(ctx, x.app, kind)
	if err != nil {
		return err
	}
	if !made[x.snapshot.ID] {
		return unproven
	}
	rev, err := x.r.Store.GetRevision(ctx, x.app, revision)
	if errors.Is(err, state.ErrNotFound) {
		return unproven
	}
	if err != nil {
		return err
	}
	if rev.SecretsVersion <= 0 || m.manifestHash != backupManifestHash(rev.Manifest) {
		return unproven
	}
	captured := x.snapshot.Time
	if m.proof != nil {
		if validateAppBackupProvenance(*rev, m.proof.appBackupProvenance) != nil {
			return unproven
		}
		captured = m.proof.CapturedAt
	}
	if captured.IsZero() || captured.Before(rev.CreatedAt) {
		return unproven
	}
	original, written, err := sealed.LoadWithTimestamp(x.app, rev.SecretsVersion)
	if err != nil {
		return fmt.Errorf("%w: %w", unproven, err)
	}
	if written.IsZero() || written.After(captured) {
		return unproven
	}
	if x.checkpoint == nil {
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
