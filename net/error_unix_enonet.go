//go:build linux || solaris
// +build linux solaris

package net

import (
	"errors"
	"syscall"
)

func isPlatformPeerUnreachableError(err error) bool {
	return errors.Is(err, syscall.ENONET)
}
