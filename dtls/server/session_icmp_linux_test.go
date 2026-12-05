package server

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

type transientReadErrorConn struct {
	net.Conn
	readErr    error
	reads      atomic.Int32
	secondRead chan struct{}
}

func (c *transientReadErrorConn) Read(buffer []byte) (int, error) {
	if c.reads.Add(1) == 1 {
		return 0, c.readErr
	}
	select {
	case c.secondRead <- struct{}{}:
	default:
	}
	return c.Conn.Read(buffer)
}

func TestSessionContinuesAfterRecoverableReadErrors(t *testing.T) {
	for _, readErr := range []error{
		syscall.ECONNREFUSED,
		syscall.EMSGSIZE,
		&piondtls.TemporaryError{Err: errors.New("buffer is too small")},
	} {
		t.Run(readErr.Error(), func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()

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
				func(err error) { reported <- err },
			)
			runDone := make(chan error, 1)
			go func() {
				runDone <- session.Run(nil)
			}()

			select {
			case <-underlying.secondRead:
			case err := <-runDone:
				t.Fatalf("session stopped after recoverable read error: %v", err)
			case <-time.After(time.Second):
				t.Fatal("session did not retry the read")
			}

			select {
			case reportedErr := <-reported:
				require.True(t, errors.Is(reportedErr, readErr), "%v", reportedErr)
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
