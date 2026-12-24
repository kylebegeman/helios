package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/edge"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// RemoveKind takes an app off the machine: its routes, containers, images
// and network. Its data stays unless asked for.
const RemoveKind = "app.remove"

// Remove is the Definition for RemoveKind.
type Remove struct {
	Store     *state.Store
	Secrets   *secrets.Store
	Addresses func(ctx context.Context) []string
	// StateDir is helios's state directory; empty means /var/lib/bedrock.
	StateDir string
}

// RemoveInput says which app, and whether its data goes too.
type RemoveInput struct {
	App string `json:"app"`
	// Data also removes the app's volumes, database and sealed secrets.
	// There is no way back from that except a backup. For an app that is
	// no longer on the machine, it removes whatever of it is left.
	Data bool `json:"data,omitempty"`
	// Secrets forgets the app's sealed secrets while its data stays.
	// Without it or Data they stay, so the app can be restored or deployed
	// again with what it had.
	Secrets bool `json:"secrets,omitempty"`
}

// Kind implements kernel.Definition.
func (Remove) Kind() string { return RemoveKind }

// removal is one app being taken off the machine: what its steps share,
// and each step as a method.
type removal struct {
	r        Remove
	in       RemoveInput
	revs     []state.Revision
	m        manifest.Manifest
	stateDir string
	// keepers says which other app still routes a host of this one.
	keepers map[string]hostKeeper
	// secrets says whether the app's sealed secrets go too.
	secrets bool
	volumes []string
	// fate is what becomes of the app's backup bucket.
	fate bucketFate
}

// Plan implements kernel.Definition.
func (r Remove) Plan(ctx context.Context, raw json.RawMessage) (*kernel.Plan, error) {
	var in RemoveInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("remove input: %w", err)
	}
	if in.App == "" {
		return nil, errors.New("which app?")
	}
	revs, err := r.Store.Revisions(ctx, in.App)
	if err != nil {
		return nil, err
	}
	stateDir := r.StateDir
	if stateDir == "" {
		stateDir = defaultStateDir
	}
	if len(revs) == 0 {
		// Removed before, without its data: what it left can still go.
		return r.planLeftovers(ctx, in, stateDir)
	}
	// The active revision's manifest says what the app keeps; failing
	// that, the newest one's. One that doesn't parse would leave records
	// and volumes behind unseen, so it stops the remove instead.
	described := revs[0]
	for _, rev := range revs {
		if rev.Status == state.RevisionActive {
			described = rev
		}
	}
	x := &removal{r: r, in: in, revs: revs, stateDir: stateDir}
	if err := json.Unmarshal(described.Manifest, &x.m); err != nil {
		return nil, fmt.Errorf("revision %s of %s: its manifest doesn't parse: %w", described.ID, in.App, err)
	}
	if len(x.m.ManagedHosts()) > 0 {
		if x.keepers, err = hostKeepers(ctx, r.Store, in.App); err != nil {
			return nil, err
		}
	}
	// With its data gone, the secrets that opened it go too: left behind,
	// they are keys to nothing on this machine that nothing removes.
	x.secrets = in.Secrets || in.Data
	if x.fate, err = r.bucketFate(ctx, in.App); err != nil {
		return nil, err
	}
	plan := &kernel.Plan{Target: in.App, Recovery: kernel.Resume}
	plan.Steps = append(plan.Steps, x.unrouteStep(), x.dnsStep(), x.containersStep())
	if in.Data {
		// A later manifest can drop a volume, and a failed candidate can add
		// one. Every recorded revision remains part of this app's data.
		names := map[string]bool{}
		for _, rev := range revs {
			var stored manifest.Manifest
			if err := json.Unmarshal(rev.Manifest, &stored); err != nil {
				return nil, fmt.Errorf("revision %s of %s: its manifest doesn't parse: %w", rev.ID, in.App, err)
			}
			if stored.App != in.App {
				return nil, fmt.Errorf("revision %s of %s has a manifest for %s; refusing data removal", rev.ID, in.App, stored.App)
			}
			for _, volume := range dockerVolumes(in.App, &stored) {
				names[volume] = true
			}
		}
		theirs, err := volumesOfOthers(ctx, r.Store, in.App)
		if err != nil {
			return nil, err
		}
		if clashes := sharedVolumes(in.App, sortedKeys(names), theirs); len(clashes) > 0 {
			return nil, fmt.Errorf("removing %[1]s's data would take another app's: %[2]s; run helios remove %[1]s first, then helios remove %[1]s --data, which clears what %[1]s left and leaves such a volume to the other app", in.App, strings.Join(clashes, "; "))
		}
		// A database can be left from before the revisions on record. Its
		// volume goes too, unless it is one that another app names.
		if database := docker.VolumeName(in.App, postgresWorkload); theirs[database] == "" {
			names[database] = true
		}
		x.volumes = sortedKeys(names)
		plan.Steps = append(plan.Steps, x.dataStep())
	}
	plan.Steps = append(plan.Steps, x.forgetStep())
	reviewed := removalRevisionIdentity(revs)
	names := make([]string, len(revs))
	for i, rev := range revs {
		names[i] = rev.ID
	}
	slices.Sort(names)
	plan.Steps[0].Change += fmt.Sprintf("; reviewed revisions %s, identity %s", strings.Join(names, ", "), reviewed)
	for i := range plan.Steps {
		apply := plan.Steps[i].Apply
		plan.Steps[i].Apply = func(ctx context.Context, out io.Writer) error {
			current, err := r.Store.Revisions(ctx, in.App)
			if err != nil {
				return err
			}
			if removalRevisionIdentity(current) != reviewed {
				return errors.New("app revision history changed after removal was reviewed; review removal again")
			}
			return apply(ctx, out)
		}
	}
	return plan, nil
}

