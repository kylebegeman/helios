package incident

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kylebegeman/helios/internal/state"
)

const (
	evidenceRetention  = 30 * 24 * time.Hour
	captureFailureFile = "capture-failed"
)

// CaptureOpening gives the opening snapshot priority over a concurrent CLI or
// Loom collection. A failure marker contains only the incident's opening time.
func CaptureOpening(ctx context.Context, inc state.Incident, src Sources) error {
	root := filepath.Dir(src.Store.Path())
	e, err := Collect(ctx, inc, src)
	if err == nil {
		err = Save(root, e)
	}
	if err != nil {
		dir := Dir(root, inc.ID)
		return errors.Join(err, updateIncidentFiles(dir, func() error {
			return WriteFile(filepath.Join(dir, captureFailureFile), []byte(inc.OpenedAt.UTC().Format(time.RFC3339Nano)))
		}))
	}
	return nil
}

func OpeningFailed(root string, inc state.Incident) (bool, error) {
	b, err := os.ReadFile(filepath.Join(Dir(root, inc.ID), captureFailureFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return string(b) == inc.OpenedAt.UTC().Format(time.RFC3339Nano), err
}

// Keep creation of an incident directory and its first file atomic with expiry.
func updateIncidentFiles(dir string, fn func() error) error {
	root := filepath.Dir(dir)
	if err := ensureDir(root); err != nil {
		return err
	}
	return withEvidenceLock(root, func() error {
		if err := ensureDir(dir); err != nil {
			return err
		}
		return fn()
	})
}

// Serialize short filesystem updates across the daemon, Loom and CLI. No
// evidence collection or network work takes place under the directory lock.
func withEvidenceLock(dir string, fn func() error) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

// ExpireEvidence removes only old evidence and collection failure markers.
// The Loom delivery marker independently prevents duplicate sends.
func ExpireEvidence(stateDir string, now time.Time) error {
	root := filepath.Join(stateDir, "incidents")
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("the incidents path must be a plain directory for automatic expiry")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var problems []error
	for _, entry := range entries {
		id, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != entry.Name() || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if err := withEvidenceLock(root, func() error {
			for _, name := range []string{EvidenceFile, captureFailureFile} {
				path := filepath.Join(dir, name)
				info, err := os.Lstat(path)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if info.Mode().IsRegular() && !info.ModTime().After(now.Add(-evidenceRetention)) {
					if err := Remove(path); err != nil {
						return err
					}
				}
			}
			// Retain directories with delivery markers or other files.
			err := os.Remove(dir)
			if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}
