package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/restic"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// RestoreKind brings an app's data back from its bucket onto this
// machine, before the app is deployed here: the real thing, for a new
// machine or after a loss. The app's volumes and database must be empty.
const RestoreKind = "app.restore"

// RestoreDef is the Definition for RestoreKind.
type RestoreDef struct {
	Store    *state.Store
	Secrets  *secrets.Store
	StateDir string
}

// RestoreInput says which app and which snapshot; empty means the latest.
type RestoreInput struct {
	App      string `json:"app"`
	Snapshot string `json:"snapshot,omitempty"`
}

// Kind implements kernel.Definition.
func (RestoreDef) Kind() string { return RestoreKind }

// restoring is one restore being planned: what its steps share, and each
// step as a method.
type restoring struct {
	r             RestoreDef
	app           string
	asked         string // the snapshot asked for: an id, or latest
	staging       string
	run           *backupRun
	originalStore *secrets.Store  // release rollback reads history from its live store
	checkpoint    *state.Revision // exact release boundary, with its separate pinned secret store
	move          *Handoff
	snapshot      *restic.Snapshot
}

// Plan implements kernel.Definition.
func (r RestoreDef) Plan(ctx context.Context, raw json.RawMessage) (*kernel.Plan, error) {
	var in RestoreInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("restore input: %w", err)
	}
	if in.App == "" {
		return nil, errors.New("which app?")
	}
	if in.App == manifest.ReservedApp {
		return nil, errors.New("recover the machine with helios recover <source-machine> --snapshot <machine-snapshot> --identity-file <protected-file>; use --rehearsal to test privately")
	}
	if !manifest.ValidApp(in.App) {
		return nil, fmt.Errorf("%q is not a valid app name", in.App)
	}
	if err := checkReleaseStoreAccess(ctx, r.Store, in.App); err != nil {
		return nil, err
	}
	if err := CheckMigrationAccess(r.Store.Path(), in.App); err != nil {
		return nil, err
	}
	if in.Snapshot == "" {
		in.Snapshot = "latest"
	} else if in.Snapshot != "latest" && !appRestorePrefix.MatchString(in.Snapshot) {
		return nil, errors.New("restore needs latest or a snapshot ID or prefix of 1 to 64 lowercase hexadecimal characters")
	}
	if rev, err := r.Store.RevisionWithStatus(ctx, in.App, state.RevisionActive); err != nil {
		return nil, err
	} else if rev != nil {
		revs, err := r.Store.Revisions(ctx, in.App)
		if err != nil {
			return nil, err
		}
		if !backupsNeedSecrets(revs) {
			return nil, fmt.Errorf("%[1]s is deployed on this machine, and a restore is for one that doesn't run it. helios remove %[1]s --data makes way for one; helios drill %[1]s tests the backup and changes nothing", in.App)
		}
		return nil, fmt.Errorf("%[1]s is deployed on this machine, and a restore is for one that doesn't run it. Removing it with its data makes way, but takes the sealed secrets along, and this backup can't be restored without them. So carry them over: helios move secrets %[1]s --to $(helios secret recipient) > %[1]s.age, then helios remove %[1]s --data, then helios move secrets %[1]s --accept < %[1]s.age within ten minutes of the first, then helios restore %[1]s. Run helios backup helios before all that for a safety copy, which is recovered only onto a machine without apps. A snapshot from before helios 0.7.30 is refused even so, because the removal forgets the revision it is checked against. helios drill %[1]s tests the backup and changes nothing", in.App)
	}
	x := &restoring{r: r, app: in.App, asked: in.Snapshot, staging: filepath.Join(r.StateDir, "restore", in.App),
		run: &backupRun{store: r.Store, app: in.App, kind: state.BackupRunRestore}}
	// Recovery must use the same snapshot as fetch, even if a newer backup
	// appeared while the daemon was down, so every step after it reads the
	// one fetch pinned, and adopts the backup run again.
	plan := &kernel.Plan{Target: in.App, Recovery: kernel.Resume, Steps: []kernel.Step{
		x.fetchStep(),
		x.pinned(x.volumesStep()),
		x.pinned(x.databaseStep()),
		x.pinned(x.doneStep()),
	}}
	return guardReleaseRestoreSteps(plan, r.Store), nil
}

// id is the snapshot the restore reads: the one fetch found, or the one
// asked for.
func (x *restoring) id() string {
	if x.snapshot != nil {
		return x.snapshot.ID
	}
	return x.asked
}

type restoreManifest struct {
	*manifest.Manifest
	names        []string
	proof        *appBackupProvenance
	manifestHash string
}

