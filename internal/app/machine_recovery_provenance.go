package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

const appBackupProvenanceFile = "backup-revision.json"
const appBackupProvenanceFormat = 1

// appBackupProvenance binds quiesced data to the code and secret version
// that produced it. Volume/service layout alone cannot prove compatibility.
type appBackupProvenance struct {
	Format         int       `json:"format"`
	App            string    `json:"app"`
	Revision       string    `json:"revision"`
	SecretsVersion int       `json:"secrets_version"`
	ManifestSHA256 string    `json:"manifest_sha256"`
	RestoreKeysMAC string    `json:"restore_keys_mac,omitempty"`
	CapturedAt     time.Time `json:"captured_at"`
}

func backupManifestHash(data []byte) string {
	var compact bytes.Buffer
	if json.Compact(&compact, data) == nil {
		data = compact.Bytes()
	}
	sum := sha256.Sum256(bytes.TrimSpace(data))
	return hex.EncodeToString(sum[:])
}

func newAppBackupProvenance(rev state.Revision, captured time.Time) appBackupProvenance {
	return appBackupProvenance{Format: appBackupProvenanceFormat, App: rev.App, Revision: rev.ID,
		SecretsVersion: rev.SecretsVersion, ManifestSHA256: backupManifestHash(rev.Manifest), CapturedAt: captured.UTC()}
}

func freshRecoveryBackupRequired(rev state.Revision) error {
	return fmt.Errorf("%s's data backup does not prove compatibility with active revision %s and secret version %d; run helios backup %s before backing up the whole machine", rev.App, rev.ID, rev.SecretsVersion, rev.App)
}

func validateAppBackupProvenance(rev state.Revision, p appBackupProvenance) error {
	if p.Format != appBackupProvenanceFormat || p.App != rev.App || p.Revision != rev.ID ||
		p.SecretsVersion != rev.SecretsVersion || p.ManifestSHA256 != backupManifestHash(rev.Manifest) ||
		p.CapturedAt.IsZero() || p.CapturedAt.Before(rev.CreatedAt) {
		return freshRecoveryBackupRequired(rev)
	}
	return nil
}

func loadAppBackupProvenance(dir string) (appBackupProvenance, error) {
	var p appBackupProvenance
	path := filepath.Join(dir, appBackupProvenanceFile)
	if err := recoveryPlainFile(path); err != nil {
		return p, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(data, &p)
	return p, err
}

func readAppBackupProvenance(dir string, rev state.Revision) (appBackupProvenance, error) {
	p, err := loadAppBackupProvenance(dir)
	if err != nil {
		return p, freshRecoveryBackupRequired(rev)
	}
	if err := validateAppBackupProvenance(rev, p); err != nil {
		return p, err
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil || backupManifestHash(manifest) != p.ManifestSHA256 {
		return p, freshRecoveryBackupRequired(rev)
	}
	return p, nil
}

func writeAppBackupProvenance(dir string, rev state.Revision, captured time.Time, store *secrets.Store, password string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	if backupManifestHash(raw) != backupManifestHash(rev.Manifest) {
		return errors.New("the active revision changed after this backup was prepared; start a fresh app backup")
	}
	p := newAppBackupProvenance(rev, captured)
	if err := validateAppBackupProvenance(rev, p); err != nil {
		return err
	}
	keys, err := pinnedRestoreKeys(store, rev)
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		p.RestoreKeysMAC, err = p.keyMAC(password, keys)
		if err != nil {
			return err
		}
	}
	return writeRecoveryJSON(filepath.Join(dir, appBackupProvenanceFile), p)
}

func pinnedRestoreKeys(store *secrets.Store, rev state.Revision) (map[string]string, error) {
	var m manifest.Manifest
	if err := json.Unmarshal(rev.Manifest, &m); err != nil {
		return nil, err
	}
	values, err := store.Load(rev.App, rev.SecretsVersion)
	if err != nil {
		return nil, err
	}
	return restoreSecretValues(&m, values)
}
