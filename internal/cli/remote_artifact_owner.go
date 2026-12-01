package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/state"
)

// artifactJournal resolves the consumer on the target before publishing an
// upload. A responding older daemon may use a different state directory.
func (a *app) artifactJournal(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.socket != "" {
		entry, err := os.Stat(a.socket)
		if err == nil {
			client := api.Dial(a.socket)
			defer client.Close()
			probe, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			journal, err := client.ArtifactJournal(probe)
			if err == nil {
				return journal, nil
			}
			// A stopped daemon may leave its Unix socket behind. The normal
			// runner falls back locally; a replacement daemon must still
			// check its own registration before accepting the later run.
			if entry.Mode()&os.ModeSocket == 0 || (!errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist)) {
				return "", fmt.Errorf("cannot identify the artifact journal of the daemon at %s: %w", a.socket, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("checking daemon socket %s: %w", a.socket, err)
		}
	}
	if err := os.MkdirAll(a.stateDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(a.stateDir, "state.db")
	// Only initialize a file we created. A pre-existing journal may belong
	// to an older installation and uploading must never migrate it.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err == nil {
		if err := file.Close(); err != nil {
			return "", err
		}
		store, err := state.Open(path)
		if err != nil {
			return "", err
		}
		if err := store.Close(); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	owner, err := artifactcache.Identify(path)
	return owner.Path, err
}
