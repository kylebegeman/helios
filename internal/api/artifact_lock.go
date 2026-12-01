package api

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// PrepareOperationLock makes the same lock used by local and daemon runs
// available for read-only inspection, even before the first operation.
func PrepareOperationLock(statePath string) error {
	path := operationLockPath(statePath)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid operations lock")
	}
	return nil
}

// TryInspectOperations takes a shared lock without waiting for a running
// operation or creating state in an unavailable journal directory.
func TryInspectOperations(statePath string) (func(), error) {
	f, err := os.OpenFile(operationLockPath(statePath), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("invalid operations lock")
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
