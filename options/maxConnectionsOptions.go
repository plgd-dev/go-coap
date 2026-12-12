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
