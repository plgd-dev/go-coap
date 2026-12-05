//go:build plan9
// +build plan9

package net

// IsPeerUnreachableError reports whether a connected UDP operation failed because
// the system received an ICMP/ICMPv6 error for an earlier datagram.
func IsPeerUnreachableError(error) bool {
	return false
}
