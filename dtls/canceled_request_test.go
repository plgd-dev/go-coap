package dtls_test

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// A server sends requests to its client and cancels each at a random moment,
// which for some is during the write. That ends only the request: the session
// stays open and a later request succeeds.
func TestServerKeepsSessionWhenRequestIsCanceled(t *testing.T) {
	t.Run("pion/dtls v3", func(t *testing.T) {
		testServerKeepsSessionWhenRequestIsCanceled(t, func(t *testing.T, onNewConn dtlsServer.Option) *client.Conn {
			addr := serveDTLSAny(t, v3ServerOptions(v3PSKCCM8()...), onNewConn)
			cc, err := dtls.Dial(addr, v3ClientOptions(v3PSKCCM8()...))
			require.NoError(t, err)
			return cc
		})
	})
	t.Run("pion/dtls v4, DTLS 1.2", func(t *testing.T) {
		testServerKeepsSessionWhenRequestIsCanceled(t, func(t *testing.T, onNewConn dtlsServer.Option) *client.Conn {
			addr := serveDTLSAny(t, v4ServerOptions(v4PSKCCM8()...), onNewConn)
			cc, err := dtls.Dial(addr, v4ClientOptions(v4PSKCCM8()...))
			require.NoError(t, err)
			return cc
		})
	})
	t.Run("pion/dtls v4, DTLS 1.3", func(t *testing.T) {
		testServerKeepsSessionWhenRequestIsCanceled(t, func(t *testing.T, onNewConn dtlsServer.Option) *client.Conn {
			serverOpts, clientOpts, _ := createDTLSv4PKIOptions(t)
			addr := serveDTLSAny(t, serverOpts, onNewConn)
			cc, err := dtls.Dial(addr, clientOpts)
			require.NoError(t, err)
			require.NoError(t, cc.Ping(t.Context()))
			require.Equal(t, protocol.Version1_3, clientVersion(t, cc))
			return cc
		})
	})
}

func testServerKeepsSessionWhenRequestIsCanceled(t *testing.T, dial func(t *testing.T, onNewConn dtlsServer.Option) *client.Conn) {
	conns := make(chan *client.Conn, 1)
	co := dial(t, options.WithOnNewConn(func(cc *client.Conn) { conns <- cc }))
	defer closeClient(t, co)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, co.Ping(ctx))
	cc := <-conns

	for i := range 5000 {
		reqCtx, cancelReq := context.WithCancel(ctx)
		timer := time.AfterFunc(time.Duration(rand.IntN(60))*time.Microsecond, cancelReq)
		if resp, err := cc.Get(reqCtx, "/a"); err == nil {
			cc.ReleaseMessage(resp)
		}
		timer.Stop()
		cancelReq()
		require.NoError(t, cc.Context().Err(), "session closed after %d requests", i+1)
		select {
		case <-cc.Done():
			t.Fatalf("session closed after %d requests", i+1)
		default:
		}
	}
	resp, err := cc.Get(ctx, "/a")
	require.NoError(t, err)
	cc.ReleaseMessage(resp)
}
