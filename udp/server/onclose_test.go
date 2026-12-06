package server

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func TestSessionAddOnCloseAfterShutdown(t *testing.T) {
	done, doneCancel := context.WithCancel(context.Background())
	s := &Session{doneCtx: done, doneCancel: doneCancel}
	var calls int
	s.AddOnClose(func() { calls++ })
	s.shutdown(nil)
	require.Equal(t, 1, calls)
	select {
	case <-s.Done():
	default:
		t.Fatal("shutdown did not close Done")
	}
	s.AddOnClose(func() { calls++ })
	require.Equal(t, 2, calls)
}

// Repeated close attempts for a connection whose handler is still active (for
// example from every maintenance tick) must schedule shutdown only once.
func TestCloseConnSchedulesShutdownOnce(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	s := New()
	conns := make(chan *client.Conn, 1)
	releaseHandler := make(chan struct{})
	s.cfg.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		conns <- w.Conn()
		<-releaseHandler
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	}()
	defer close(releaseHandler)

	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetMessageID(1)
	require.NoError(t, req.SetPath("/a"))
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = peer.Write(data)
	require.NoError(t, err)
	var cc *client.Conn
	select {
	case cc = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	closeFn := getClose(cc)
	require.NotNil(t, closeFn)
	closeFn()
	before := runtime.NumGoroutine()
	const attempts = 100
	for range attempts {
		closeFn()
	}
	require.Less(t, runtime.NumGoroutine()-before, attempts/2, "close scheduled shutdown more than once")
	s.connsMutex.Lock()
	_, tracked := s.conns[getConnKey(peer.LocalAddr().(*net.UDPAddr), listener.LocalAddr().(*net.UDPAddr))]
	s.connsMutex.Unlock()
	require.False(t, tracked, "closed connection is still used for lookup")
}
