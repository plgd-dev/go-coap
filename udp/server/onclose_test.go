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

type configOption func(*Config)

func (o configOption) UDPServerApply(cfg *Config) { o(cfg) }

// All connections of a server share the Serve goroutine as their read path. A
// request monitor runs there as an active handler of its connection, so the
// default one is not run: otherwise Stop could return before the OnClose
// callbacks of a connection that only had a datagram processed as it closed.
// It is still a function, so an option that wraps it can call it.
func TestDefaultRequestMonitorIsNotRun(t *testing.T) {
	drop, err := DefaultConfig.RequestMonitor(nil, nil)
	require.NoError(t, err)
	require.False(t, drop)
	require.Nil(t, New().cfg.RequestMonitor)
	require.Nil(t, New(configOption(func(cfg *Config) { cfg.RequestMonitor = DefaultConfig.RequestMonitor })).cfg.RequestMonitor)

	var called bool
	s := New(configOption(func(cfg *Config) {
		previous := cfg.RequestMonitor
		cfg.RequestMonitor = func(cc *client.Conn, req *pool.Message) (bool, error) {
			called = true
			return previous(cc, req)
		}
	}))
	require.NotNil(t, s.cfg.RequestMonitor)
	drop, err = s.cfg.RequestMonitor(nil, nil)
	require.NoError(t, err)
	require.False(t, drop)
	require.True(t, called)
}

// End to end: a server connection runs no request monitor by default, so a
// ping that reaches it after its received message processing has stopped is
// still answered. A monitor runs as an active handler, which is refused once
// processing has stopped, so the ping would be dropped.
func TestServerConnRunsNoDefaultRequestMonitor(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	conns := make(chan *client.Conn, 1)
	s := New(configOption(func(cfg *Config) {
		cfg.OnNewConn = func(cc *client.Conn) { conns <- cc }
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	}()
	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	ping := func(mid int32) {
		m := pool.NewMessage(context.Background())
		m.SetType(message.Confirmable)
		m.SetCode(codes.Empty)
		m.SetMessageID(mid)
		data, err := m.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		_, err = peer.Write(data)
		require.NoError(t, err)
	}
	answered := func(mid int32) bool {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
		buf := make([]byte, 1500)
		for {
			n, err := peer.Read(buf)
			if err != nil {
				return false
			}
			m := pool.NewMessage(context.Background())
			if _, err := m.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err == nil && m.Type() == message.Reset && m.MessageID() == mid {
				return true
			}
		}
	}
	// A request creates the connection: a ping from a peer without one is
	// answered without creating it.
	get := pool.NewMessage(context.Background())
	get.SetType(message.NonConfirmable)
	get.SetCode(codes.GET)
	get.SetMessageID(1)
	data, marshalErr := get.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, marshalErr)
	_, writeErr := peer.Write(data)
	require.NoError(t, writeErr)
	var cc *client.Conn
	select {
	case cc = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not create a connection")
	}
	ping(1)
	require.True(t, answered(1), "the ping was not answered")
	cc.StopReceivedMessageProcessing()
	ping(2)
	require.True(t, answered(2), "the ping was dropped: the server connection ran a request monitor")
}
