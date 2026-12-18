package server

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

type transientReadErrorConn struct {
	net.Conn
	readErr    error
	failures   int32
	reads      atomic.Int32
	secondRead chan struct{}
}

func (c *transientReadErrorConn) Read(buffer []byte) (int, error) {
	if c.reads.Add(1) <= max(c.failures, 1) {
		return 0, c.readErr
	}
	select {
	case c.secondRead <- struct{}{}:
	default:
	}
	return c.Conn.Read(buffer)
}

// udpReadError returns errno as the net package reports it for a UDP read.
func udpReadError(errno syscall.Errno) error {
	return &net.OpError{Op: "read", Net: "udp", Err: os.NewSyscallError("recvmsg", errno)}
}

func runSessionWithReadError(t *testing.T, readErr error) (*transientReadErrorConn, *Session, <-chan error, <-chan error) {
	t.Helper()
	raw, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	underlying := &transientReadErrorConn{
		Conn:       raw,
		readErr:    readErr,
		secondRead: make(chan struct{}, 1),
	}
	reported := make(chan error, 1)
	session := NewSession(
		context.Background(),
		coapNet.NewDTLSServerConn(underlying, nil),
		1024,
		1024,
		true,
	)
	session.SetErrors(func(err error) {
		select {
		case reported <- err:
		default:
		}
	})
	cfg := client.DefaultConfig
	cc := client.NewConnWithOpts(session, &cfg)
	runDone := make(chan error, 1)
	go func() {
		runDone <- session.Run(cc)
	}()
	return underlying, session, reported, runDone
}

func TestSessionContinuesAfterRecoverableReadErrors(t *testing.T) {
	for _, readErr := range []error{
		syscall.ECONNREFUSED,
		syscall.EHOSTUNREACH,
		syscall.EMSGSIZE,
		// pion/dtls reports an ICMP port unreachable after the handshake as a
		// temporary error, and other peer-unreachable errors as fatal ones,
		// while its read loop keeps running.
		&piondtls.TemporaryError{Err: udpReadError(syscall.ECONNREFUSED)},
		&piondtls.FatalError{Err: udpReadError(syscall.ENETUNREACH)},
		// A record larger than the read buffer, which pion/dtls dropped.
		&piondtls.TemporaryError{Err: errors.New("buffer is too small")},
	} {
		t.Run(readErr.Error(), func(t *testing.T) {
			underlying, session, reported, runDone := runSessionWithReadError(t, readErr)

			select {
			case <-underlying.secondRead:
			case err := <-runDone:
				t.Fatalf("session stopped after recoverable read error: %v", err)
			case <-time.After(time.Second):
				t.Fatal("session did not retry the read")
			}

			select {
			case reportedErr := <-reported:
				require.ErrorIs(t, reportedErr, readErr)
			case <-time.After(time.Second):
				t.Fatal("session did not report the recoverable read error")
			}

			require.NoError(t, session.Close())
			select {
			case err := <-runDone:
				require.Error(t, err)
			case <-time.After(time.Second):
				t.Fatal("session did not stop after close")
			}
		})
	}
}

// TestSessionEndsOnPeerUnreachableHandshakeError verifies that a handshake
// that fails because the peer is unreachable ends the session: the
// connection is closed after a failed handshake, so there is nothing to keep.
func TestSessionEndsOnPeerUnreachableHandshakeError(t *testing.T) {
	readErr := &piondtls.HandshakeError{Err: &piondtls.TemporaryError{Err: udpReadError(syscall.ECONNREFUSED)}}
	underlying, _, _, runDone := runSessionWithReadError(t, readErr)
	select {
	case err := <-runDone:
		require.ErrorIs(t, err, syscall.ECONNREFUSED)
		var handshakeErr *piondtls.HandshakeError
		require.ErrorAs(t, err, &handshakeErr)
	case <-time.After(time.Second):
		t.Fatal("session did not end after a handshake error")
	}
	require.Equal(t, int32(1), underlying.reads.Load())
}

// TestSessionRateLimitsRecoverableReadErrorReports checks that a flood of
// peer-unreachable read errors is reported at most once a second, with the
// count, and the rest when the session ends.
func TestSessionRateLimitsRecoverableReadErrorReports(t *testing.T) {
	const failures = 1000
	raw, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	underlying := &transientReadErrorConn{
		Conn:       raw,
		readErr:    udpReadError(syscall.ECONNREFUSED),
		failures:   failures,
		secondRead: make(chan struct{}, 1),
	}
	session := NewSession(context.Background(), coapNet.NewDTLSServerConn(underlying, nil), 1024, 1024, true)
	var reportsMu sync.Mutex
	var reports []error
	session.SetErrors(func(err error) {
		reportsMu.Lock()
		defer reportsMu.Unlock()
		reports = append(reports, err)
	})
	cfg := client.DefaultConfig
	cc := client.NewConnWithOpts(session, &cfg)
	runDone := make(chan error, 1)
	go func() {
		runDone <- session.Run(cc)
	}()
	select {
	case <-underlying.secondRead:
	case err := <-runDone:
		t.Fatalf("session stopped after recoverable read errors: %v", err)
	case <-time.After(time.Second):
		t.Fatal("session did not read past the errors")
	}
	require.NoError(t, session.Close())
	select {
	case err := <-runDone:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("session did not stop after close")
	}
	reportsMu.Lock()
	defer reportsMu.Unlock()
	// The first error is reported at once, the others when the session ends,
	// unless a second has passed meanwhile.
	require.GreaterOrEqual(t, len(reports), 2)
	require.LessOrEqual(t, len(reports), 4)
	for _, report := range reports {
		require.ErrorIs(t, report, syscall.ECONNREFUSED)
	}
	require.Contains(t, reports[len(reports)-1].Error(), "since the last report")
}
