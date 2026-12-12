//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package store

import (
	"errors"
	"fmt"
	"os"
)

func validateStoreDirectory(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", path)
	}
	return path, nil
}

func validateStoreDirectoryParent(path string) (string, error) {
	return path, nil
}

func validateStoreDirectoryPath(_ string, allowedSymlinks []string) error {
	if len(allowedSymlinks) > 0 {
		return errors.New("allowed OSCORE store symlinks are unsupported on this platform")
	}
	return nil
}

func validateOpenedStoreDirectory(storeDirectoryGuard, string) error {
	return nil
}

func validateOpenedStoreDirectoryParent(storeDirectoryGuard, string) error {
	return nil
}

type otherStoreDirectoryGuard struct{}

func newStoreDirectoryGuard(string) (storeDirectoryGuard, error) {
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
