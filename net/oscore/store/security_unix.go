//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func validateStoreDirectoryPath(path string, allowedSymlinks []string) error {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("make OSCORE store directory absolute: %w", err)
	}
	current := string(filepath.Separator)
	rest := strings.TrimPrefix(absolute, current)
	for _, component := range strings.Split(rest, current) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		// #nosec G703 -- current is a cleaned prefix of the caller-selected store root.
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lstat OSCORE store directory component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if isAllowedStoreSymlink(current, allowedSymlinks) {
				if err := validateStoreSymlinkTarget(current); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("OSCORE store directory component %q is a symlink", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("OSCORE store path component %q is not a directory", current)
		}
	}
	return nil
}

func isAllowedStoreSymlink(path string, allowedSymlinks []string) bool {
	cleaned := filepath.Clean(path)
	for _, allowed := range allowedSymlinks {
		if cleaned == allowed {
			return true
		}
	}
	return isAllowedUnixSystemSymlink(cleaned)
}

func isAllowedUnixSystemSymlink(path string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	switch filepath.Clean(path) {
	case "/var", "/tmp":
		return true
	default:
		return false
	}
}

func validateStoreSymlinkTarget(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve allowed OSCORE store symlink %q: %w", path, err)
	}
	// #nosec G703 -- EvalSymlinks resolves the caller-approved symlink before stat.
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("stat allowed OSCORE store symlink target %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("allowed OSCORE store symlink target %q is not a directory", resolved)
	}
	if err := validateTrustedStoreDirectoryChain(resolved); err != nil {
		return fmt.Errorf("validate allowed OSCORE store symlink target: %w", err)
	}
	return nil
}

// validateTrustedStoreDirectoryChain checks every component of resolved, a
// path returned by EvalSymlinks, including resolved itself, with
// validateTrustedStoreDirectory.
func validateTrustedStoreDirectoryChain(resolved string) error {
	current := string(filepath.Separator)
	for _, component := range strings.Split(strings.TrimPrefix(resolved, current), current) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		// #nosec G703 -- current is a cleaned component of a resolved store path.
		if err := validateTrustedStoreDirectory(current); err != nil {
			return fmt.Errorf("validate OSCORE store directory component %q: %w", current, err)
		}
	}
	return nil
}

func validateTrustedStoreDirectory(path string) error {
	// Lstat rather than Stat: path comes from EvalSymlinks, so a symlink here
	// means the component was swapped after resolution. This only detects a
	// swap that happened before the check; it cannot prevent one afterwards.
	// #nosec G703 -- path is a component of a path resolved by EvalSymlinks.
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q became a symlink after resolution", path)
	}
	uid, err := directoryOwner(path, info)
	if err != nil {
		return err
	}
	return checkTrustedDirectory(path, uid, info.Mode(), currentEUID())
}

// validateStoreDirectory checks the store directory path after it has been
// created. Every ancestor of the resolved path must be trusted, and the store
// directory itself must be private to the current user.
func validateStoreDirectory(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if err = validateTrustedStoreDirectoryChain(filepath.Dir(resolved)); err != nil {
		return err
	}
	// #nosec G703 -- resolved is the caller-selected store root without symlinks.
	info, err := os.Lstat(resolved)
	if err != nil {
		return err
	}
	return checkPrivateStoreDirectoryInfo(resolved, info)
}

// validateOpenedStoreDirectory checks the owner and mode of the directory the
// guard holds open, so a directory swapped in after validateStoreDirectory and
// before os.OpenRoot is rejected.
func validateOpenedStoreDirectory(guard storeDirectoryGuard, path string) error {
	rooted, ok := guard.(*unixStoreDirectoryGuard)
	if !ok {
		return fmt.Errorf("unexpected OSCORE store directory guard for %q", path)
	}
	info, err := rooted.root.Stat(".")
	if err != nil {
		return fmt.Errorf("stat rooted OSCORE store directory: %w", err)
	}
	return checkPrivateStoreDirectoryInfo(path, info)
}

func checkPrivateStoreDirectoryInfo(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q is a symlink", path)
	}
	uid, err := directoryOwner(path, info)
	if err != nil {
		return err
	}
	return checkPrivateStoreDirectory(path, uid, info.Mode(), currentEUID())
}

func directoryOwner(path string, info os.FileInfo) (uint32, error) {
	if !info.IsDir() {
		return 0, fmt.Errorf("%q is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("cannot determine owner of %q", path)
	}
	return stat.Uid, nil
}

func currentEUID() uint32 {
	// #nosec G115 -- Unix effective user IDs are uint32.
	return uint32(os.Geteuid())
}

// checkTrustedDirectory is the trust rule for every ancestor of the store
// directory: it must be owned by the current user or root, and it may be
// group- or world-writable only when it is sticky. A sticky directory such as
// /tmp, /var/tmp or /dev/shm stops other users from renaming or removing
// entries they do not own, so they cannot swap the next component.
func checkTrustedDirectory(path string, uid uint32, mode os.FileMode, euid uint32) error {
	if uid != euid && uid != 0 {
		return fmt.Errorf("directory %q is not owned by the current user or root", path)
	}
	if mode.Perm()&0o022 != 0 && mode&os.ModeSticky == 0 {
		return fmt.Errorf("directory %q is group- or world-writable", path)
	}
	return nil
}

// checkPrivateStoreDirectory is the rule for the store directory itself: it
// must be owned by the current user and must not be group- or world-writable.
func checkPrivateStoreDirectory(path string, uid uint32, mode os.FileMode, euid uint32) error {
	if uid != euid {
		return fmt.Errorf("directory %q is not owned by the current user", path)
	}
	if mode.Perm()&0o022 != 0 {
		return fmt.Errorf("directory %q is group- or world-writable", path)
	}
	return nil
}

type unixStoreDirectoryGuard struct {
	path string
	root *os.Root
}

func newStoreDirectoryGuard(path string) (storeDirectoryGuard, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open rooted OSCORE store directory %q: %w", path, err)
	}
	return &unixStoreDirectoryGuard{path: path, root: root}, nil
}

func (g *unixStoreDirectoryGuard) withOperation(action func() error) error {
	rootInfo, err := g.root.Stat(".")
	if err != nil {
		return fmt.Errorf("stat rooted OSCORE store directory: %w", err)
	}
	pathInfo, err := os.Stat(g.path)
	if err != nil {
		return fmt.Errorf("stat configured OSCORE store directory: %w", err)
	}
	if !os.SameFile(rootInfo, pathInfo) {
		return errors.New("configured OSCORE store directory no longer matches its rooted directory")
	}
	return action()
}

func (g *unixStoreDirectoryGuard) fileRoot() *os.Root {
	return g.root
}

func (g *unixStoreDirectoryGuard) Close() error {
	return g.root.Close()
}

func openFileNoFollow(path string, flags int, perm os.FileMode) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW, uint32(perm.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openFileAtRoot(root *os.Root, path string, flags int, perm os.FileMode) (*os.File, error) {
	if path == "" || filepath.IsAbs(path) || filepath.Base(path) != path || path == "." || path == ".." {
		return nil, fmt.Errorf("invalid rooted OSCORE store file path %q", path)
	}
	return root.OpenFile(path, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
}

func replaceFileAtomically(source, destination string) error {
	// #nosec G703 -- both paths are generated inside the validated store directory.
	return os.Rename(source, destination)
}

func replaceFileAtomicallyAt(root *os.Root, _, source, destination string) error {
	if root != nil {
		return root.Rename(source, destination)
	}
	return replaceFileAtomically(source, destination)
}
