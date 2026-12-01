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

	"strings"

	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
)

// restoreSecretValues selects the credentials the manifest uses. A transfer
// can renumber a version, retain other target secrets, or omit values the
// manifest can recreate. None of those changes the keys the app runs with.
func restoreSecretValues(m *manifest.Manifest, values map[string]string) (map[string]string, error) {
	values = maps.Clone(values)
	required := map[string]bool{}
	for _, w := range m.Workloads {
		for _, name := range w.Secrets {
			required[name] = true
		}
	}
	if m.PostgresVersion() != "" {
		required[postgresPasswordName] = true
		for _, name := range m.Data.Postgres.Secrets {
			required[name] = true
		}
		if m.InjectsDatabaseURL() {
			required[DatabaseURLName] = true
			if values[DatabaseURLName] == "" {
				values[DatabaseURLName] = defaultDatabaseURL(m, values[postgresPasswordName])
			}
		}
	}
	if m.HasObjects() {
		required[ObjectsUserName], required[ObjectsPasswordName] = true, true
	}
	if m.Secrets != nil {
		for name, format := range m.Secrets.Generate {
			required[name] = true
			f, err := manifest.ParseSecretFormat(format)
			if err != nil {
				return nil, err
			}
			if _, exists := values[name]; !exists && f.Kind == "value" {
				values[name] = f.Value
			}
		}
		derived, err := manifest.Derive(m.Secrets.Derive, values, map[string]string{"postgres": PostgresContainer(m.App), "objects": ObjectsContainer(m.App)})
		if err != nil {
			return nil, fmt.Errorf("restore %s's original secrets: %w", m.App, err)
		}
		for name, value := range derived {
			if old, ok := values[name]; ok && old != value {
				return nil, fmt.Errorf("restore %s's original secrets: %s differs from its derived value", m.App, name)
			}
			values[name] = value
			required[name] = true
		}
	}
	keys := make(map[string]string, len(required))
	var missing []string
	for _, name := range sortedKeys(required) {
		if values[name] == "" {
			missing = append(missing, name)
		}
		keys[name] = values[name]
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("restore %s's original secrets from the sealed machine backup before restoring data; missing: %s", m.App, strings.Join(missing, ", "))
	}
	return keys, nil
}

func requireRestoreSecrets(store *secrets.Store, m *manifest.Manifest) error {
	values, _, err := store.LoadCurrent(m.App)
	if err != nil {
		return err
	}
	_, err = restoreSecretValues(m, values)
	return err
}

// The v1 evidence binds a single credential set to a single capture. Stretch
// the keyed result so a known repository password or known app values alone
// do not make guesses against the other side cheap. Both sides of a transfer
// already have the repository password.
const restoreKeyIterations = 600_000

func (p appBackupProvenance) keyMAC(repoPassword string, keys map[string]string) (string, error) {
	if repoPassword == "" {
		return "", errors.New("missing repository password for app backup key verification")
	}
	mac := hmac.New(sha256.New, []byte(repoPassword))
	if err := json.NewEncoder(mac).Encode(keys); err != nil {
		return "", err
	}
	p.RestoreKeysMAC = ""
	metadata, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	salt := append([]byte("helios app restore keys v1\x00"), metadata...)
	proof, err := pbkdf2.Key(sha256.New, string(mac.Sum(nil)), salt, restoreKeyIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(proof), nil
}

func verifyStagedRestoreKeys(dir, manifestHash string, m *manifest.Manifest, store *secrets.Store, values map[string]string, legacy func(*appBackupProvenance, map[string]string) error) error {
	keys, err := restoreSecretValues(m, values)
	if err != nil {
		return err
	}
	p, err := loadAppBackupProvenance(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read app backup provenance: %w", err)
	}
	if p.RestoreKeysMAC != "" && (p.Format != appBackupProvenanceFormat || p.App != m.App || p.ManifestSHA256 != manifestHash) {
		return errors.New("snapshot key evidence does not match its manifest")
	}
	if p.RestoreKeysMAC == "" && len(keys) > 0 && legacy != nil {
		if errors.Is(err, os.ErrNotExist) {
			return legacy(nil, keys)
		}
		return legacy(&p, keys)
	}
	return checkRestoreKeyEvidence(p, m.App, store, keys)
}

func checkRestoreKeyEvidence(p appBackupProvenance, app string, store *secrets.Store, keys map[string]string) error {
	if len(keys) == 0 && p.RestoreKeysMAC == "" {
		return nil
	}
	if p.RestoreKeysMAC == "" {
		return fmt.Errorf("snapshot cannot verify %s's original secrets; use a sealed machine recovery point or take a fresh app backup on the source", app)
	}
	storage, err := integration.LoadStorage(store)
	if err != nil {
		return err
	}
	want, err := p.keyMAC(storage.Password, keys)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(want), []byte(p.RestoreKeysMAC)) {
		return fmt.Errorf("snapshot requires %s's original secrets and the backup password used at capture; restore the captured values before restoring data", p.App)
	}
	return nil
}
