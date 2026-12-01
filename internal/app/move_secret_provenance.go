package app

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

func finalMoveRestore(d Deploy, h Handoff) *restoring {
	dir := d.StateDir
	if dir == "" {
		dir = filepath.Dir(d.Store.Path())
	}
	return &restoring{r: RestoreDef{Store: d.Store, Secrets: d.Secrets, StateDir: dir}, app: h.App,
		asked: h.Snapshot, move: &h, staging: filepath.Join(dir, "moves", h.App, "restore"),
		run: &backupRun{store: d.Store, app: h.App, kind: state.BackupRunRestore}}
}

// A later cutover is a separate operation. It consumes only the staging for
// this handoff's exact final snapshot and the target revision's sealed pin.
func (x *restoring) moveManifest() (*restoreManifest, error) {
	pin, err := loadRestoreSnapshotPin(x.staging)
	if err != nil {
		return nil, err
	}
	if pin.ID != x.move.Snapshot {
		return nil, errors.New("staged snapshot differs from the move handoff")
	}
	return x.readManifest()
}

func (m *restoreManifest) verifyPinnedValues(store *secrets.Store, current map[string]string) error {
	values, err := m.verifiedValues(store, current)
	if err != nil {
		return err
	}
	if !maps.Equal(current, values) {
		return errors.New("staged revision lacks the original derived values; stage again with the original secrets")
	}
	return nil
}

func (x *restoring) verifyMoveRuntime(values map[string]string) error {
	m, err := x.moveManifest()
	if err != nil {
		return err
	}
	return m.verifyPinnedValues(x.r.Secrets, values)
}

// Pin only an immutable version whose values have been compared with the
// source. Store.Update holds the lock while verified literals and derivations
// are filled in, so a concurrent edit cannot slip into the candidate's pin.
func (x *restoring) pinMoveSecrets(ctx context.Context, r *rollout) error {
	m, err := x.moveManifest()
	if err != nil {
		return err
	}
	rev, err := r.store.GetRevision(ctx, r.m.App, r.revision)
	if err != nil {
		return err
	}
	if rev.SecretsVersion != 0 {
		values, err := r.d.Secrets.Load(rev.App, rev.SecretsVersion)
		if err != nil {
			return err
		}
		return m.verifyPinnedValues(r.d.Secrets, values)
	}
	version, err := r.d.Secrets.Update(r.m.App, func(current map[string]string) (map[string]*string, error) {
		values, err := m.verifiedValues(r.d.Secrets, current)
		if err != nil {
			return nil, err
		}
		changes := map[string]*string{}
		for name, value := range values {
			if old, ok := current[name]; !ok || old != value {
				changes[name] = new(value)
			}
		}
		return changes, nil
	})
	if err != nil {
		return err
	}
	rev.SecretsVersion = version
	return r.store.SaveRevision(ctx, *rev)
}

// Rehearsal must check the source pin before the normal drill restores into
// scratch volumes. Fetch only private metadata and discard it after pinning.
func pinMoveTestSecrets(ctx context.Context, r *rollout, h Handoff, workspace string) error {
	if err := os.MkdirAll(workspace, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(workspace, ".snapshot-secrets-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	e, err := r.connect(ctx)
	if err != nil {
		return err
	}
	repo, _, err := openRepo(r.d.Secrets, e, h.App, h.App, nil)
	if err != nil {
		return err
	}
	if _, err := repo.Restore(ctx, h.Snapshot, h.App, []string{restic.DirMount(dir, false)},
		restic.DataRoot+"/manifest.json", restic.DataRoot+"/"+appBackupProvenanceFile); err != nil {
		return err
	}
	if err := writeRestoreSnapshot(dir, &restic.Snapshot{ID: h.Snapshot}, kernel.OperationID(ctx)); err != nil {
		return err
	}
	x := &restoring{app: h.App, staging: dir, move: &h}
	return x.pinMoveSecrets(ctx, r)
}

func moveDataServices(r *rollout, x *restoring) kernel.Step {
	return kernel.Step{Name: "data", Change: "start restored data services with the verified target revision's secrets", Apply: func(ctx context.Context, out io.Writer) error {
		_, values, _, err := r.pin(ctx)
		if err != nil {
			return err
		}
		if err := x.verifyMoveRuntime(values); err != nil {
			return err
		}
		e, err := r.connect(ctx)
		if err != nil {
			return err
		}
		if r.m.PostgresVersion() != "" {
			initDir, err := prepareInit(r.m, r.from.source, r.stateDir)
			if err != nil {
				return err
			}
			if err := startPostgres(ctx, e, r.m, values, initDir, "", out); err != nil {
				return err
			}
		}
		if r.m.HasObjects() {
			return objectsServiceFor(r.m, values).start(ctx, e, out)
		}
		return nil
	}}
}
