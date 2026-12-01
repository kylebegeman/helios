// Package artifactgc inventories target uploads and reclaims managed objects
// while their registered journals are locked against operation and recovery.
package artifactgc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/artifactrefs"
)

const Grace = 7 * 24 * time.Hour
const LegacyPolicy = "Legacy cache objects are retained indefinitely and are never selected for cleanup."
const retiredPrefix = ".pruning-"

type Object struct {
	Name     string     `json:"name"`
	Bytes    int64      `json:"bytes"`
	LastUsed *time.Time `json:"last_used,omitempty"`
	Action   string     `json:"action"`
	Reasons  []string   `json:"reasons"`
}

func (o *Object) hold(why string) {
	o.Action = "keep"
	if !slices.Contains(o.Reasons, why) {
		o.Reasons = append(o.Reasons, why)
	}
}

type Report struct {
	LegacyPolicy  string    `json:"legacy_policy"`
	LegacyBytes   int64     `json:"legacy_bytes"`
	ManagedBytes  int64     `json:"managed_namespace_bytes"`
	EligibleBytes int64     `json:"eligible_bytes"`
	RemovedBytes  int64     `json:"removed_bytes"`
	Objects       []*Object `json:"objects"`
}

// fileBytes counts file and link lengths. WalkDir starts with Lstat and
// never follows links, including an unexpected symlink at the top level.
func fileBytes(ctx context.Context, path string) (int64, error) {
	var n int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n += info.Size()
		}
		return nil
	})
	return n, err
}

type inventory struct {
	report  Report
	objects map[string]*Object // content names survive alternate cache mountpoints
	owners  map[artifactcache.Owner][]*Object
}

func Inspect(ctx context.Context, stateDir, checkpoints string, now time.Time, apply bool) (*Report, error) {
	in := inventory{report: Report{LegacyPolicy: LegacyPolicy, Objects: []*Object{}}, objects: map[string]*Object{}, owners: map[artifactcache.Owner][]*Object{}}
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return &in.report, nil
	}
	if err != nil {
		return nil, err
	}
	in.report.LegacyBytes, err = fileBytes(ctx, filepath.Join(parent, artifactcache.LegacyDirectory))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	root := filepath.Join(parent, artifactcache.Directory)
	unlock, err := artifactcache.Lock(ctx, root)
	if errors.Is(err, fs.ErrNotExist) {
		return &in.report, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := in.readObjects(ctx, root, now); err != nil {
		return nil, err
	}
	// No wait while holding the cache lock: busy and inaccessible owners
	// hold only the objects registered to them. Keep successful locks until
	// the last removal so a new receipt cannot appear after inspection.
	visit := func(path, reason string) error {
		// Admission requires the content name in the recorded path. This
		// survives a vanished mount, while routinely pruned Git checkouts
		// and other unrelated missing paths can be ignored.
		for _, p := range artifactcache.ObjectPaths(path) {
			if o := in.objects[strings.ToLower(filepath.Base(p))]; o != nil {
				o.hold(reason)
			}
		}
		return nil
	}
	for owner, objects := range in.owners {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, reason := inspectOwner(ctx, owner, now.Add(-Grace), visit)
		if release != nil {
			defer release()
		}
		if reason != "" {
			for _, o := range objects {
				o.hold(reason + ": " + owner.Path)
			}
		}
	}
	if len(in.objects) > 0 {
		if err := artifactrefs.Checkpoints(ctx, checkpoints, visit); err != nil {
			for _, o := range in.objects {
				o.hold("upgrade checkpoints unavailable or unreadable")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, o := range in.report.Objects {
		if o.Action == "keep" {
			slices.Sort(o.Reasons)
			continue
		}
		in.report.EligibleBytes += o.Bytes
		if len(o.Reasons) == 0 {
			o.Reasons = []string{"unreferenced and past seven-day grace period"}
		}
	}
	if apply {
		if err := in.remove(ctx, root); err != nil {
			return &in.report, err
		}
	}
	return &in.report, nil
}

func inspectOwner(ctx context.Context, owner artifactcache.Owner, since time.Time, visit func(string, string) error) (release func(), reason string) {
	release, err := api.TryInspectOperations(owner.Path)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, "registered journal is busy"
	}
	if err != nil {
		return nil, "registered journal lock unavailable"
	}
	current, err := artifactcache.Identify(owner.Path)
	if err != nil {
		return release, "registered journal unavailable"
	}
	if current != owner {
		return release, "registered journal replaced"
	}
	if err := artifactrefs.Journal(ctx, owner.Path, since, visit); err != nil {
		return release, "journal or recovery records unreadable"
	}
	return release, ""
}

func (in *inventory) readObjects(ctx context.Context, root string, now time.Time) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(root, e.Name())
		n, err := fileBytes(ctx, path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(e.Name(), ".upload-") {
				continue
			}
			return err
		}
		o := &Object{Name: e.Name(), Bytes: n, Action: "would remove"}
		in.report.ManagedBytes += n
		in.report.Objects = append(in.report.Objects, o)
		if name, ok := strings.CutPrefix(e.Name(), retiredPrefix); ok && artifactcache.ValidObject(name) && e.IsDir() {
			o.Reasons = []string{"finish interrupted removal from the private cleanup directory"}
			continue
		}
		if !artifactcache.ValidObject(e.Name()) || !e.IsDir() {
			o.hold("unmanaged or temporary entry")
			continue
		}
		record, err := artifactcache.Read(path)
		if err != nil {
			o.hold("missing or unreadable ownership record")
			continue
		}
		o.LastUsed = &record.LastUsed
		if now.Sub(record.LastUsed) < Grace {
			o.hold("within seven days of last upload or use")
		}
		in.objects[e.Name()] = o
		for _, owner := range record.Owners {
			in.owners[owner] = append(in.owners[owner], o)
		}
	}
	return nil
}

// Withdraw the public name in one rename before recursive removal. If cleanup
// stops mid-delete, another upload can publish a complete object at that name.
func (in *inventory) remove(ctx context.Context, root string) error {
	d, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer d.Close()
	for _, o := range in.report.Objects {
		if o.Action == "keep" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := o.Name
		if !strings.HasPrefix(name, retiredPrefix) {
			retired := retiredPrefix + name
			if _, err := d.Lstat(retired); !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("cleanup destination in use for %s", name)
			}
			if err := d.Rename(name, retired); err != nil {
				return err
			}
			if err := artifactcache.SyncDir(root); err != nil {
				return err
			}
			name = retired
		}
		if err := d.RemoveAll(name); err != nil {
			return err
		}
		if err := artifactcache.SyncDir(root); err != nil {
			return err
		}
		o.Action = "removed"
		in.report.RemovedBytes += o.Bytes
	}
	return nil
}
