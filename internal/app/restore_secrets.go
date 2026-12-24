package app

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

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

// backupsNeedSecrets reports whether a backup of any of these revisions is
// restored only with the app's sealed secrets. A manifest that doesn't parse
// can't say that it isn't.
func backupsNeedSecrets(revs []state.Revision) bool {
	return slices.ContainsFunc(revs, func(rev state.Revision) bool {
		var m manifest.Manifest
		return json.Unmarshal(rev.Manifest, &m) != nil || len(snapshotSecretNames(&m)) > 0
	})
}

func snapshotSecretMAC(p appBackupProvenance, names []string, values map[string]string, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("the snapshot needs its original storage backup password to verify application secrets")
	}
	selected := make(map[string]string, len(names))
	for _, name := range names {
		value := values[name]
		if value == "" {
			return nil, fmt.Errorf("%s's original secret %s is missing", p.App, name)
		}
		selected[name] = value
	}
	mac := hmac.New(sha256.New, []byte(password))
	if err := json.NewEncoder(mac).Encode(selected); err != nil {
		return nil, err
	}
	p.SecretMAC = "" // The evidence cannot be part of its own salt.
	metadata, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	salt := append([]byte("helios app restore keys v1\x00"), metadata...)
	// This work factor and the canonical JSON above form the portable v1
	// format. A repository reader who knows all but one value still has
	// to pay this cost for each guess at the missing credential.
	const iterations = 600_000
	return pbkdf2.Key(sha256.New, string(mac.Sum(nil)), salt, iterations, sha256.Size)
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
		for name, value := range derived {
			if old, ok := values[name]; ok && old != value {
				return nil, fmt.Errorf("restore %s's original secrets: %s differs from its derived value", m.App, name)
			}
			values[name] = value
		}
	}
	return values, nil
}

// Use the immutable revision pin both when making a snapshot and when
// checking an archived or re-sealed copy of that revision's credentials.
func pinnedRestoreValues(store *secrets.Store, rev state.Revision, m *manifest.Manifest) (map[string]string, error) {
	values, err := store.Load(rev.App, rev.SecretsVersion)
	if err != nil {
		return nil, err
	}
	return restoreSecretValues(m, values)
}

func readSnapshotSecretProof(dir string, m *manifest.Manifest, raw []byte) (*appBackupProvenance, error) {
	path := filepath.Join(dir, appBackupProvenanceFile)
	var metadata appBackupProvenance
	if err := recoveryPlainFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &metadata) != nil || metadata.Format != appBackupProvenanceFormat ||
		metadata.App != m.App || metadata.Revision == "" || metadata.SecretsVersion < 0 || metadata.CapturedAt.IsZero() ||
		metadata.ManifestSHA256 != backupManifestHash(raw) || (metadata.SecretMAC != "" && (metadata.SecretsVersion == 0 || len(metadata.SecretMAC) != 2*sha256.Size)) {
		return nil, fmt.Errorf("snapshot has invalid key provenance for %s", m.App)
	}
	return &metadata, nil
}

func (p *appBackupProvenance) verify(store *secrets.Store, names []string, values map[string]string) error {
	storage, err := integration.LoadStorage(store)
	if err != nil {
		return err
	}
	got, err := snapshotSecretMAC(*p, names, values, storage.Password)
	if err != nil {
		return err
	}
	want, err := hex.DecodeString(p.SecretMAC)
	if err != nil || !hmac.Equal(got, want) {
		return fmt.Errorf("%s's secrets do not match the snapshot; use the original secrets and storage backup password from the captured revision", p.App)
	}
	return nil
}
