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
	// Uses lists what helios itself reaches at hosts that apps here can serve.
	// The daemon's registry sets it, because some of it is known only there. It
	// returns what it could read, and why it couldn't read the rest.
	Uses func() ([]HostUse, error)
	// with are the apps that go in the same run, this one among them, when
	// there are several.
	with map[string]bool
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
	stateDir string
	// hosts are the ones whose records helios keeps for the app, in any of
	// its revisions on record.
	hosts []string
	// managed are the ones of them that the live revision has helios keep.
	managed map[string]manifest.DNSMode
	// handedOver are the live hosts whose records it kept until their routes
	// lost their dns:.
	handedOver []string
	// unread names the revisions whose hosts can't be told, because their
	// manifests don't parse.
	unread []string
	// preview says whether every revision was a preview's.
	preview bool
	// keepers says which other app still routes a host of this one.
	keepers map[string]hostKeeper
	// missed says what others lose with the app's routes: apps that share a
	// host with it, and helios itself.
	missed string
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
	x := &removal{r: r, in: in, revs: revs, stateDir: stateDir}
	// Every revision on record is part of the app. A later manifest can drop a
	// host or a volume, and a candidate that failed can have added one. Which
	// of them is active says nothing here: the first step changes that, and
	// the plan has to come out the same when the rest is resumed.
	volumes := map[string]bool{}
	previews := 0
	var active *manifest.Manifest
	for _, rev := range revs {
		var m manifest.Manifest
		if err := json.Unmarshal(rev.Manifest, &m); err != nil {
			// Its data must not be left behind unseen, nor what runs now be
			// guessed at. A damaged manifest from the app's past is no reason
			// to keep the app: the plan says what can't be told from it.
			if in.Data || rev.Status == state.RevisionActive {
				return nil, fmt.Errorf("revision %s of %s: its manifest doesn't parse: %w", rev.ID, in.App, err)
			}
			x.unread = append(x.unread, rev.ID)
			continue
		}
		if in.Data && m.App != in.App {
			return nil, fmt.Errorf("revision %s of %s has a manifest for %s; refusing data removal", rev.ID, in.App, m.App)
		}
		if rev.Status == state.RevisionActive {
			active = &m
		}
		for _, volume := range dockerVolumes(in.App, &m) {
			volumes[volume] = true
		}
		if m.Preview != nil {
			previews++
		}
	}
	// Others can only miss what the edge does for the app now, and that is
	// nothing once the first step is done.
	if active != nil {
		others, err := neighboursOf(ctx, r.Store, in.App, r.with)
		if err != nil {
			return nil, err
		}
		x.missed = originPullNote(in.App, active, others)
		// The fenced source of a move answers nobody here: its containers are
		// stopped, and another machine serves its hosts. A record that can't be
		// read doesn't say so.
		move, _ := readMigration(r.Store.Path(), in.App)
		if move == nil || move.Role != "source" {
			asked, err := r.signIn(ctx, in.App, active, others, move != nil && move.Phase != "cutover")
			if err != nil {
				return nil, err
			}
			x.missed = notes(x.missed, asked, r.usesNote(ctx, in.App, active, others))
		}
	}
	live, err := liveRevision(ctx, r.Store, in.App, revs)
	if err != nil {
		return nil, err
	}
	x.sortHosts(live)
	x.preview = previews > 0 && previews+len(x.unread) == len(revs)
	if len(x.hosts) > 0 {
		if x.keepers, err = hostKeepers(ctx, r.Store, in.App, r.with); err != nil {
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
		theirs, err := volumesOfOthers(ctx, r.Store, in.App)
		if err != nil {
			return nil, err
		}
		if clashes := sharedVolumes(in.App, sortedKeys(volumes), theirs); len(clashes) > 0 {
			return nil, fmt.Errorf("removing %[1]s's data would take another app's: %[2]s; run helios remove %[1]s first, then helios remove %[1]s --data, which clears what %[1]s left and leaves such a volume to the other app", in.App, strings.Join(clashes, "; "))
		}
		// A database can be left from before the revisions on record. Its
		// volume goes too, unless it is one that another app names.
		if database := docker.VolumeName(in.App, postgresWorkload); theirs[database] == "" {
			volumes[database] = true
		}
		x.volumes = sortedKeys(volumes)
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

// liveRevision is the one an app runs, or ran until the first step of its
// removal took it off: the app's row goes on naming it until the app is
// forgotten. One that the row names and that failed was switched back.
func liveRevision(ctx context.Context, store *state.Store, app string, revs []state.Revision) (*state.Revision, error) {
	if i := slices.IndexFunc(revs, func(rev state.Revision) bool { return rev.Status == state.RevisionActive }); i >= 0 {
		return &revs[i], nil
	}
	apps, err := store.Apps(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range apps {
		for i := range revs {
			if a.Name == app && revs[i].ID == a.ActiveRevision && revs[i].Status != state.RevisionFailed {
				return &revs[i], nil
			}
		}
	}
	return nil, nil
}

// sortHosts tells the hosts whose records go with the app from the ones it
// handed over. Of the revisions before the live one only their age says when
// they were live, because the first step makes their statuses the same.
func (x *removal) sortHosts(live *state.Revision) {
	if live == nil {
		x.hosts, _ = keptHosts(x.revs)
		return
	}
	order := append([]state.Revision{*live}, slices.DeleteFunc(slices.Clone(x.revs), func(rev state.Revision) bool { return rev.ID == live.ID })...)
	x.hosts, x.handedOver = keptHosts(order)
	var m manifest.Manifest
	_ = json.Unmarshal(live.Manifest, &m)
	x.managed = m.ManagedHosts()
	x.handedOver = slices.DeleteFunc(x.handedOver, func(host string) bool { return !slices.Contains(m.Hosts(), host) })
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
		Name: "unroute", Change: "take the app's routes off the edge", Note: x.missed,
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
			return unrouteEdge(ctx, edge.NewAdmin(), x.in.App, cfg, out)
		},
	}
}

// unrouteEdge gives the edge the configuration that is left without an app, and
// says what became of it. An edge that doesn't answer takes none, and would come
// back with the one it last took, so what it starts with is replaced instead.
func unrouteEdge(ctx context.Context, admin edgeAdmin, app string, cfg []byte, out io.Writer) error {
	if !admin.Answers(ctx) {
		switch _, err := os.Stat(edgeBoot); {
		case errors.Is(err, os.ErrNotExist):
			fmt.Fprintln(out, "the edge doesn't answer, and it has no configuration to start with that could route the app")
			return nil
		case err != nil:
			return fmt.Errorf("the edge doesn't answer, and what it starts with can't be read: %w", err)
		}
		if err := edge.WriteBoot(edgeBoot, cfg); err != nil {
			return fmt.Errorf("the edge doesn't answer, and would start with %s's routes again: %w", app, err)
		}
		// It can have come back while that was written, with what was there.
		if !admin.Answers(ctx) {
			fmt.Fprintf(out, "the edge doesn't answer, so it took nothing; it starts without %[1]s's routes from now on, and one that still runs drops them when helios next loads it, at a deploy, a removal or a start of the daemon\n", app)
			return nil
		}
	}
	if err := admin.Load(ctx, cfg); err != nil {
		return err
	}
	fmt.Fprintln(out, "routes removed")
	return nil
}

func (x *removal) dnsStep() kernel.Step {
	return kernel.Step{
		Name: "dns", Change: "remove the DNS records helios keeps for the app" + recordsOf(x.hosts),
		Note: x.recordsNote(),
		Apply: func(ctx context.Context, out io.Writer) error {
			if theirs := x.handedOverNote(); theirs != "" {
				fmt.Fprintln(out, theirs)
			}
			if len(x.hosts) == 0 {
				if len(x.handedOver) == 0 {
					fmt.Fprintln(out, "the app keeps no records")
				}
				return nil
			}
			var addrs []string
			if x.r.Addresses != nil {
				addrs = x.r.Addresses(ctx)
			}
			mgr, err := DNSManager(x.r.Secrets, addrs)
			if err != nil {
				fmt.Fprintf(out, "records for %v stay: %v\n", x.hosts, err)
				return nil
			}
			// A neighbour can have come or gone since the plan was made.
			keepers, err := hostKeepers(ctx, x.r.Store, x.in.App, x.r.with)
			if err != nil {
				return err
			}
			remove := func(hosts []string) error {
				removed, err := removeUnroutedRecords(ctx, mgr, x.in.App, hosts, keepers, out)
				for _, host := range removed {
					fmt.Fprintf(out, "%s's record removed\n", host)
				}
				return err
			}
			if err := remove(sortedKeys(x.managed)); err != nil {
				if ctx.Err() != nil {
					return err
				}
				return fmt.Errorf("%w; run the removal again once that works (helios integration set cloudflare takes another token), or after helios integration remove cloudflare, which leaves the records as they are", err)
			}
			// The app wasn't reached by the others. An earlier revision asked for
			// them, or one that failed, so they are worth a try and no more.
			for _, host := range x.hosts {
				if x.managed[host].Managed() {
					continue
				}
				if err := remove([]string{host}); err != nil {
					if ctx.Err() != nil {
						return err
					}
					fmt.Fprintf(out, "%s's record stays: %v\n", host, err)
				}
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
			own, stays, err := imagesOf(ctx, e, x.r.Store, x.in.App, x.r.with)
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
// cron workload between runs or a revision kept for rollback has none. An image
// whose last user is going in the same run goes with the next collection.
func imagesOf(ctx context.Context, e *docker.Engine, store *state.Store, app string, going map[string]bool) (own []docker.Image, stays []string, err error) {
	images, err := e.OwnedImages(ctx)
	if err != nil {
		return nil, nil, err
	}
	revs, err := revisionsOfOthers(ctx, store, app)
	if err != nil {
		return nil, nil, err
	}
	// Of several users, one that stays is the one to name.
	last := func(rev state.Revision) int {
		if going[rev.App] {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(revs, func(a, b state.Revision) int { return last(a) - last(b) })
	for _, img := range images {
		if img.Labels[docker.LabelApp] != app {
			continue
		}
		names := imageNames(img)
		user := slices.IndexFunc(revs, func(rev state.Revision) bool {
			for _, ref := range rev.Images {
				if slices.Contains(names, ref) {
					return true
				}
			}
			return false
		})
		switch {
		case user < 0:
			own = append(own, img)
		case going[revs[user].App]:
			stays = append(stays, fmt.Sprintf("image %s is left to the nightly collection: %s, which this run removes too, uses it", img.Describe(), revs[user].App))
		default:
			stays = append(stays, fmt.Sprintf("image %s stays: %s uses it", img.Describe(), revs[user].App))
		}
	}
	slices.Sort(stays)
	return own, stays, nil
}

// removeContainer stops and removes one of the app's containers, giving
// its data services a minute to write everything out and a workload the
// grace its own revision's manifest asks for.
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
	if i := slices.IndexFunc(x.revs, func(rev state.Revision) bool { return rev.ID == c.Labels[docker.LabelRevision] }); i >= 0 {
		grace = graceOf(&x.revs[i], workload)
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
// are what the app's backups are checked against before a restore. A machine
// backup has them too, but only for a machine that is recovered from it.
const withoutSecrets = "no backup of the app can be restored without them: to restore one on this machine, carry them over first as helios restore --help shows; a machine backup, helios backup helios, keeps them for a machine without apps"

func (x *removal) forgetStep() kernel.Step {
	change := "remove the app's network and forget it"
	switch {
	case x.secrets && x.preview:
		change += ", and the secrets it was given as a preview"
	case x.secrets && backupsNeedSecrets(x.revs):
		change += ", and its sealed secrets (" + withoutSecrets + ")"
	case x.secrets:
		change += ", and its sealed secrets"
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
func recordsOf(hosts []string) string {
	if len(hosts) == 0 {
		return " (none)"
	}
	return ": " + strings.Join(hosts, ", ") + "; one stays if another app here routes its host or a name that leads to it, or if it no longer points at this machine"
}

// recordsNote says which of those records stay, because another app here
// routes the host now, or all of them, because this machine can't change them.
// It is a note and not the change: that can be another way round by the time an
// interrupted removal is resumed, and the step looks again.
func (x *removal) recordsNote() string {
	rest := x.handedOverNote()
	if len(x.unread) > 0 {
		rest = notes(rest, fmt.Sprintf("the manifest of revision %s doesn't parse, so a record that no other revision asked for stays", strings.Join(x.unread, ", ")))
	}
	if len(x.hosts) > 0 && x.r.Secrets != nil {
		if _, err := integration.LoadCloudflare(x.r.Secrets); err != nil {
			return notes(fmt.Sprintf("every record stays: %v", err), rest)
		}
	}
	_, staying := recordsStaying(x.hosts, x.keepers)
	return notes(staying, rest)
}

// handedOverNote says of the records that were handed over whose they are.
func (x *removal) handedOverNote() string {
	note := ""
	for _, host := range x.handedOver {
		note = notes(note, fmt.Sprintf("%s's record stays: %s routes it without dns:, so it is yours to look after", host, x.in.App))
	}
	return note
}