// Statuses change during removal, so bind immutable revision identity while
// refusing to expand an approved removal to a later deployment of this name.
func removalRevisionIdentity(revs []state.Revision) string {
	identities := make([]string, len(revs))
	for i, rev := range revs {
		identities[i] = fmt.Sprintf("%s:%x", rev.ID, sha256.Sum256(rev.Manifest))
	}
	slices.Sort(identities)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(identities, "\x00"))))
}

func (x *removal) unrouteStep() kernel.Step {
	return kernel.Step{
		Name: "unroute", Change: "take the app's routes off the edge",
		Apply: func(ctx context.Context, out io.Writer) error {
			for _, rev := range x.revs {
				if rev.Status == state.RevisionActive || rev.Status == state.RevisionPrevious {
					if err := x.r.Store.SetRevisionStatus(ctx, x.in.App, rev.ID, state.RevisionRetired); err != nil {
						return err
					}
				}
			}
			cfg, err := edgeConfig(ctx, x.r.Store, x.r.Secrets)
			if err != nil {
				return err
			}
			admin := edge.NewAdmin()
			if admin.Answers(ctx) {
				if err := admin.Load(ctx, cfg); err != nil {
					return err
				}
			}
			fmt.Fprintln(out, "routes removed")
			return nil
		},
	}
}

func (x *removal) dnsStep() kernel.Step {
	return kernel.Step{
		Name: "dns", Change: "remove the DNS records helios keeps for the app" + recordsOf(x.m),
		Note: recordsNote(x.m, x.keepers),
		Apply: func(ctx context.Context, out io.Writer) error {
			managed := x.m.ManagedHosts()
			if len(managed) == 0 {
				fmt.Fprintln(out, "the app keeps no records")
				return nil
			}
			var addrs []string
			if x.r.Addresses != nil {
				addrs = x.r.Addresses(ctx)
			}
			mgr, err := DNSManager(x.r.Secrets, addrs)
			if err != nil {
				fmt.Fprintf(out, "records for %v stay: %v\n", sortedKeys(managed), err)
				return nil
			}
			removed, err := removeUnroutedRecords(ctx, x.r.Store, mgr, x.in.App, sortedKeys(managed), out)
			if err != nil {
				return err
			}
			for _, host := range removed {
				fmt.Fprintf(out, "%s's record removed\n", host)
			}
			return nil
		},
	}
}

