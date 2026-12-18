package net

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"

	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// TLSListener is a TLS listener that provides accept with context.
type TLSListener struct {
	listener net.Listener
	tcp      *net.TCPListener
	closed   atomic.Bool
	done     closeSignal
}

// NewTLSListener creates tcp listener.
// Known networks are "tcp", "tcp4" (IPv4-only), "tcp6" (IPv6-only).
func NewTLSListener(network string, addr string, tlsCfg *tls.Config) (*TLSListener, error) {
	tcp, err := newNetTCPListener(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot create new tls listener: %w", err)
	}
	tls := tls.NewListener(tcp, tlsCfg)
	return &TLSListener{
		tcp:      tcp,
		listener: tls,
	}, nil
}

// AcceptWithContext waits with context for a generic Conn.
func (l *TLSListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if l.closed.Load() {
		return nil, ErrListenerIsClosed
	}
	return l.listener.Accept()
}

// Accept waits for a generic Conn.
func (l *TLSListener) Accept() (net.Conn, error) {
	return l.AcceptWithContext(context.Background())
}

// Close closes the connection.
func (l *TLSListener) Close() error {
	if !l.closed.CompareAndSwap(false, true) {
		return nil
	}
	l.done.fire()
	return l.listener.Close()
}

// Done returns a channel that is closed when the listener is closed. A server
// that stops accepting while it is full watches it, so that it notices that
// the listener was closed.
func (l *TLSListener) Done() <-chan struct{} {
	return l.done.done()
}

// Addr represents a network end point address.
func (l *TLSListener) Addr() net.Addr {
	return l.listener.Addr()
}