// Read the staged inputs again on every step. A successful fetch is not proof
// that the destination still holds the same values after a restart or rotation.
func (x *restoring) readManifest() (*restoreManifest, error) {
	path := filepath.Join(x.staging, "manifest.json")
	if err := recoveryPlainFile(path); err != nil {
		return nil, fmt.Errorf("the fetched manifest is unavailable: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m manifest.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("snapshot manifest: %w", err)
	}
	if m.App != x.app {
		return nil, fmt.Errorf("snapshot belongs to %s, not %s", m.App, x.app)
	}
	if x.move != nil && manifestDigest(&m) != x.move.ManifestDigest {
		return nil, errors.New("snapshot manifest differs from the captured source revision")
	}
	result := &restoreManifest{Manifest: &m, names: snapshotSecretNames(&m), manifestHash: backupManifestHash(data)}
	if x.checkpoint != nil && manifestDigest(&m) != manifestDigestFromRaw(x.checkpoint.Manifest) {
		return nil, errors.New("checkpoint manifest does not match the requested rollback revision")
	}
	result.proof, err = readSnapshotSecretProof(x.staging, &m, data)
	if err != nil {
		return nil, err
	}
	p := result.proof
	if len(result.names) == 0 && p != nil && p.SecretMAC != "" {
		return nil, errors.New("snapshot key evidence conflicts with a manifest without secret dependencies")
	}
	if x.move != nil {
		if len(result.names) != 0 && (p == nil || p.SecretMAC == "") {
			return nil, errors.New("snapshot cannot verify the original secrets for this move's source revision")
		}
		if p != nil && p.Revision != x.move.Revision {
			return nil, errors.New("snapshot secret proof belongs to another source revision")
		}
	}
	if x.checkpoint != nil && p != nil && validateAppBackupProvenance(*x.checkpoint, *p) != nil {
		return nil, errors.New("snapshot secret proof differs from the checkpoint revision")
	}
	return result, nil
}

func (m *restoreManifest) verifiedValues(store *secrets.Store, current map[string]string) (map[string]string, error) {
	values, err := restoreSecretValues(m.Manifest, current)
	if err != nil {
		return nil, err
	}
	if err := requireRestoreSecretValues(values, m.Manifest); err != nil {
		return nil, err
	}
	if m.proof != nil && m.proof.SecretMAC != "" {
		if err := m.proof.verify(store, m.names, values); err != nil {
			return nil, err
		}
	}
	return values, nil
}

func (x *restoring) inputs(ctx context.Context) (*manifest.Manifest, map[string]string, error) {
	m, err := x.readManifest()
	if err != nil {
		return nil, nil, err
	}
	current, _, err := x.r.Secrets.LoadCurrent(x.app)
	if err != nil {
		return nil, nil, err
	}
	values := current
	if x.checkpoint != nil {
		// The isolated store is a copy of the exact historical revision.
		// Use its actual service inputs, including past derived values.
		err = requireRestoreSecretValues(values, m.Manifest)
		if err == nil && m.proof != nil && m.proof.SecretMAC != "" {
			err = m.proof.verify(x.r.Secrets, m.names, values)
		}
	} else {
		values, err = m.verifiedValues(x.r.Secrets, current)
	}
	if err == nil && len(m.names) > 0 && (m.proof == nil || m.proof.SecretMAC == "") {
		history := localRestoreHistory{db: x.r.Store, sealed: x.r.Secrets, checkpoint: x.checkpoint}
		if x.checkpoint != nil {
			if x.snapshot == nil || x.asked != x.snapshot.ID || x.originalStore == nil {
				return nil, nil, errors.New("cannot verify the original checkpoint snapshot")
			}
			history.sealed = x.originalStore
		}
		err = history.verify(ctx, x.snapshot, m, values)
	}
	return m.Manifest, values, err
}

func (x *restoring) manifest(ctx context.Context) (*manifest.Manifest, error) {
	m, _, err := x.inputs(ctx)
	return m, err
}

// pinned wraps a step after fetch: it adopts the backup run and reads the
// snapshot fetch pinned before doing anything.
func (x *restoring) pinned(step kernel.Step) kernel.Step {
	apply := step.Apply
	step.Apply = func(ctx context.Context, out io.Writer) error {
		if err := x.run.begin(ctx); err != nil {
			return err
		}
		// A direct secret edit takes this app's shared data lock. Keep the
		// checked values stable through the last write performed by this step.
		unlock, err := lockAppData(ctx, x.r.Store.Path(), x.app, true)
		if err != nil {
			return x.run.fail(err)
		}
		defer unlock()
		x.snapshot, err = readRestoreSnapshot(x.staging, kernel.OperationID(ctx))
		if err != nil {
			return x.run.fail(err)
		}
		if x.asked != "" && x.asked != "latest" && !strings.HasPrefix(x.snapshot.ID, x.asked) {
			return x.run.fail(errors.New("the pinned snapshot does not match the requested restore"))
		}
		if err := apply(ctx, out); err != nil {
			return x.run.fail(err)
		}
		return nil
	}
	return step
}

func (x *restoring) fetchStep() kernel.Step {
	return kernel.Step{
		Name: "fetch", Change: fmt.Sprintf("fetch snapshot %s's manifest and database dump from the app's bucket", x.asked),
		Apply: func(ctx context.Context, out io.Writer) error {
			if err := x.run.begin(ctx); err != nil {
				return err
			}
			e, err := docker.Connect(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			defer e.Close()
			rs, _, err := openRepo(x.r.Secrets, e, x.app, x.app, nil)
			if err != nil {
				return x.run.fail(err)
			}
			// A checkpoint rollback already resolved its exact ID. All other
			// selections must resolve in this app's inventory before even
			// replacing staging. Every restore reads the same immutable ID.
			if x.snapshot == nil {
				if x.asked == "latest" {
					x.snapshot, err = rs.Latest(ctx, x.app)
				} else {
					var snaps []restic.Snapshot
					snaps, err = rs.Snapshots(ctx, x.app)
					if err == nil {
						x.snapshot, err = findSnapshotPrefix(snaps, x.asked)
					}
				}
				if errors.Is(err, restic.ErrNoRepository) {
					return x.run.fail(fmt.Errorf("no backups of %s in the storage this machine is set up with", x.app))
				}
				if err != nil {
					return x.run.fail(err)
				}
			}
			if !fullSnapshotID.MatchString(x.snapshot.ID) {
				return x.run.fail(errors.New("the repository returned an invalid snapshot ID"))
			}
			if err := resetDir(x.staging); err != nil {
				return x.run.fail(err)
			}
			id := x.id()
			if _, err := rs.Restore(ctx, id, x.app, []string{restic.DirMount(x.staging, false)}, restic.DataRoot+"/manifest.json", restic.DataRoot+"/"+appBackupProvenanceFile, restic.DataRoot+"/postgres.dump", restic.DataRoot+"/"+initSnapshotDir); err != nil {
				return x.run.fail(err)
			}
			mf, err := x.manifest(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			if err := writeRestoreSnapshot(x.staging, x.snapshot, kernel.OperationID(ctx)); err != nil {
				return x.run.fail(err)
			}
			when := ""
			if !x.snapshot.Time.IsZero() {
				when = " from " + x.snapshot.Time.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(out, "snapshot %s%s: %s\n", short(id), when, describeData(mf))
			return nil
		},
	}
}

func (x *restoring) volumesStep() kernel.Step {
	return kernel.Step{
		Name: "volumes", Change: "restore the volumes the snapshot holds into empty volumes",
		Apply: func(ctx context.Context, out io.Writer) error {
			mf, err := x.manifest(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			if len(mf.DataVolumes()) == 0 {
				fmt.Fprintln(out, "no volumes")
				return nil
			}
			e, err := docker.Connect(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			defer e.Close()
			var mounts, includes []string
			for _, v := range mf.DataVolumes() {
				vol := docker.VolumeName(x.app, v)
				if err := e.EnsureVolume(ctx, vol); err != nil {
					return x.run.fail(err)
				}
				empty, err := e.VolumeEmpty(ctx, vol)
				if err != nil {
					return x.run.fail(err)
				}
				if !empty {
					return x.run.fail(fmt.Errorf("volume %s already has files; a restore is for an empty volume", v))
				}
			}
			for _, v := range mf.BackedUpVolumes() {
				mounts = append(mounts, restic.VolumeMount(docker.VolumeName(x.app, v), v, false))
				includes = append(includes, restic.VolumePath(v))
			}
			if len(mounts) > 0 {
				rs, _, err := openRepo(x.r.Secrets, e, x.app, x.app, nil)
				if err != nil {
					return x.run.fail(err)
				}
				if err := x.checkVolumesSpace(ctx, e, rs, mf.BackedUpVolumes(), out); err != nil {
					return x.run.fail(err)
				}
				sum, err := rs.Restore(ctx, x.id(), x.app, mounts, includes...)
				if err != nil {
					return x.run.fail(err)
				}
				fmt.Fprintf(out, "%d volume(s) restored: %d files, %s\n", len(mounts), sum.FilesRestored, HumanBytes(sum.BytesRestored))
			}
			createdEmpty(out, mf)
			return nil
		},
	}
}

// createdEmpty says which volumes a restore made without restoring
// anything into them, because the app's backups leave them out.
func createdEmpty(out io.Writer, m *manifest.Manifest) {
	for _, v := range m.VolumesOutOfBackups() {
		fmt.Fprintf(out, "volume %s created empty: backup: false leaves it out of backups\n", v)
	}
}

// createdEmptyNote names the volumes a restore created empty, for its
// record; with none, it is empty.
func createdEmptyNote(m *manifest.Manifest) string {
	var note string
	for _, v := range m.VolumesOutOfBackups() {
		note += "; volume " + v + " created empty"
	}
	return note
}

// checkVolumesSpace refuses a restore of the snapshot's volumes that can't
// fit on the disk under them, and otherwise says what that disk keeps
// free. Only a drill fails closed: a restore whose room can't be checked
// goes ahead, as it did before there was a check. The volumes must exist.
func (x *restoring) checkVolumesSpace(ctx context.Context, e *docker.Engine, r restoreSizer, volumes []string, out io.Writer) error {
	if len(volumes) == 0 {
		return nil
	}
	err := x.volumesFit(ctx, e, r, volumes, out)
	var space *SpaceError
	if errors.As(err, &space) {
		return fmt.Errorf("snapshot %s: %w; free space on this machine and try again", short(x.id()), err)
	}
	if err != nil {
		fmt.Fprintf(out, "restoring without a space check: %v\n", err)
	}
	return nil
}

// volumesFit is checkVolumesSpace's check, as a SpaceError when the
// snapshot's volumes can't fit.
func (x *restoring) volumesFit(ctx context.Context, e *docker.Engine, r restoreSizer, volumes []string, out io.Writer) error {
	need, err := x.volumesNeed(ctx, r)
	if err != nil {
		return err
	}
	var paths []string
	for _, v := range volumes {
		dir, err := e.VolumeMountpoint(ctx, docker.VolumeName(x.app, v))
		if err != nil {
			return fmt.Errorf("finding volume %s: %w", v, err)
		}
		paths = append(paths, dir)
	}
	if err := checkRestoreSpace(paths, need, 0); err != nil {
		return err
	}
	if left := spaceLeft(paths[0], need); left != "" {
		fmt.Fprintln(out, left)
	}
	return nil
}

// volumesNeed is how many bytes restoring the snapshot's volumes writes:
// the whole snapshot, less what fetch already staged from it. It counts
// no blocks for the files, so a refusal is a restore that certainly can't
// fit.
func (x *restoring) volumesNeed(ctx context.Context, r restoreSizer) (int64, error) {
	s := x.snapshot
	if s == nil {
		s = &restic.Snapshot{ID: x.id()}
	}
	size, err := snapshotSize(ctx, r, s, x.app)
	if err != nil {
		return 0, err
	}
	total := size.Bytes
	var staged int64
	err = filepath.WalkDir(x.staging, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() || path == filepath.Join(x.staging, "restore-snapshot.json") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		staged += info.Size()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measuring the staged snapshot: %w", err)
	}
	return max(total-staged, 0), nil
}

func (x *restoring) databaseStep() kernel.Step {
	return kernel.Step{
		Name: "database", Change: "start the app's database and load the dump, when the snapshot holds one",
		Apply: func(ctx context.Context, out io.Writer) error {
			mf, values, err := x.inputs(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			if mf.PostgresVersion() == "" {
				fmt.Fprintln(out, "no database")
				return nil
			}
			dump := filepath.Join(x.staging, "postgres.dump")
			if _, err := os.Stat(dump); err != nil {
				return x.run.fail(errors.New("the snapshot holds no postgres.dump"))
			}
			e, err := docker.Connect(ctx)
			if err != nil {
				return x.run.fail(err)
			}
			defer e.Close()
			if err := e.EnsureNetwork(ctx, docker.AppNetwork(x.app)); err != nil {
				return x.run.fail(err)
			}
			initDir, err := restoreInit(x.staging, x.r.StateDir, x.app)
			if err != nil {
				return x.run.fail(err)
			}
			if keepsOwners(mf) && initDir == "" {
				return x.run.fail(errors.New("the snapshot holds no database init scripts"))
			}
			if err := startPostgres(ctx, e, mf, values, initDir, dump, out); err != nil {
				return x.run.fail(err)
			}
			return nil
		},
	}
}

func (x *restoring) doneStep() kernel.Step {
	return kernel.Step{
		Name: "done", Change: "record the restore; the app is ready to deploy",
		Apply: func(ctx context.Context, out io.Writer) error {
			mf, err := x.manifest(ctx)
			if err != nil {
				return err
			}
			result := state.BackupRun{Detail: "data restored" + createdEmptyNote(mf) + "; deploy the app to run it"}
			if x.snapshot != nil {
				result.Snapshot, result.SnapshotAt = x.snapshot.ShortID, x.snapshot.Time
			} else {
				result.Snapshot = short(x.asked)
			}
			if err := x.run.done(ctx, result); err != nil {
				return err
			}
			if err := os.RemoveAll(x.staging); err != nil {
				fmt.Fprintf(out, "the staged snapshot at %s stays: %v\n", x.staging, err)
			}
			fmt.Fprintf(out, "%s's data is on this machine; deploy it with helios deploy <its source directory>\n", x.app)
			return nil
		},
	}
}

type restoreSnapshotPin struct {
	restic.Snapshot
	Operation string `json:"restore_operation,omitempty"`
}

func writeRestoreSnapshot(staging string, snapshot *restic.Snapshot, operation string) error {
	return writeRecoveryJSON(filepath.Join(staging, "restore-snapshot.json"), restoreSnapshotPin{*snapshot, operation})
}

func readRestoreSnapshot(staging, operation string) (*restic.Snapshot, error) {
	pin, err := loadRestoreSnapshotPin(staging)
	if err != nil {
		return nil, err
	}
	if pin.Operation != "" && pin.Operation != operation {
		return nil, errors.New("the staged snapshot belongs to another restore operation")
	}
	return &pin.Snapshot, nil
}

func loadRestoreSnapshotPin(staging string) (*restoreSnapshotPin, error) {
	data, err := os.ReadFile(filepath.Join(staging, "restore-snapshot.json"))
	if err != nil {
		return nil, fmt.Errorf("restore snapshot identity is missing; fetch the snapshot again: %w", err)
	}
	var pin restoreSnapshotPin
	if err := json.Unmarshal(data, &pin); err != nil {
		return nil, err
	}
	if !fullSnapshotID.MatchString(pin.ID) {
		return nil, errors.New("restore needs a full pinned snapshot identity; fetch the snapshot again")
	}
	return &pin, nil
}

// describeData says what an app keeps, for a restore's first line.
func describeData(m *manifest.Manifest) string {
	if m.Data == nil {
		return "no data"
	}
	var parts []string
	if v := m.PostgresVersion(); v != "" {
		parts = append(parts, "postgres "+v)
	}
	if n := len(m.DataVolumes()); n == 1 {
		parts = append(parts, "1 volume")
	} else if n > 1 {
		parts = append(parts, fmt.Sprintf("%d volumes", n))
	}
	if len(parts) == 0 {
		return "no data"
	}
	return joinWords(parts)
}

func joinWords(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	default:
		return parts[0] + " and " + parts[1]
	}
}

// initSnapshotDir is where a snapshot keeps the database's first-run
// scripts, which a restore on a new machine runs again before the dump.
const initSnapshotDir = "postgres-init"

// restoreInit puts the first-run scripts a snapshot holds where the
// database mounts them, and returns that directory, or "" without any.
func restoreInit(staging, stateDir, app string) (string, error) {
	from := filepath.Join(staging, initSnapshotDir)
	if !dirExists(from) {
		return "", nil
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return "", err
	}
	dir := InitDir(stateDir, app)
	if err := resetDir(dir); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(from, entry.Name()))
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, entry.Name()), data, 0o644); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// requireRestoreSecrets prevents a restore from silently replacing encryption
// keys or credentials embedded in restored data. App snapshots deliberately
// omit secrets; recover the sealed store from the machine backup first.
func requireRestoreSecrets(store *secrets.Store, m *manifest.Manifest) error {
	values, _, err := store.LoadCurrent(m.App)
	if err != nil {
		return err
	}
	values, err = restoreSecretValues(m, values)
	if err != nil {
		return err
	}
	return requireRestoreSecretValues(values, m)
}

func requireRestoreSecretValues(values map[string]string, m *manifest.Manifest) error {
	var missing []string
	for _, name := range snapshotSecretNames(m) {
		if values[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("restore %s's original secrets from the sealed machine backup before restoring data; missing: %s", m.App, strings.Join(missing, ", "))
	}
	return nil
}
