package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

const opRead = "read"

type failingDTLSListener struct {
	err error
}

func (l *failingDTLSListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *failingDTLSListener) Close() error              { return nil }
func (l *failingDTLSListener) Addr() net.Addr            { return &net.UDPAddr{} }

func TestDTLSListenerAcceptErrorIdentity(t *testing.T) {
	other := errors.New("other error")
	// pion/dtls v3 returns the read error of its socket unchanged, with the
	// address of the listener as its Source.
	readErr := &net.OpError{Op: opRead, Net: udpNetwork, Source: &net.UDPAddr{}, Err: errors.New("socket failed")}
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5684}
	for _, tt := range []struct {
		name string
		// v3 is a pion/dtls v3 listener, whose Accept also returns the error
		// of one connection attempt.
		v3      bool
		err     error
		attempt bool
	}{
		{name: "v3 read error of the socket", v3: true, err: readErr},
		{name: "v3 closed socket", v3: true, err: &net.OpError{Op: opRead, Net: udpNetwork, Source: &net.UDPAddr{}, Err: net.ErrClosed}},
		// The OnConnectionAttempt callback may refuse an attempt with any
		// error, also one that wraps EOF, net.ErrClosed or a read error.
		{name: "v3 refused attempt", v3: true, err: other, attempt: true},
		{name: "v3 attempt with EOF", v3: true, err: io.EOF, attempt: true},
		{name: "v3 attempt with wrapped EOF", v3: true, err: fmt.Errorf("policy: %w", io.EOF), attempt: true},
		{name: "v3 attempt with closed connection", v3: true, err: fmt.Errorf("backend: %w", net.ErrClosed), attempt: true},
		{name: "v3 attempt with wrapped read error", v3: true, err: fmt.Errorf("backend: %w", readErr), attempt: true},
		{name: "v3 attempt with read error of another address", v3: true, err: &net.OpError{Op: opRead, Net: udpNetwork, Source: peer, Err: other}, attempt: true},
		{name: "v3 attempt with read error without address", v3: true, err: &net.OpError{Op: opRead, Net: udpNetwork, Err: other}, attempt: true},
		{name: "v3 attempt with context error", v3: true, err: context.DeadlineExceeded, attempt: true},
		{name: "v3 attempt with dial error", v3: true, err: &net.OpError{Op: "dial", Source: &net.UDPAddr{}, Err: other}, attempt: true},
		{name: "v4 EOF", err: io.EOF},
		{name: "v4 read error of the socket", err: readErr},
		{name: "v4 other error", err: other},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &DTLSListener{listener: &failingDTLSListener{err: tt.err}, attemptErrors: tt.v3}
			conn, err := l.AcceptWithContext(context.Background())
			require.Nil(t, conn)
			require.ErrorIs(t, err, tt.err)
			var acceptErr *DTLSAcceptError
			var attemptErr *DTLSConnectionAttemptError
			require.Equal(t, !tt.attempt, errors.As(err, &acceptErr))
			require.Equal(t, tt.attempt, errors.As(err, &attemptErr))
			require.NoError(t, l.Close())
			_, err = l.AcceptWithContext(context.Background())
			require.ErrorIs(t, err, ErrListenerIsClosed)
			require.NotErrorAs(t, err, &acceptErr)
			require.NotErrorAs(t, err, &attemptErr)
		})
	}
}

func TestNewDTLSListenerReportsConnectionAttemptErrorsOfV3Only(t *testing.T) {
	v3, err := NewDTLSListener("udp", "127.0.0.1:0", DTLSServerOptions{})
	require.NoError(t, err)
	defer v3.Close()
	require.True(t, v3.attemptErrors)
	v4, err := NewDTLSListener("udp", "127.0.0.1:0", DTLSv4ServerOptions{})
	require.NoError(t, err)
	defer v4.Close()
	require.False(t, v4.attemptErrors)
}

func TestDTLSListenerClosedDuringAcceptReportsClosedListener(t *testing.T) {
	// pion reports a listener closed during Accept with an error of its own.
	inner := &closingDTLSListener{}
	l := &DTLSListener{listener: inner, attemptErrors: true}
	inner.close = func() { _ = l.Close() }
	_, err := l.AcceptWithContext(context.Background())
	require.ErrorIs(t, err, ErrListenerIsClosed)
	var acceptErr *DTLSAcceptError
	require.NotErrorAs(t, err, &acceptErr)
}

// closingDTLSListener closes the DTLSListener during Accept, which then fails
// as pion fails it.
type closingDTLSListener struct {
	close func()
}

func (l *closingDTLSListener) Accept() (net.Conn, error) {
	l.close()
	return nil, errors.New("udp: listener closed")
}
func (l *closingDTLSListener) Close() error   { return nil }
func (l *closingDTLSListener) Addr() net.Addr { return &net.UDPAddr{} }
