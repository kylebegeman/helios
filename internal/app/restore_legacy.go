package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// Legacy captures carry no portable key proof. A local writer receipt binds
// the full restic ID to this machine. The capture provenance (or an older
// checkpoint's release boundary) selects its original sealed revision.
type localRestoreHistory struct {
	db         *state.Store
	secrets    *secrets.Store
	checkpoint *state.ReleaseBoundary
}

func (h *localRestoreHistory) verify(ctx context.Context, snap *restic.Snapshot, m *manifest.Manifest, manifestHash string, p *appBackupProvenance, keys map[string]string) error {
	unproven := fmt.Errorf("cannot verify %s's original secrets from this machine's capture and sealed revision history; recover from the sealed machine backup or take a fresh app backup", m.App)
	if h == nil || snap == nil || !fullSnapshotID.MatchString(snap.ID) {
		return unproven
	}
	kind := state.BackupRunBackup
	var revision string
	captured := snap.Time
	if h.checkpoint != nil {
		kind = releaseCheckpointRun
		if h.checkpoint.App != m.App || h.checkpoint.Snapshot != snap.ID {
			return unproven
		}
		revision = h.checkpoint.PreviousRevision
	} else if p != nil {
		revision = p.Revision
	}
	if revision == "" {
		return unproven
	}
	made, err := h.db.SnapshotsMade(ctx, m.App, kind)
	if err != nil {
		return err
	}
	if !made[snap.ID] {
		return unproven
	}
	rev, err := h.db.GetRevision(ctx, m.App, revision)
	if errors.Is(err, state.ErrNotFound) {
		return unproven
	}
	if err != nil {
		return err
	}
	if rev.SecretsVersion <= 0 || backupManifestHash(rev.Manifest) != manifestHash {
		return unproven
	}
	if p != nil {
		if validateAppBackupProvenance(*rev, *p) != nil {
			return unproven
		}
		captured = p.CapturedAt
	}
	if captured.IsZero() || captured.Before(rev.CreatedAt) {
		return unproven
	}

	identity, err := targetRecoveryIdentity(h.secrets)
	if err != nil {
		return err
	}
	path := filepath.Join(h.secrets.Dir, m.App, fmt.Sprintf("v%d.age", rev.SecretsVersion))
	_, sealed, err := readSealedRecoveryVersion(path, identity, m.App, rev.SecretsVersion)
	if err != nil {
		return fmt.Errorf("%w: %w", unproven, err)
	}
	// Removing an app store allows its numbers to be reused. A new value at
	// the same number after capture cannot be evidence of the original key.
	if sealed.At.IsZero() || sealed.At.After(captured) {
		return unproven
	}
	original, err := restoreSecretValues(m, sealed.Values)
	if err != nil {
		return err
	}
	if !maps.Equal(original, keys) {
		return unproven
	}
	return nil
}
