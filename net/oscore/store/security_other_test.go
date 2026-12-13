//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package store

import "testing"

// requireTrustedTempDir has nothing to check on this platform: the OSCORE
// file store does not apply the Unix trust rule to the ancestors of dir.
func requireTrustedTempDir(testing.TB, string) {}
