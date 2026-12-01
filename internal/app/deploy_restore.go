package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kylebegeman/helios/internal/manifest"
)

// Keys name the destination inside the private capture: postgres, or
// volume-<declared name>. These files are siblings of the build context.
type deployRestorePins map[string]deployRestorePin

type deployRestorePin struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func planDeployRestores(ctx context.Context, r Restore, m *manifest.Manifest, stored *deploySourceReservation) (deployRestorePins, error) {
	sources := make(map[string]string)
	if r.Postgres != "" {
		if m.PostgresVersion() == "" {
			return nil, errors.New("the manifest declares no database to restore into")
		}
		sources["postgres"] = r.Postgres
	}
	volumes := m.DataVolumes()
	for name, path := range r.Volumes {
		if !slices.Contains(volumes, name) {
			return nil, fmt.Errorf("no volume named %q in the manifest", name)
		}
		sources["volume-"+name] = path
	}
	if stored != nil && len(stored.RestorePins) != len(sources) {
		return nil, errors.New("deploy reservation is missing the approved restore identity; review a new deployment")
	}
	pins := make(deployRestorePins, len(sources))
	for _, role := range sortedKeys(sources) {
		path := sources[role]
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("deploy restore %s needs an absolute file path", role)
		}
		if stored != nil {
			pin, ok := stored.RestorePins[role]
			if !ok || pin.Path != path || pin.Size < 0 || !fullSnapshotID.MatchString(pin.SHA256) {
				return nil, errors.New("deploy restore reservation does not match this request")
			}
			pins[role] = pin
			continue
		}
		pin, err := readDeployRestore(ctx, path, io.Discard, nil)
		if err != nil {
			return nil, fmt.Errorf("inspect deploy restore %s: %w", role, err)
		}
		pins[role] = pin
	}
	return pins, nil
}

// Hash exactly the bytes being copied. Bound reads by the inspected size
// and, when copying, the approved size even if the original keeps growing.
func readDeployRestore(ctx context.Context, path string, dest io.Writer, want *deployRestorePin) (deployRestorePin, error) {
	var pin deployRestorePin
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return pin, err
	}
	defer root.Close()
	name := filepath.Base(path)
	info, err := root.Lstat(name)
	if err != nil {
		return pin, err
	}
	if !info.Mode().IsRegular() {
		return pin, errors.New("deploy restore input must be a regular file")
	}
	if want != nil && info.Size() != want.Size {
		return pin, errors.New("deploy restore size changed")
	}
	f, err := openDeploySourceFile(root, name, info)
	if err != nil {
		return pin, err
	}
	defer f.Close()
	if err := ctx.Err(); err != nil {
		return pin, err
	}
	// An interrupted operation need not finish reading a large dump.
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, dest), io.LimitReader(f, info.Size()+1))
	if err != nil {
		return pin, err
	}
	pin = deployRestorePin{Path: path, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	if n != info.Size() || want != nil && pin.SHA256 != want.SHA256 {
		return pin, errors.New("deploy restore content changed; review deployment again")
	}
	return pin, ctx.Err()
}

func (pins deployRestorePins) capture(ctx context.Context, dir string) error {
	if len(pins) == 0 {
		return nil
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, role := range sortedKeys(pins) {
		pin := pins[role]
		f, err := os.OpenFile(filepath.Join(dir, role), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return err
		}
		_, err = readDeployRestore(ctx, pin.Path, f, &pin)
		if err == nil {
			err = f.Sync()
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("capture deploy restore %s: %w", role, err)
		}
	}
	return syncMigrationDir(dir)
}

// Only paths in the operation's private, atomically published capture may
// reach pg_restore or the volume helper, including on a resumed data step.
func (pins deployRestorePins) inputs(ctx context.Context, dir string) (Restore, error) {
	var r Restore
	for _, role := range sortedKeys(pins) {
		pin := pins[role]
		path := filepath.Join(dir, role)
		if _, err := readDeployRestore(ctx, path, io.Discard, &pin); err != nil {
			return Restore{}, fmt.Errorf("verify captured restore %s: %w", role, err)
		}
		if role == "postgres" {
			r.Postgres = path
			continue
		}
		if r.Volumes == nil {
			r.Volumes = map[string]string{}
		}
		r.Volumes[strings.TrimPrefix(role, "volume-")] = path
	}
	return r, nil
}
