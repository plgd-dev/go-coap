package net

import (
	"context"
	"fmt"
	"net"

	dtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	dtlsv4net "github.com/pion/dtls/v4/pkg/net"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// DTLSListener is a DTLS listener that provides accept with context.
type DTLSListener struct {
	listener net.Listener
	closed   atomic.Bool
	done     closeSignal
	// attemptErrors is set for a pion/dtls v3 listener, whose Accept also
	// returns the error of one connection attempt, such as one refused by
	// the OnConnectionAttempt callback. A pion/dtls v4 listener skips those.
	attemptErrors bool
}

// DTLSAcceptError identifies an accept error returned while the DTLS listener
// was open that is not the error of one connection attempt: the listener has
// failed, for example because its socket did, and every later accept may fail
// the same way. Its cause is available through Unwrap.
type DTLSAcceptError struct {
	err error
}

func (e *DTLSAcceptError) Error() string {
	if e.err == nil {
		return "dtls: accept failed"
	}
	return e.err.Error()
}

func (e *DTLSAcceptError) Unwrap() error {
	return e.err
}

// DTLSConnectionAttemptError identifies an accept error of a pion/dtls v3
// listener that one connection attempt caused, such as one refused by the
// OnConnectionAttempt callback. The listener goes on: the next accept waits
// for another attempt.
type DTLSConnectionAttemptError struct {
	Err error
}

func (e *DTLSConnectionAttemptError) Error() string {
	if e.Err == nil {
		return "dtls: connection attempt failed"
	}
	return e.Err.Error()
}

func (e *DTLSConnectionAttemptError) Unwrap() error {
	return e.Err
}

// maxDTLSv4QueuedDatagrams bounds the datagrams that wait for the reader of a
// connection of a pion/dtls v4 listener; more are lost, as when the buffer of a
// socket is full. pion/dtls keeps the memory of each place in the queue for the
// next datagram there and uses the places in turn, so this is also the number
// of datagrams that every connection keeps memory for while it is open.
const maxDTLSv4QueuedDatagrams = 64

// pion/dtls v4 has one setting for all its listeners, which is not safe to
// change once one is used. By default, a peer that sends datagrams faster than
// they are handled makes the queue of its connection grow without a bound.
func init() {
	if dtlsv4net.PacketBufferRingbufferSize == 0 {
		dtlsv4net.PacketBufferRingbufferSize = maxDTLSv4QueuedDatagrams
	}
}

// newNetDTLSListener is the internal helper for the legacy *dtls.Config-based path.
//
// Deprecated: use newNetDTLSListenerWithOptions instead.
func newNetDTLSListener(network string, addr string, dtlsCfg *dtls.Config) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	l, err := listenDTLS(network, a, dtlsCfg)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return l, nil
}

func newNetDTLSListenerWithOptions(network string, addr string, dtlsOpts DTLSServerOptions) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	l, err := listenDTLSWithOptions(network, a, dtlsOpts.opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return l, nil
}

func newNetDTLSv4Listener(network, addr string, dtlsOpts DTLSv4ServerOptions) (net.Listener, error) {
	a, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve address: %w", err)
	}
	l, err := listenDTLSv4(network, a, dtlsOpts.opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create new net dtls listener: %w", err)
	}
	return l, nil
}

// listenDTLSv4 is piondtlsv4.ListenAddr with a dtlsUnicastConn as the socket.
func listenDTLSv4(network string, laddr *net.UDPAddr, opts ...piondtlsv4.ServerOption) (net.Listener, error) {
	udpConn, err := net.ListenUDP(network, laddr)
	if err != nil {
		return nil, err
	}
	conn, err := newDTLSUnicastConn(udpConn)
	if err != nil {
		_ = udpConn.Close()
		return nil, err
	}
	l, err := piondtlsv4.Listen(conn, opts...)
	if err != nil {
		_ = udpConn.Close()
		return nil, err
	}
	return l, nil
}

// NewDTLSListener creates a DTLS listener.
// Known networks are "udp", "udp4" (IPv4-only), "udp6" (IPv6-only).
// cfg accepts a DTLSv4ServerOptions value built with NewDTLSv4ServerOptions
// (recommended, pion/dtls/v4), or the deprecated pion/dtls v3 configurations:
// a *dtls.Config or a DTLSServerOptions value built with NewDTLSServerOptions.
//
// The listener drops datagrams sent to a multicast or broadcast address, where
// the system tells the destination of a datagram, and those that come from one.
//
// With pion/dtls v3, AcceptWithContext returns the error of an attempt that
// the OnConnectionAttempt callback refused as a DTLSConnectionAttemptError.
// pion returns that error unchanged, as it does the error of reading from the
// socket of the listener, which is told apart as a *net.OpError of a read
// from the address of the listener: the callback should not return such an
// error unwrapped, or the refusal is taken for a failure of the listener.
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
		return &DTLSListener{listener: l, attemptErrors: true}, nil
	case DTLSServerOptions:
		l, err := newNetDTLSListenerWithOptions(network, addr, v)
		if err != nil {
			return nil, fmt.Errorf("cannot create new dtls listener: %w", err)
		}
		return &DTLSListener{listener: l, attemptErrors: true}, nil
	default:
		panic("unreachable: unexpected type in DTLSServerConfig constraint")
	}
}

// AcceptWithContext waits with context for a generic Conn. An error returned
// while the listener is open is returned as a DTLSConnectionAttemptError when
// one connection attempt caused it, and as a DTLSAcceptError otherwise, such as
// one that matches ErrListenerIsClosed, preserving its original error chain.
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
	if err == nil {
		return conn, nil
	}
	if l.closed.Load() {
		// The listener was closed while Accept waited: pion reports it with
		// an error of its own, such as "udp: listener closed".
		return conn, ErrListenerIsClosed
	}
	if l.isConnectionAttemptError(err) {
		return conn, &DTLSConnectionAttemptError{Err: err}
	}
	return conn, &DTLSAcceptError{err: err}
}

// isConnectionAttemptError reports whether err, returned by Accept of the
// open listener, was caused by one connection attempt. Accept of a pion/dtls
// v3 listener returns the error of one attempt, such as the error that the
// OnConnectionAttempt callback refused it with, which may wrap any error, or
// the error of its socket unchanged: a *net.OpError of a read whose Source is
// the address of the listener. That error ends the read loop of the listener
// for good, also when the socket was closed.
func (l *DTLSListener) isConnectionAttemptError(err error) bool {
	if !l.attemptErrors {
		return false
	}
	opErr, ok := err.(*net.OpError) //nolint:errorlint // pion returns the error of its socket unwrapped
	return !ok || opErr.Op != "read" || opErr.Source == nil || opErr.Source.String() != l.Addr().String()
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
