// Package artifactcache records the journals allowed to consume managed uploads.
// The legacy remote-artifacts directory has no ownership records.
package artifactcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	Directory       = "remote-artifacts-v1"
	LegacyDirectory = "remote-artifacts"
	maxRecord       = 1 << 20
)

var objectName = regexp.MustCompile(`^(source|binary|data)-[0-9a-f]{64}$`)

func ValidObject(name string) bool { return objectName.MatchString(name) }

// namedObjects preserves enclosing content identities even when an ancestor
// is a mount alias or is unavailable at recovery time.
func namedObjects(path string) []string {
	var dirs []string
	for p := filepath.Clean(path); p != filepath.Dir(p); p = filepath.Dir(p) {
		if strings.EqualFold(filepath.Base(filepath.Dir(p)), Directory) && ValidObject(strings.ToLower(filepath.Base(p))) {
			dirs = append(dirs, p)
		}
	}
	return dirs
}

// ObjectPaths recognizes both a recorded path and its resolved location.
// An alias to a managed payload must reach the guarded admission path too.
func ObjectPaths(path string) []string {
	if !filepath.IsAbs(path) {
		return nil
	}
	objects := namedObjects(path)
	for current := path; current != filepath.Dir(current); current = filepath.Dir(current) {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for _, p := range namedObjects(resolved) {
				if !slices.Contains(objects, p) {
					objects = append(objects, p)
				}
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return objects
}

// Inputs selects filesystem inputs from the wire contracts which can consume
// target uploads. Other fields may contain arbitrary operator or app text.
func Inputs(kind string, raw json.RawMessage) []string {
	var paths []string
	switch kind {
	case "kernel.exercise":
		var input struct {
			Dir string `json:"dir"`
		}
		if json.Unmarshal(raw, &input) == nil {
			paths = append(paths, input.Dir)
		}
	case "client.bootstrap":
		var input struct {
			BinaryPath string `json:"binary_path"`
			Target     struct {
				IdentityFile   string `json:"identity_file"`
				KnownHostsFile string `json:"known_hosts_file"`
			} `json:"target"`
		}
		if json.Unmarshal(raw, &input) == nil {
			paths = append(paths, input.BinaryPath, input.Target.IdentityFile, input.Target.KnownHostsFile)
		}
	case "host.upgrade":
		var input struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(raw, &input) == nil {
			paths = append(paths, input.Path)
		}
	case "app.deploy", "app.rehearse", "app.move.stage", "app.move.test":
		var input struct {
			Source string `json:"source"`
		}
		if json.Unmarshal(raw, &input) == nil {
			paths = append(paths, input.Source)
		}
		if kind == "app.deploy" {
			var data struct {
				Restore struct {
					Postgres string            `json:"postgres"`
					Volumes  map[string]string `json:"volumes"`
				} `json:"restore"`
			}
			if json.Unmarshal(raw, &data) == nil {
				paths = append(paths, data.Restore.Postgres)
				for _, p := range data.Restore.Volumes {
					paths = append(paths, p)
				}
			}
		}
	}
	var managed []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		// Exercise also accepts relative inputs. Classify them before
		// Admission requires an absolute managed path for the receipt.
		absolute := p
		if !filepath.IsAbs(p) {
			wd, err := os.Getwd()
			if err != nil {
				continue
			}
			absolute = wd + string(filepath.Separator) + p
		}
		if len(ObjectPaths(absolute)) > 0 {
			managed = append(managed, p)
		}
	}
	return managed
}

type Owner struct {
	Path   string `json:"journal"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func Identify(journal string) (Owner, error) {
	abs, err := filepath.Abs(journal)
	if err != nil {
		return Owner{}, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return Owner{}, err
	}
	path := filepath.Join(parent, filepath.Base(abs))
	info, err := os.Lstat(path)
	if err != nil {
		return Owner{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || filepath.Base(path) != "state.db" {
		return Owner{}, errors.New("invalid artifact owner journal")
	}
	return Owner{Path: path, Device: uint64(st.Dev), Inode: uint64(st.Ino)}, nil
}

type Record struct {
	Version  int       `json:"version"`
	Object   string    `json:"object"`
	LastUsed time.Time `json:"last_used"`
	Owners   []Owner   `json:"owners"`
}

func Read(dir string) (Record, error) {
	var r Record
	info, err := os.Lstat(dir)
	if err != nil {
		return r, err
	}
	if !info.IsDir() {
		return r, errors.New("invalid managed object directory")
	}
	f, err := os.OpenFile(filepath.Join(dir, "owners.json"), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return r, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return r, errors.New("invalid artifact ownership file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return r, err
	}
	if len(data) > maxRecord || json.Unmarshal(data, &r) != nil || r.Version != 1 || !strings.EqualFold(r.Object, filepath.Base(dir)) || !ValidObject(r.Object) || r.LastUsed.IsZero() || len(r.Owners) == 0 {
		return r, errors.New("invalid artifact ownership record")
	}
	for _, owner := range r.Owners {
		if !filepath.IsAbs(owner.Path) || filepath.Clean(owner.Path) != owner.Path || filepath.Base(owner.Path) != "state.db" || owner.Inode == 0 {
			return r, errors.New("invalid registered journal")
		}
	}
	return r, nil
}

// Use refreshes the grace period before passing a managed input to a planner.
// A restored checkpoint can resume at the original registered journal path
// with a new inode. Keep both registrations so a missing owner still holds.
func Use(ctx context.Context, journal, path string, recovering bool, now time.Time) error {
	if !filepath.IsAbs(path) {
		return errors.New("use the absolute managed path returned by the upload")
	}
	owner, err := Identify(journal)
	if err != nil {
		return err
	}
	recorded := namedObjects(path)
	for _, dir := range ObjectPaths(path) {
		// A receipt must retain its content identity if a link disappears
		// or changes. Ordinary aliases above the namespace preserve it.
		if !slices.ContainsFunc(recorded, func(p string) bool {
			return strings.EqualFold(filepath.Base(p), filepath.Base(dir))
		}) {
			return errors.New("use the managed path returned by the upload")
		}
		if err := useObject(ctx, dir, owner, recovering, now); err != nil {
			return err
		}
	}
	return nil
}

func useObject(ctx context.Context, dir string, owner Owner, recovering bool, now time.Time) error {
	unlock, err := Lock(ctx, filepath.Dir(dir))
	if err != nil {
		return fmt.Errorf("managed upload unavailable to this journal: %w", err)
	}
	defer unlock()
	r, err := Read(dir)
	if err != nil {
		return fmt.Errorf("managed upload unavailable to this journal: %w", err)
	}
	if !slices.Contains(r.Owners, owner) {
		if !recovering || !slices.ContainsFunc(r.Owners, func(o Owner) bool { return o.Path == owner.Path }) {
			return errors.New("managed upload is unavailable to this journal; upload it again for the selected daemon")
		}
		r.Owners = append(r.Owners, owner)
	}
	return save(dir, r, now)
}

// Register is called under the cache lock after the checksum or source tree
// has been verified. A newly staged object has no preexisting owners.
func Register(dir, name string, owner Owner, existing bool, now time.Time) error {
	r := Record{Version: 1, Object: name}
	if existing {
		old, err := Read(dir)
		if err != nil {
			return err
		}
		r = old
	}
	if !slices.Contains(r.Owners, owner) {
		r.Owners = append(r.Owners, owner)
	}
	return save(dir, r, now)
}

func save(dir string, r Record, now time.Time) error {
	if now.After(r.LastUsed) {
		r.LastUsed = now.UTC()
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(data) > maxRecord {
		return errors.New("artifact owner registry is full")
	}
	f, err := os.CreateTemp(dir, ".owners-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "owners.json")); err != nil {
		return err
	}
	return SyncDir(dir)
}

func SyncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Lock takes the private namespace directory lock shared by publication and
// cleanup. Keeping the lock on the directory avoids stale lockfile deletion.
func Lock(ctx context.Context, dir string) (func(), error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !privateDirectory(info) {
		f.Close()
		return nil, fmt.Errorf("%s must be a private directory", Directory)
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Prepare creates the private namespace before accepting file contents. Sync
// even an existing entry, as another uploader may just have created it.
func Prepare(stateDir string) (string, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		return "", err
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(parent, Directory)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !privateDirectory(info) {
		return "", fmt.Errorf("%s must be a private directory", Directory)
	}
	return dir, SyncDir(parent)
}

func privateDirectory(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode().Perm()&0077 == 0 && (st.Uid == 0 || uint32(os.Geteuid()) == st.Uid)
}
