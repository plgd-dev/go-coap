package client

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestSessionAddOnCloseAfterShutdown(t *testing.T) {
	s := &Session{done: make(chan struct{})}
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

// A handler that ProcessReceivedMessageWithHandler runs outside the reader loop
// must return before OnClose callbacks run, and once shutdown has finished
// ProcessReceivedMessageWithHandler must not call the handler.
func TestOnCloseWaitsForHandlerOutsideReaderLoop(t *testing.T) {
	connection, peer := net.Pipe()
	defer peer.Close()
	go func() { _, _ = io.Copy(io.Discard, peer) }()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.DisableTCPSignalMessageCSM = true
	cfg.CloseSocket = true
	cc := NewConnWithOpts(coapNet.NewConn(connection), &cfg)
	runDone := make(chan error, 1)
	go func() { runDone <- cc.Run() }()

	entered := make(chan struct{})
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	defer release()
	handlerDone := make(chan struct{})
	onClose := make(chan struct{})
	cc.AddOnClose(func() {
		select {
		case <-handlerDone:
		default:
			t.Error("OnClose ran before the handler returned")
		}
		close(onClose)
	})
	req := cc.AcquireMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte{1})
	go cc.ProcessReceivedMessageWithHandler(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		defer close(handlerDone)
		close(entered)
		<-releaseHandler
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	require.NoError(t, cc.Close())
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the handler returned")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-onClose:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose was not called after the handler returned")
	}
	select {
	case err := <-runDone:
		t.Logf("Run returned: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}

	late := cc.AcquireMessage(context.Background())
	late.SetCode(codes.GET)
	late.SetToken([]byte{2})
	cc.ProcessReceivedMessageWithHandler(late, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		t.Error("handler ran after the connection shut down")
	})
}

// Once processing has stopped, a message is released without calling the
// handler, unless it was hijacked: then it belongs to its owner.
func TestProcessAfterStopKeepsHijackedMessage(t *testing.T) {
	connection, peer := net.Pipe()
	defer peer.Close()
	cfg := DefaultConfig
	cfg.MessagePool = pool.New(1, 0)
	cfg.DisableTCPSignalMessageCSM = true
	cfg.CloseSocket = true
	cc := NewConnWithOpts(coapNet.NewConn(connection), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	cc.receivedMessageReader.StopAndWait()
	handler := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		t.Error("handler ran after processing stopped")
	}

	hijacked := cc.AcquireMessage(context.Background())
	hijacked.SetCode(codes.GET)
	hijacked.Hijack()
	cc.ProcessReceivedMessageWithHandler(hijacked, handler)
	require.Equal(t, codes.GET, hijacked.Code())

	req := cc.AcquireMessage(context.Background())
	req.SetCode(codes.GET)
	cc.ProcessReceivedMessageWithHandler(req, handler)
	require.Equal(t, codes.Empty, req.Code(), "the message was not released")
}
