package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

// checkVolumeConflicts refuses to put an app on the machine whose data would be
// in a Docker volume that another app names, now or in a revision kept on
// record: the two would write into each other's files, and removing one with
// its data would take the other's. A volume that the app has already is in use
// whether this deploy goes ahead or not. Refusing that one would part nobody
// and hold back every later deploy, so it is what note says instead.
func checkVolumeConflicts(ctx context.Context, store *state.Store, m *manifest.Manifest) (note string, err error) {
	mine := dockerVolumes(m.App, m)
	if store == nil || len(mine) == 0 {
		return "", nil
	}
	had, err := volumesItHas(ctx, store, m.App)
	if err != nil {
		return "", err
	}
	var fresh, inUse []string
	for _, volume := range mine {
		if slices.Contains(had, volume) {
			inUse = append(inUse, volume)
		} else {
			fresh = append(fresh, volume)
		}
	}
	theirs, err := volumesOfOthers(ctx, store, m.App)
	if err != nil {
		if len(fresh) == 0 {
			return fmt.Sprintf("whether another app here names a volume of this one is unknown: %v", err), nil
		}
		return "", err
	}
	if clashes := sharedVolumes(m.App, fresh, theirs); len(clashes) > 0 {
		return "", fmt.Errorf("%s can't keep data in a volume that another app on this machine names: %s; call the volume or the app something else (a new name starts empty)", m.App, strings.Join(clashes, "; "))
	}
	if shared := sharedVolumes(m.App, inUse, theirs); len(shared) > 0 {
		note = "another app here names a volume of this one: " + strings.Join(shared, "; ")
	}
	return note, nil
}

// volumesItHas are the Docker volumes an app has here: its live revision's. A
// data rollback retires that one before another is live, and while none is they
// are those of every revision that was.
func volumesItHas(ctx context.Context, store *state.Store, app string) ([]string, error) {
	revs, err := store.Revisions(ctx, app)
	if err != nil {
		return nil, err
	}
	has := func(rev state.Revision) bool { return rev.Status == state.RevisionActive }
	if !slices.ContainsFunc(revs, has) {
		has = func(rev state.Revision) bool {
			return rev.Status == state.RevisionPrevious || rev.Status == state.RevisionRetired
		}
	}
	var volumes []string
	for _, rev := range revs {
		// One that doesn't parse says nothing of what the app has.
		var m manifest.Manifest
		if has(rev) && json.Unmarshal(rev.Manifest, &m) == nil {
			volumes = append(volumes, dockerVolumes(app, &m)...)
		}
	}
	return volumes, nil
}

// sharedVolumes says which of an app's Docker volumes another app names as
// well, by what each of the two calls it.
func sharedVolumes(app string, mine []string, theirs map[string]string) []string {
	var clashes []string
	for _, volume := range mine {
		if other, shared := theirs[volume]; shared {
			clashes = append(clashes, fmt.Sprintf("its %s and %s's %s are both the Docker volume %s", docker.AppVolume(app, volume), other, docker.AppVolume(other, volume), volume))
		}
	}
	return clashes
}

// dockerVolumes are the Docker volumes an app's manifest names: its declared
// ones, its object store's and its database's.
func dockerVolumes(app string, m *manifest.Manifest) []string {
	names := m.DataVolumes()
	if m.PostgresVersion() != "" {
		names = append(names, postgresWorkload)
	}
	for i, name := range names {
		names[i] = docker.VolumeName(app, name)
	}
	return names
}

// volumesOfOthers maps every Docker volume that a recorded revision of another
// app names to that app. A volume is called after its app and itself, joined
// by a hyphen that either may hold, so its name alone doesn't say whose it is.
func volumesOfOthers(ctx context.Context, store *state.Store, app string) (map[string]string, error) {
	revs, err := revisionsOfOthers(ctx, store, app)
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, rev := range revs {
		var m manifest.Manifest
		if err := json.Unmarshal(rev.Manifest, &m); err != nil {
			err = fmt.Errorf("revision %s of %s: its manifest doesn't parse, so which volumes are its own is unknown: %w", rev.ID, rev.App, err)
			if rev.Status != state.RevisionActive {
				err = fmt.Errorf("%w; helios remove %s without --data forgets that revision and keeps the app's volumes and secrets for its next deploy", err, rev.App)
			}
			return nil, err
		}
		for _, volume := range dockerVolumes(rev.App, &m) {
			if _, named := owners[volume]; !named {
				owners[volume] = rev.App
			}
		}
	}
	return owners, nil
}

// revisionsOfOthers are the recorded revisions of every app here but one, by
// app.
func revisionsOfOthers(ctx context.Context, store *state.Store, app string) ([]state.Revision, error) {
	apps, err := store.AppNames(ctx)
	if err != nil {
		return nil, err
	}
	var out []state.Revision
	for _, other := range apps {
		if other == app {
			continue
		}
		revs, err := store.Revisions(ctx, other)
		if err != nil {
			return nil, err
		}
		out = append(out, revs...)
	}
	return out, nil
}