func (x *removal) containersStep() kernel.Step {
	return kernel.Step{
		Name: "containers", Change: "stop and remove the app's containers, and its images except any that another app here uses",
		Apply: func(ctx context.Context, out io.Writer) error {
			e, err := docker.Connect(ctx)
			if err != nil {
				return err
			}
			defer e.Close()
			owned, err := e.Owned(ctx)
			if err != nil {
				return err
			}
			for _, c := range owned {
				if c.Labels[docker.LabelApp] == x.in.App {
					if err := x.removeContainer(ctx, e, c, out); err != nil {
						return err
					}
				}
			}
			own, stays, err := imagesOf(ctx, e, x.r.Store, x.in.App)
			if err != nil {
				return err
			}
			for _, img := range own {
				if err := e.RemoveImage(ctx, img.ID); err != nil {
					fmt.Fprintf(out, "image %s stays: %v\n", img.Describe(), err)
				}
			}
			for _, line := range stays {
				fmt.Fprintln(out, line)
			}
			return nil
		},
	}
}

// imagesOf lists the images helios built for an app, and says which of them
// another app here uses: a revision on record has it by ID, tag or digest.
// Docker refuses to remove an image only while a container uses it, and a
// cron workload between runs or a revision kept for rollback has none.
func imagesOf(ctx context.Context, e *docker.Engine, store *state.Store, app string) (own []docker.Image, stays []string, err error) {
	images, err := e.OwnedImages(ctx)
	if err != nil {
		return nil, nil, err
	}
	revs, err := revisionsOfOthers(ctx, store, app)
	if err != nil {
		return nil, nil, err
	}
	users := map[string]string{}
	for _, rev := range revs {
		for _, ref := range rev.Images {
			if users[ref] == "" {
				users[ref] = rev.App
			}
		}
	}
	for _, img := range images {
		if img.Labels[docker.LabelApp] != app {
			continue
		}
		names := imageNames(img)
		if i := slices.IndexFunc(names, func(name string) bool { return users[name] != "" }); i >= 0 {
			stays = append(stays, fmt.Sprintf("image %s stays: %s uses it", img.Describe(), users[names[i]]))
		} else {
			own = append(own, img)
		}
	}
	slices.Sort(stays)
	return own, stays, nil
}

// removeContainer stops and removes one of the app's containers, giving
// its data services a minute to write everything out and a workload the
// grace its manifest asks for.
func (x *removal) removeContainer(ctx context.Context, e *docker.Engine, c docker.Info, out io.Writer) error {
	workload := c.Labels[docker.LabelWorkload]
	if workload == postgresWorkload || workload == objectsWorkload {
		if err := e.Remove(ctx, c.Name, 60*time.Second); err != nil {
			return err
		}
		if !x.in.Data {
			fmt.Fprintf(out, "%s stopped; its volume stays\n", c.Name)
		} else {
			fmt.Fprintf(out, "%s stopped\n", c.Name)
		}
		return nil
	}
	grace := 10 * time.Second
	if w, ok := x.m.Workloads[workload]; ok {
		grace = w.GraceOr(grace)
	}
	if err := e.Remove(ctx, c.Name, grace); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s removed\n", c.Name)
	return nil
}

func (x *removal) dataStep() kernel.Step {
	return kernel.Step{
		Name: "data", Change: "remove the app's volumes, database and object store: " + strings.Join(x.volumes, ", ") + " (no way back except a backup; " + x.fate.afterData() + ")",
		Apply: func(ctx context.Context, out io.Writer) error {
			e, err := docker.Connect(ctx)
			if err != nil {
				return err
			}
			defer e.Close()
			if err := checkVolumeRemoval(ctx, e, x.volumes); err != nil {
				return err
			}
			for _, v := range x.volumes {
				removed, err := e.RemoveVolume(ctx, v)
				if err != nil {
					return err
				}
				if removed {
					fmt.Fprintf(out, "volume %s removed\n", v)
				}
			}
			// The copy of the database's first-run scripts goes too.
			return os.RemoveAll(filepath.Dir(InitDir(x.stateDir, x.in.App)))
		},
	}
}

// withoutSecrets is what a plan says of the sealed secrets it removes: they
// are what the app's backups are checked against before a restore.
const withoutSecrets = "no backup of the app can be restored without them, and only a machine backup made before now, helios backup helios, keeps them"

