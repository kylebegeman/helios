package artifactrefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// matchingFiles inspects only the fixed directory levels in a record layout.
// filepath.Glob hides directory read errors, which would turn an unreadable
// reservation into permission to delete its inputs. Never traverse symlinks.
func matchingFiles(ctx context.Context, root *os.Root, pattern string, visit func(string) error) error {
	var walk func(string, []string) error
	walk = func(dir string, parts []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := parts[0]
		if !strings.Contains(part, "*") {
			next := filepath.Join(dir, part)
			info, err := root.Lstat(next)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("%s must be a plain directory", next)
			}
			return walk(next, parts[1:])
		}
		f, err := root.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			entries, err := f.ReadDir(64)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				match, err := filepath.Match(part, entry.Name())
				if err != nil {
					return err
				}
				if !match {
					continue
				}
				name := filepath.Join(dir, entry.Name())
				if len(parts) > 1 {
					if entry.Type().IsRegular() {
						continue
					}
					if !entry.IsDir() {
						return fmt.Errorf("%s must be a plain directory", name)
					}
					if err := walk(name, parts[1:]); err != nil {
						return err
					}
					continue
				}
				if !entry.Type().IsRegular() {
					return fmt.Errorf("%s must be a plain file", name)
				}
				if err := visit(name); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	return walk(".", strings.Split(pattern, "/"))
}

// A reservation can include several 1 MiB manifests, expanded as indented
// JSON. Refuse an oversized or special file without blocking on it.
func readRecord(root *os.Root, name string) ([]byte, error) {
	const maxSize = 16 << 20
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSize {
		return nil, errors.New("invalid or oversized recovery reservation")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err == nil && int64(len(data)) != info.Size() {
		return nil, errors.New("recovery reservation changed during inspection")
	}
	return data, err
}
