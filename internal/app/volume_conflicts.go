package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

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
	apps, err := store.AppNames(ctx)
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, other := range apps {
		if other == app {
			continue
		}
		revs, err := store.Revisions(ctx, other)
		if err != nil {
			return nil, err
		}
		for _, rev := range revs {
			var m manifest.Manifest
			if err := json.Unmarshal(rev.Manifest, &m); err != nil {
				return nil, fmt.Errorf("revision %s of %s: its manifest doesn't parse, so which volumes are its own is unknown: %w", rev.ID, other, err)
			}
			for _, volume := range dockerVolumes(other, &m) {
				if _, named := owners[volume]; !named {
					owners[volume] = other
				}
			}
		}
	}
	return owners, nil
}
