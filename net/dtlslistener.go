package net

import (
	"context"
	"errors"
	"fmt"
	"net"

	dtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// DTLSListener is a DTLS listener that provides accept with context.
type DTLSListener struct {
	listener net.Listener
	closed   atomic.Bool
	done     closeSignal
}

// DTLSAcceptError identifies an accept error returned while the DTLS listener
// was open. Its cause is available through Unwrap.
type DTLSAcceptError struct {
	err error
}

func (e *DTLSAcceptError) Error() string {
	return e.err.Error()
}

func (e *DTLSAcceptError) Unwrap() error {
	return e.err
}

// newNetDTLSListener is the internal helper for the legacy *dtls.Config-based path.
//
// Deprecated: use newNetDTLSListenerWithOptions instead.
func newNetDTLSListener(network string, addr string, dtlsCfg *dtls.Config) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	dtls, err := dtls.Listen(network, a, dtlsCfg)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return dtls, nil
}

func newNetDTLSListenerWithOptions(network string, addr string, dtlsOpts DTLSServerOptions) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	l, err := dtls.ListenWithOptions(network, a, dtlsOpts.opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return l, nil
}

func newNetDTLSv4Listener(network string, addr string, dtlsOpts DTLSv4ServerOptions) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	l, err := piondtlsv4.ListenAddr(network, a, dtlsOpts.opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return l, nil
}

// NewDTLSListener creates a DTLS listener.
// Known networks are "udp", "udp4" (IPv4-only), "udp6" (IPv6-only).
// cfg accepts a DTLSv4ServerOptions value built with NewDTLSv4ServerOptions
// (recommended, pion/dtls/v4), or the deprecated pion/dtls v3 configurations:
// a *dtls.Config or a DTLSServerOptions value built with NewDTLSServerOptions.
func NewDTLSListener[T DTLSServerConfig](network, addr string, cfg T) (*DTLSListener, error) {
	switch v := any(cfg).(type) {
	case DTLSv4ServerOptions:
		l, err := newNetDTLSv4Listener(network, addr, v)
		if err != nil {
			return nil, fmt.Errorf("cannot create new dtls listener: %w", err)
		}
		return &DTLSListener{listener: l}, nil
	case *dtls.Config:
		l, err := newNetDTLSListener(network, addr, v)
		if err != nil {
			return nil, fmt.Errorf("cannot create new dtls listener: %w", err)
		}
		return &DTLSListener{listener: l}, nil
	case DTLSServerOptions:
		l, err := newNetDTLSListenerWithOptions(network, addr, v)
		if err != nil {
			return nil, fmt.Errorf("cannot create new dtls listener: %w", err)
		}
		return &DTLSListener{listener: l}, nil
	default:
		panic("unreachable: unexpected type in DTLSServerConfig constraint")
	}
}

// AcceptWithContext waits with context for a generic Conn. An error that
// matches ErrListenerIsClosed while the listener is open is returned as a
// DTLSAcceptError, preserving its original error chain.
func (l *DTLSListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if l.closed.Load() {
		return nil, ErrListenerIsClosed
	}
	conn, err := l.listener.Accept()
	if err != nil && errors.Is(err, ErrListenerIsClosed) && !l.closed.Load() {
		return conn, &DTLSAcceptError{err: err}
	}
	return conn, err
}

// Accept waits for a generic Conn.
func (l *DTLSListener) Accept() (net.Conn, error) {
	return l.AcceptWithContext(context.Background())
}

// Close closes the connection.
func (l *DTLSListener) Close() error {
	if !l.closed.CompareAndSwap(false, true) {
		return nil
	}
	l.done.fire()
	return l.listener.Close()
}

// Done returns a channel that is closed when the listener is closed. A server
// that stops accepting while it is full watches it, so that it notices that
// the listener was closed.
func (l *DTLSListener) Done() <-chan struct{} {
	return l.done.done()
}

// Addr represents a network end point address.
func (l *DTLSListener) Addr() net.Addr {
	return l.listener.Addr()
}
