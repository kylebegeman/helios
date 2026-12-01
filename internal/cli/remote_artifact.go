package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"time"

	"github.com/spf13/cobra"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/gitdeploy"
	"github.com/kylebegeman/helios/internal/remote"
	"github.com/kylebegeman/helios/internal/secrets"
)

func snapshotSource(ctx context.Context, source string) (*os.File, string, error) {
	dir, err := filepath.Abs(source)
	if err != nil {
		return nil, "", err
	}
	files, err := sourceFiles(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp("", "bedrock-source-*.tar.gz")
	if err != nil {
		return nil, "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if err = writeTree(&artifactLimitWriter{Writer: f, Remaining: gitdeploy.MaxSource}, dir, files); err != nil {
		return nil, "", err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, "", err
	}
	sum := sha256.New()
	if _, err = io.Copy(sum, io.LimitReader(f, gitdeploy.MaxSource+1)); err != nil {
		return nil, "", err
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, "", err
	}
	if size > gitdeploy.MaxSource {
		return nil, "", errors.New("source archive exceeds 2 GiB")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, "", err
	}
	ok = true
	return f, hex.EncodeToString(sum.Sum(nil)), nil
}
func snapshotFile(path string) (*os.File, string, error) { return snapshotBoundedFile(path, 512<<20) }

func snapshotBoundedFile(path string, max int64) (*os.File, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(f, max+1))
	if err != nil || n > max {
		f.Close()
		if err == nil {
			err = errors.New("artifact exceeds size limit")
		}
		return nil, "", err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, "", err
	}
	return f, hex.EncodeToString(sum.Sum(nil)), nil
}
func (a *app) targetStateArgs() []string {
	if a.remoteStateFlags != nil {
		return append([]string{}, a.remoteStateFlags...)
	}
	var args []string
	if a.stateDir != defaultStateDir() {
		args = append(args, "--state-dir="+a.stateDir)
	}
	if a.socket != "" && a.socket != "/run/bedrock/bedrock.sock" {
		args = append(args, "--socket="+a.socket)
	}
	return args
}
func (a *app) uploadArtifact(ctx context.Context, t remote.Target, f *os.File, hash, kind string) (string, error) {
	args := append(a.targetStateArgs(), "_remote-artifact", "--sha256="+hash, "--kind="+kind)
	var out bytes.Buffer
	if err := targetTransport().Run(ctx, t, args, f, &boundedBuffer{Buffer: &out, Max: 1 << 20}, a.stderr); err != nil {
		return "", fmt.Errorf("upload to target: %w", err)
	}
	path := strings.TrimSpace(out.String())
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\n\r\x00") {
		return "", errors.New("target returned invalid artifact path")
	}
	return path, nil
}

var artifactHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

func newRemoteArtifact(a *app) *cobra.Command {
	var hash, kind string
	cmd := &cobra.Command{Use: "_remote-artifact", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if !artifactHash.MatchString(hash) {
			return errors.New("invalid artifact SHA-256")
		}
		if kind != "source" && kind != "binary" && kind != "data" {
			return errors.New("artifact kind must be source, binary or data")
		}
		path, err := a.receiveArtifact(cmd.Context(), os.Stdin, hash, kind)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(a.stdout, path)
		return err
	}}
	cmd.Flags().StringVar(&hash, "sha256", "", "expected artifact hash")
	cmd.Flags().StringVar(&kind, "kind", "", "source, binary or data")
	return cmd
}

