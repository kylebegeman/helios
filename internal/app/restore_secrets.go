package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
)

// Only the encrypted app snapshot carries the MAC. The machine catalog and
// public move handoff retain their existing revision metadata.
type appSnapshotMetadata struct {
	appBackupProvenance
	SecretMAC string `json:"restore_secrets_hmac_sha256_v1,omitempty"`
}

// Include the values that can reach app data, including overrides of generated
// literals and the implicit database URL. An unrelated secret can rotate.
func snapshotSecretNames(m *manifest.Manifest) []string {
	names := map[string]bool{}
	for _, w := range m.Workloads {
		for _, name := range w.Secrets {
			names[name] = true
		}
	}
	if m.Secrets != nil {
		for name := range m.Secrets.Generate {
			names[name] = true
		}
		for name := range m.Secrets.Derive {
			names[name] = true
		}
	}
	if m.PostgresVersion() != "" {
		names[postgresPasswordName] = true
		for _, name := range m.Data.Postgres.Secrets {
			names[name] = true
		}
		if m.InjectsDatabaseURL() {
			names[DatabaseURLName] = true
		}
	}
	if m.HasObjects() {
		names[ObjectsUserName], names[ObjectsPasswordName] = true, true
	}
	return sortedKeys(names)
}

func snapshotSecretMAC(p appBackupProvenance, names []string, values map[string]string, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("the snapshot needs its original storage backup password to verify application secrets")
	}
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write([]byte("helios/app-snapshot/restore-secrets/v1\x00"))
	enc := json.NewEncoder(mac)
	if err := enc.Encode(p); err != nil {
		return nil, err
	}
	for _, name := range names {
		value, ok := values[name]
		if !ok {
			return nil, fmt.Errorf("%s's original secret %s is missing", p.App, name)
		}
		if err := enc.Encode([2]string{name, value}); err != nil {
			return nil, err
		}
	}
	return mac.Sum(nil), nil
}

// restoreSecretValues only rebuilds deterministic values. The database and
// its init scripts consume this exact map after verification, without another
// lookup of the mutable current version or a call into deploy's key generator.
func restoreSecretValues(m *manifest.Manifest, current map[string]string) (map[string]string, error) {
	values := maps.Clone(current)
	if m.InjectsDatabaseURL() && values[DatabaseURLName] == "" && values[postgresPasswordName] != "" {
		values[DatabaseURLName] = postgresURL(m, values[postgresPasswordName])
	}
	if m.Secrets != nil {
		for name, format := range m.Secrets.Generate {
			if _, ok := values[name]; ok {
				continue
			}
			f, err := manifest.ParseSecretFormat(format)
			if err != nil {
				return nil, err
			}
			if f.Kind == "value" {
				values[name] = f.Value
			}
		}
		derived, err := manifest.Derive(m.Secrets.Derive, values, map[string]string{"postgres": PostgresContainer(m.App), "objects": ObjectsContainer(m.App)})
		if err != nil {
			return nil, fmt.Errorf("rebuilding original secrets for %s: %w", m.App, err)
		}
		maps.Copy(values, derived)
	}
	return values, nil
}

func readSnapshotSecretProof(dir string, m *manifest.Manifest, raw []byte) (*appSnapshotMetadata, error) {
	path := filepath.Join(dir, appBackupProvenanceFile)
	var metadata appSnapshotMetadata
	if err := recoveryPlainFile(path); err == nil {
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &metadata) == nil && metadata.Format == appBackupProvenanceFormat &&
			metadata.App == m.App && metadata.Revision != "" && metadata.SecretsVersion > 0 && !metadata.CapturedAt.IsZero() &&
			metadata.ManifestSHA256 == backupManifestHash(raw) && len(metadata.SecretMAC) == 2*sha256.Size {
			return &metadata, nil
		}
	}
	return nil, fmt.Errorf("snapshot has no valid original secret proof for %s; take a fresh app backup on the source or use a verified whole-machine recovery point", m.App)
}

func (p *appSnapshotMetadata) verify(store *secrets.Store, names []string, values map[string]string) error {
	storage, err := integration.LoadStorage(store)
	if err != nil {
		return err
	}
	got, err := snapshotSecretMAC(p.appBackupProvenance, names, values, storage.Password)
	if err != nil {
		return err
	}
	want, err := hex.DecodeString(p.SecretMAC)
	if err != nil || !hmac.Equal(got, want) {
		return fmt.Errorf("%s's secrets do not match the snapshot; use the original revision's secrets and storage backup password", p.App)
	}
	return nil
}
