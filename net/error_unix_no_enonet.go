//go:build aix || darwin || dragonfly || freebsd || js || netbsd || openbsd
// +build aix darwin dragonfly freebsd js netbsd openbsd

package net

func isPlatformPeerUnreachableError(error) bool {
	return false
}
