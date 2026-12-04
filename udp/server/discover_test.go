package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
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
		active: true,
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
		handler.closeAndWait()
		close(closed)
	}()
	require.Eventually(t, func() bool {
		handler.mutex.Lock()
		defer handler.mutex.Unlock()
		return !handler.active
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
