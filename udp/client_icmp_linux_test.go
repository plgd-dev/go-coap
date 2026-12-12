package udp

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/require"
)

func TestClientConnSurvivesICMPPortUnreachable(t *testing.T) {
	unused, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := unused.LocalAddr().String()
	require.NoError(t, unused.Close())

	readErrors := make(chan error, 10)
	cc, err := Dial(addr, options.WithErrors(func(err error) {
		select {
		case readErrors <- err:
		default:
		}
	}))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, err = cc.Get(ctx, "/a")
	cancel()
	require.Error(t, err)

	select {
	case readErr := <-readErrors:
		require.True(t, coapNet.IsPeerUnreachableError(readErr), "%v", readErr)
	case <-time.After(time.Second):
		t.Fatal("client did not report the ICMP port-unreachable error")
	}
	require.NoError(t, cc.Context().Err())

	listener, err := coapNet.NewListenUDP("udp4", addr)
	require.NoError(t, err)

	router := mux.NewRouter()
	require.NoError(t, router.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a"))); errS != nil {
			t.Errorf("cannot set response: %v", errS)
		}
	})))
	srv := NewServer(options.WithMux(router))
	defer srv.Stop()
	go func() {
		_ = srv.Serve(listener)
	}()

	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/a")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
}
