package options

import (
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
)

// MaxConnectionsOpt configures the number of connections a UDP, TCP or DTLS
// server serves at once.
type MaxConnectionsOpt struct {
	maxConnections uint32
}

func (o MaxConnectionsOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MaxConnections = o.maxConnections
}

func (o MaxConnectionsOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.MaxConnections = o.maxConnections
}

func (o MaxConnectionsOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MaxConnections = o.maxConnections
}

// WithMaxConnections limits the connections a UDP, TCP or DTLS server serves at
// once (default: 4096). Zero disables the limit. Existing connections continue
// to be served at the limit.
//
// A UDP server evicts an idle connection to admit a new peer (see
// WithEvictIdleConnectionsAfter); if none can be evicted, it drops datagrams
// from peers without a connection, and its NewConn returns
// ErrMaxConnectionsReached; see udpServer.Config.MaxConnections for what
// counts. TCP and DTLS servers stop accepting connections at the
// limit, so new ones wait in the listener's backlog until a slot is freed;
// with TLS or DTLS a connection counts only after its handshake, which
// WithMaxPendingHandshakes bounds separately.
func WithMaxConnections(maxConnections uint32) MaxConnectionsOpt {
	return MaxConnectionsOpt{maxConnections: maxConnections}
}

// MaxConnectionsPerHostOpt configures the number of connections of one remote
// host a UDP, TCP or DTLS server serves at once.
type MaxConnectionsPerHostOpt struct {
	maxConnectionsPerHost uint32
}

func (o MaxConnectionsPerHostOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MaxConnectionsPerHost = o.maxConnectionsPerHost
}

func (o MaxConnectionsPerHostOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.MaxConnectionsPerHost = o.maxConnectionsPerHost
}

func (o MaxConnectionsPerHostOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MaxConnectionsPerHost = o.maxConnectionsPerHost
}

// WithMaxConnectionsPerHost limits the connections of one remote host a UDP,
// TCP or DTLS server serves at once, in addition to WithMaxConnections. Zero,
// the default, means no limit. A host is an IP address, whatever its ports, so
// clients behind one NAT or proxy share the limit; a UDP server counts a
// link-local address per interface where it knows the interface, see
// docs/udp/udp.md. The connections a host has continue to be served at the
// limit, as do those of other hosts.
//
// At the limit, a UDP server drops the datagrams of the host that would need a
// new connection, without evicting an idle one, and its NewConn returns
// ErrMaxConnectionsPerHostReached. TCP and DTLS servers close a new connection
// of the host as soon as it is accepted, before its TLS or DTLS handshake. With
// TLS or DTLS a connection counts only after its handshake, so one whose host
// reaches the limit meanwhile is closed after it. Pending handshakes are limited
// for the whole server only, by WithMaxPendingHandshakes. A connection keeps its
// slot until it closes, and with TCP and DTLS until its handlers and OnClose
// callbacks have returned, so leave room for clients that reconnect.
//
// Plain UDP does not verify source addresses: a sender that forges the address
// of a host can use up the slots of that host, and one that forges many
// addresses can still fill the server.
func WithMaxConnectionsPerHost(maxConnectionsPerHost uint32) MaxConnectionsPerHostOpt {
	return MaxConnectionsPerHostOpt{maxConnectionsPerHost: maxConnectionsPerHost}
}

// HostIPv6PrefixLengthOpt configures how many leading bits of an IPv6 address
// identify a remote host for WithMaxConnectionsPerHost.
type HostIPv6PrefixLengthOpt struct {
	hostIPv6PrefixLength uint8
}

func (o HostIPv6PrefixLengthOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.HostIPv6PrefixLength = o.hostIPv6PrefixLength
}

func (o HostIPv6PrefixLengthOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.HostIPv6PrefixLength = o.hostIPv6PrefixLength
}

func (o HostIPv6PrefixLengthOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.HostIPv6PrefixLength = o.hostIPv6PrefixLength
}

// WithHostIPv6PrefixLength sets how many leading bits of an IPv6 address identify
// a remote host for WithMaxConnectionsPerHost of a UDP, TCP or DTLS server. An
// IPv6 host can usually use all addresses of a /64 network, so with 64 it cannot
// get around the limit by changing its address. All hosts of that network share
// the limit then. Zero, the default, and 128 or more mean the whole address.
//
// IPv4 addresses are not affected. Neither are link-local addresses, because all
// hosts of a link have the same prefix. IPv4 clients behind a stateless translator
// (NAT64) arrive with IPv6 addresses of one network, such as 64:ff9b::/96, and share
// one limit then.
func WithHostIPv6PrefixLength(bits uint8) HostIPv6PrefixLengthOpt {
	return HostIPv6PrefixLengthOpt{hostIPv6PrefixLength: bits}
}