// Stage each upload privately. Publish the payload and its fsynced ownership
// record together. A cache hit is verified before extending its registration.
func (a *app) receiveArtifact(ctx context.Context, input io.Reader, hash, kind string) (string, error) {
	root, err := artifactcache.Prepare(a.stateDir)
	if err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(root, ".upload-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	max := gitdeploy.MaxSource
	if kind == "binary" {
		max = 512 << 20
	}
	payload := filepath.Join(stage, "payload")
	f, err := os.OpenFile(payload, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(input, max+1))
	if err != nil {
		return "", err
	}
	if n > max {
		return "", errors.New("artifact exceeds size limit")
	}
	if hex.EncodeToString(sum.Sum(nil)) != hash {
		return "", errors.New("artifact checksum mismatch")
	}
	component := "payload"
	if kind == "source" {
		component = "source"
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		tree := filepath.Join(stage, component)
		if err := os.Mkdir(tree, 0755); err != nil {
			return "", err
		}
		if err := gitdeploy.Extract(f, tree); err != nil {
			return "", err
		}
		if err := os.Remove(payload); err != nil {
			return "", err
		}
	} else {
		if kind == "binary" {
			if err := f.Chmod(0755); err != nil {
				return "", err
			}
		}
		if err := f.Sync(); err != nil {
			return "", err
		}
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	journal, err := a.artifactJournal(ctx)
	if err != nil {
		return "", err
	}
	owner, err := artifactcache.Identify(journal)
	if err != nil {
		return "", err
	}
	if err := api.PrepareOperationLock(owner.Path); err != nil {
		return "", err
	}
	unlock, err := artifactcache.Lock(ctx, root)
	if err != nil {
		return "", err
	}
	defer unlock()
	name := kind + "-" + hash
	dir := filepath.Join(root, name)
	path := filepath.Join(dir, component)
	switch info, err := os.Lstat(dir); {
	case err == nil:
		if !info.IsDir() {
			return "", errors.New("invalid cached artifact directory")
		}
		if err := verifyCachedUpload(path, stage, kind, hash, max); err != nil {
			return "", err
		}
		if err := artifactcache.Register(dir, name, owner, true, time.Now()); err != nil {
			return "", err
		}
	case errors.Is(err, fs.ErrNotExist):
		if kind == "source" {
			if err := syncArtifactSource(ctx, filepath.Join(stage, component)); err != nil {
				return "", err
			}
		}
		if err := artifactcache.Register(stage, name, owner, false, time.Now()); err != nil {
			return "", err
		}
		if err := os.Rename(stage, dir); err != nil {
			return "", err
		}
	default:
		return "", err
	}
	if err := artifactcache.SyncDir(root); err != nil {
		return "", err
	}
	return path, nil
}

// Flush the private extracted tree before publishing its owner record.
// WalkDir skips symlink targets. Sync directories after their children.
func syncArtifactSource(ctx context.Context, tree string) error {
	var dirs []string
	err := filepath.WalkDir(tree, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if entry.Type().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			return errors.Join(f.Sync(), f.Close())
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, dir := range slices.Backward(dirs) {
		if err := artifactcache.SyncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func verifyCachedUpload(path, stage, kind, hash string, max int64) error {
	if kind == "source" {
		expected, err := artifactTreeDigest(filepath.Join(stage, "source"))
		if err != nil {
			return err
		}
		actual, err := artifactTreeDigest(path)
		if err != nil {
			return err
		}
		if actual != expected {
			return errors.New("cached source changed; repair the cached artifact before retrying")
		}
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("cached artifact is not a regular file")
	}
	f, actual, err := snapshotBoundedFile(path, max)
	if err != nil {
		return err
	}
	f.Close()
	if actual != hash {
		return errors.New("cached artifact checksum changed; repair the cached artifact before retrying")
	}
	return nil
}

type artifactLimitWriter struct {
	io.Writer
	Remaining int64
}

func (w *artifactLimitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.Remaining {
		return 0, errors.New("source archive exceeds size limit")
	}
	n, err := w.Writer.Write(p)
	w.Remaining -= int64(n)
	return n, err
}

func openRecoveryIdentityFile(path string) (*os.File, error) {
	return secrets.OpenIdentityFile(path)
}

// Extraction normalizes timestamps and non-executable permissions. Compare
// paths, types, executable modes, links and bytes when adopting cached source.
func artifactTreeDigest(dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("cached source root must be a plain directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	var total int64
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dir {
			return nil
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		record := struct {
			Name       string
			Kind       string
			Executable bool
			Content    string
		}{Name: filepath.ToSlash(name), Executable: info.Mode().Perm()&0o111 != 0}
		switch {
		case info.IsDir():
			record.Kind = "directory"
			record.Executable = false
		case info.Mode()&os.ModeSymlink != 0:
			record.Kind = "symlink"
			record.Content, err = os.Readlink(path)
			if err != nil {
				return err
			}
		case info.Mode().IsRegular():
			record.Kind = "file"
			f, err := root.Open(name)
			if err != nil {
				return err
			}
			hash := sha256.New()
			n, copyErr := io.Copy(hash, io.LimitReader(f, gitdeploy.MaxSource-total+1))
			f.Close()
			if copyErr != nil {
				return copyErr
			}
			total += n
			if total > gitdeploy.MaxSource {
				return errors.New("cached source exceeds size limit")
			}
			record.Content = hex.EncodeToString(hash.Sum(nil))
		default:
			return errors.New("cached source contains an unsupported file type")
		}
		return enc.Encode(record)
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