func (x *removal) forgetStep() kernel.Step {
	change := "remove the app's network and forget it"
	switch {
	case x.secrets && x.m.Preview != nil:
		change += ", and the secrets it was given as a preview"
	case x.secrets:
		change += ", and its sealed secrets (" + withoutSecrets + ")"
	}
	change += x.fate.change(x.in.App)
	return kernel.Step{
		Name: "forget", Change: change,
		Apply: func(ctx context.Context, out io.Writer) error {
			e, err := docker.Connect(ctx)
			if err != nil {
				return err
			}
			defer e.Close()
			if err := edge.Leave(ctx, e, x.in.App); err != nil {
				return err
			}
			if err := e.RemoveNetwork(ctx, docker.AppNetwork(x.in.App)); err != nil {
				return err
			}
			tombstone, err := x.fate.record(ctx, x.r.Store, x.in.App, time.Now().UTC())
			if err != nil {
				return err
			}
			if err := forgetApp(ctx, x.r.Store, x.r.Secrets, x.stateDir, x.in.App, x.secrets, tombstone, out); err != nil {
				return err
			}
			fmt.Fprintf(out, "%s forgotten\n", x.in.App)
			if tombstone != nil {
				fmt.Fprintf(out, "bucket %s is eligible for a deletion check from %s unless helios storage keep %s cancels expiry. %s\n", tombstone.Bucket, tombstone.RemovedAt.Add(BucketExpiry).Local().Format("2006-01-02"), x.in.App, bucketDeletionScope)
			}
			return nil
		},
	}
}

// forgetApp drops what the machine keeps about an app beside its
// containers: its rows, its staging directories, the webhook credentials
// helios made for it and, when asked, its sealed secrets. Its backup runs
// stay, because they say where its data went. A tombstone is recorded in
// the same write that forgets the app, so its bucket starts to expire.
func forgetApp(ctx context.Context, store *state.Store, sec *secrets.Store, stateDir, app string, secretsToo bool, tombstone *state.StorageTombstone, out io.Writer) error {
	// Keep revision rows until every fallible cleanup finishes. Otherwise a
	// retry loses its manifest and falls into a destructive --data purge.
	for _, dir := range []string{"backups", "restore", "drills", "builds", "moves"} {
		if err := os.RemoveAll(filepath.Join(stateDir, dir, app)); err != nil {
			return err
		}
	}
	if sec != nil {
		own, _, err := sec.LoadCurrent(integration.App)
		if err != nil {
			return err
		}
		changes := map[string]*string{}
		for _, name := range integration.WebhookCredentialNames(app) {
			if _, ok := own[name]; ok {
				changes[name] = nil
			}
		}
		if len(changes) > 0 {
			if _, err := sec.SetAll(integration.App, changes); err != nil {
				return err
			}
			fmt.Fprintln(out, "the webhook secret and deploy key made for it are gone")
		}
		if secretsToo {
			if err := sec.RemoveApp(app); err != nil {
				return err
			}
			fmt.Fprintf(out, "%s's secrets forgotten\n", app)
		}
	}
	if err := forgetDeploySourceReservations(stateDir, app); err != nil {
		return err
	}
	if err := forgetMigration(store.Path(), app); err != nil {
		return err
	}
	if err := forgetBackupPause(store.Path(), app); err != nil {
		return err
	}
	if tombstone != nil {
		return store.RemoveAppLeavingTombstone(ctx, app, tombstone.Bucket, tombstone.Account, tombstone.RemovedAt)
	}
	return store.RemoveApp(ctx, app)
}

// recordsOf names the hosts whose records helios keeps for the app, and when
// one of them is left alone.
func recordsOf(m manifest.Manifest) string {
	managed := m.ManagedHosts()
	if len(managed) == 0 {
		return " (none)"
	}
	return ": " + strings.Join(sortedKeys(managed), ", ") + "; one stays if another app here routes its host, or if it no longer points at this machine"
}

// recordsNote says which of those records stay, because another app here
// routes the host now. It is a note and not the change: a neighbour can come
// or go while a removal waits to be resumed, and the step looks again.
func recordsNote(m manifest.Manifest, keepers map[string]hostKeeper) string {
	var staying []string
	for _, host := range sortedKeys(m.ManagedHosts()) {
		if keeper, ok := keepers[host]; ok {
			staying = append(staying, fmt.Sprintf("%s stays, %s still routes it", host, keeper.app))
		}
	}
	return strings.Join(staying, "; ")
}
