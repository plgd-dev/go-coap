//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

const (
	supportsProcessFileLock = true
	supportsDirectorySync   = true
)

// chmodStoreLock is a package variable, so tests that replace it must not run
// in parallel.
var chmodStoreLock = (*os.File).Chmod

func withFileLock(path string, action func() error) (err error) {
	file, err := openFileNoFollow(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open OSCORE store lock: %w", err)
	}
	return withLockedFile(file, action)
}

func withFileLockAt(root *os.Root, path string, action func() error) (err error) {
	if root == nil {
		return withFileLock(path, action)
	}
	var file *os.File
	var openErr error
	for range 10 {
		file, openErr = openFileAtRoot(root, path, os.O_CREATE|os.O_RDWR, 0o600)
		if openErr == nil {
			break
		}
		if !errors.Is(openErr, os.ErrNotExist) {
			break
		}
		runtime.Gosched()
	}
	if openErr != nil {
		return fmt.Errorf("open rooted OSCORE store lock: %w", openErr)
	}
	return withLockedFile(file, action)
}

func withLockedFile(file *os.File, action func() error) (err error) {
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close OSCORE store lock: %w", closeErr)
		}
	}()
	if chmodErr := chmodStoreLock(file, 0o600); chmodErr != nil {
		return fmt.Errorf("secure OSCORE store lock: %w", chmodErr)
	}
	if checkErr := validateStoreLock(file); checkErr != nil {
		return fmt.Errorf("secure OSCORE store lock: %w", checkErr)
	}
	if lockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); lockErr != nil {
		return fmt.Errorf("lock OSCORE store: %w", lockErr)
	}
	defer func() {
		if unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err == nil && unlockErr != nil {
			err = fmt.Errorf("unlock OSCORE store: %w", unlockErr)
		}
	}()
	return action()
}

// validateStoreLock checks that no other user can open the lock file: a
// read-only descriptor is enough to hold the lock. The mode is read back, as a
// file system such as vfat takes it from the mount options and reports success
// for a chmod that changes nothing. A file that fails the check is accepted
// when its directory denies search access to group and others.
//
// The state files need no check of their own: they are used only with the lock
// held, and the same mount options apply to them.
func validateStoreLock(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine owner of %q", file.Name())
	}
	err = checkPrivateStoreLock(file.Name(), stat.Uid, info.Mode(), currentEUID())
	if err == nil {
		return nil
	}
	// Only the store directory counts, not its ancestors: a second mount of the
	// file system may make it reachable without passing through them.
	// #nosec G703 -- the file was opened in the validated store directory.
	dirInfo, dirErr := os.Stat(filepath.Dir(file.Name()))
	if dirErr != nil {
		return dirErr
	}
	if dirInfo.Mode().Perm()&0o011 == 0 {
		return nil
	}
	return err
}

// checkPrivateStoreLock is the rule for a lock file in a directory that other
// users can enter.
func checkPrivateStoreLock(path string, uid uint32, mode os.FileMode, euid uint32) error {
	if uid != euid && uid != 0 {
		return fmt.Errorf("file %q is not owned by the current user or root", path)
	}
	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("file %q has mode %#o, so other users can open it; "+
			"mount a file system that ignores chmod with a private mask, such as umask=0077", path, mode.Perm())
	}
	return nil
}

func syncDirectory(path string) error {
	// #nosec G703 -- path is the configured store directory used for durability sync.
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open OSCORE store directory for sync: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync OSCORE store directory: %w", err)
	}
	return nil
}
