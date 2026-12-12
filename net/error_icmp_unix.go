//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris
// +build aix darwin dragonfly freebsd js linux netbsd openbsd solaris

package net

import (
	"errors"
	"syscall"
)

// IsPeerUnreachableError reports whether a UDP operation on a connected socket
// failed with an errno that the system reports for an ICMP/ICMPv6 error, which
// it queues on the socket after an earlier datagram (RFC 1122 §4.1.3.3). Such
// an error says nothing about the datagram the operation read or wrote, and
// ICMP is not authenticated (RFC 8085 §5.2), so it does not end a session.
//
// The errnos are those that Linux (icmp_err_convert, icmpv6_err_convert) and
// the BSDs map ICMP errors to:
//   - ECONNREFUSED: port unreachable;
//   - EHOSTUNREACH: host unreachable, administratively prohibited (ICMP),
//     time exceeded;
//   - ENETUNREACH: network unreachable or unknown, no route (ICMPv6);
//   - EHOSTDOWN: host unknown;
//   - ENONET (Linux, Solaris): host isolated;
//   - ENOPROTOOPT: protocol unreachable;
//   - EPROTO: parameter problem;
//   - EACCES: administratively prohibited, policy failure or reject route
//     (ICMPv6).
//
// A write can also fail with ENETUNREACH or EHOSTUNREACH without any ICMP
// error, when there is no route to the peer, or with EACCES when a security
// module denies it. Such a write fails again on the retry and is then handled
// as a lost datagram as well (see IsLostDatagramError): whether the route
// comes back is not known, and closing the session would not bring it back
// either, so the retransmission limits of CoAP (RFC 7252 §4.2) and the
// inactivity monitor decide whether the peer is gone.
func IsPeerUnreachableError(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTDOWN) ||
		errors.Is(err, syscall.ENOPROTOOPT) ||
		errors.Is(err, syscall.EPROTO) ||
		errors.Is(err, syscall.EACCES) ||
		isPlatformPeerUnreachableError(err)
}
