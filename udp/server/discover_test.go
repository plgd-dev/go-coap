package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestMulticastResponseHandlerWaitsForCallbacksOnClose(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCallback := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	var callbackDone sync.WaitGroup
	var calls atomic.Int32
	handler := &multicastResponseHandler{
		receiverFunc: func(*client.Conn, *pool.Message) {
			calls.Add(1)
			close(started)
			<-release
		},
	}
	writer := responsewriter.New[*client.Conn](pool.NewMessage(context.Background()), nil)
	response := pool.NewMessage(context.Background())

	callbackDone.Add(1)
	go func() {
		defer callbackDone.Done()
		handler.handle(writer, response)
	}()
	t.Cleanup(func() {
		releaseCallback()
		callbackDone.Wait()
	})
	<-started

	closed := make(chan struct{})
	go func() {
		handler.close()
		handler.wait()
		close(closed)
	}()
	require.Eventually(t, func() bool {
		return handler.isClosed()
	}, time.Second, time.Millisecond)

	select {
	case <-closed:
		t.Fatal("close returned while a callback was still running")
	default:
	}
	require.False(t, handler.handle(writer, response), "closed handlers must reject callbacks")

	releaseCallback()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("close did not finish after the callback returned")
	}
	require.Equal(t, int32(1), calls.Load())
}

func TestDiscoveryRequestTokenCollisionKeepsOwnerRequest(t *testing.T) {
	s := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	var serveWait sync.WaitGroup
	serveWait.Add(1)
	go func() {
		defer serveWait.Done()
		_ = s.Serve(listener)
	}()
	defer serveWait.Wait()
	defer s.Stop()

	token := message.Token("collide")
	owner := pool.NewMessage(context.Background())
	owner.SetToken(token)
	ownerHandler := &multicastResponseHandler{}
	s.multicastHandler.Store(string(token), ownerHandler)
	s.multicastRequests.Store(string(token), owner)

	// A broken collision guard would run the discovery until its context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := pool.NewMessage(ctx)
	require.NoError(t, req.SetupGet("/oic/res", token))
	req.SetMessageID(1)
	req.SetType(message.NonConfirmable)
	err = s.DiscoveryRequest(req, listener.LocalAddr().String(), func(*client.Conn, *pool.Message) {})
	require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)

	stored, ok := s.multicastRequests.Load(string(token))
	require.True(t, ok, "colliding discovery must not remove the owner's request")
	require.Same(t, owner, stored)
	h, ok := s.multicastHandler.Load(string(token))
	require.True(t, ok)
	require.Same(t, ownerHandler, h)
}
