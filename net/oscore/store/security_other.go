//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package store

import (
	"errors"
	"fmt"
	"os"
)

func validateStoreDirectory(path string) (validatedStoreDirectory, error) {
	info, err := os.Stat(path)
	if err != nil {
		return validatedStoreDirectory{}, err
	}
	if !info.IsDir() {
		return validatedStoreDirectory{}, fmt.Errorf("%q is not a directory", path)
	}
	return validatedStoreDirectory{path: path, info: info}, nil
}

func validateStoreDirectoryParent(path string) (validatedStoreDirectory, error) {
	return validatedStoreDirectory{path: path}, nil
}

func validateStoreDirectoryPath(path string, allowedSymlinks []string) (string, error) {
	if len(allowedSymlinks) > 0 {
		return "", errors.New("allowed OSCORE store symlinks are unsupported on this platform")
	}
	return path, nil
}

func validateOpenedStoreDirectory(storeDirectoryGuard, validatedStoreDirectory) error {
	return nil
}

func validateOpenedStoreDirectoryParent(storeDirectoryGuard, validatedStoreDirectory) error {
	return nil
}

type otherStoreDirectoryGuard struct{}

func newStoreDirectoryGuard(string, validatedStoreDirectory) (storeDirectoryGuard, error) {
	return otherStoreDirectoryGuard{}, nil
}

func (otherStoreDirectoryGuard) withOperation(action func() error) error {
	return action()
}

func openFileNoFollow(path string, flags int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flags, perm)
}

func openFileAtRoot(root *os.Root, path string, flags int, perm os.FileMode) (*os.File, error) {
	return root.OpenFile(path, flags, perm)
}

func replaceFileAtomically(source, destination string) error {
	return os.Rename(source, destination)
}

func replaceFileAtomicallyAt(root *os.Root, _, source, destination string) error {
	if root != nil {
		return root.Rename(source, destination)
	}
	return replaceFileAtomically(source, destination)
}

// checkCreatedStoreDirectoryInfo has nothing to check: directories are
// created in a rooted guard only on Unix-like systems.
func checkCreatedStoreDirectoryInfo(string, os.FileInfo, bool) error {
	return nil
}

// syncStoreDirectoryPath has nothing to do: directories cannot be synced here.
func syncStoreDirectoryPath(string, []string) error {
	return nil
}
