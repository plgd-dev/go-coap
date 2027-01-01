package udp_test

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// TestCancelSkipsResponseToRefreshSentInBlocks covers a refresh of a
// registration, protected with OSCORE or sent in Block1 blocks, whose final
// response is dispatched only while Cancel waits for the response to its
// deregistration: Cancel returns the result of the deregistration.
func TestCancelSkipsResponseToRefreshSentInBlocks(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		oscore, outer         bool
		body, refreshResponse int
	}{
		{name: "FETCH in Block1 blocks", body: 150, refreshResponse: 10},
		{name: "FETCH in Block1 blocks with a response in blocks", body: 150, refreshResponse: 100},
		{name: "OSCORE", oscore: true, refreshResponse: 10},
		{name: "OSCORE Inner Block-wise", oscore: true, body: 150, refreshResponse: 100},
		{name: "OSCORE Outer Block-wise", oscore: true, outer: true, body: 150, refreshResponse: 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testCancelSkipsResponseToRefreshSentInBlocks(t, tt.oscore, tt.outer, tt.body, tt.refreshResponse)
		})
	}
}

func testCancelSkipsResponseToRefreshSentInBlocks(t *testing.T, protected, outer bool, body, refreshResponse int) {
	// The client dispatches the response to the refresh once the server has the
	// deregistration, which the server answers once that response was
	// dispatched.
	var armed atomic.Bool
	var deregisterOnce, holdOnce sync.Once
	held, deregistration, dispatched := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var registrations atomic.Int32
	serverOptions := []udpServer.Option{
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, err := req.Observe()
			if err != nil {
				t.Errorf("request without Observe: %v", err)
				return
			}
			if observe == 1 {
				deregisterOnce.Do(func() { close(deregistration) })
				select {
				case <-dispatched:
				case <-w.Conn().Done():
				}
				if err = w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
					t.Errorf("set response: %v", err)
				}
				return
			}
			size := 10
			sequence := registrations.Add(1)
			if sequence > 1 {
				size = refreshResponse
			}
			if err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(bytes.Repeat([]byte("r"), size))); err != nil {
				t.Errorf("set response: %v", err)
			}
			w.Message().SetObserve(uint32(sequence))
		}),
	}
	clientOptions := []udp.Option{
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			hold := false
			if armed.Load() && r.MatchedByMessageID() && codes.IsResponseClassCode(r.Code()) && r.Code() != codes.Continue {
				holdOnce.Do(func() { hold = true })
			}
			if !hold {
				cc.ProcessReceivedMessageWithHandler(r, handler)
				return
			}
			close(held)
			select {
			case <-deregistration:
			case <-cc.Done():
			}
			cc.ProcessReceivedMessageWithHandler(r, handler)
			close(dispatched)
		}),
	}
	if protected {
		serverOptions = append(serverOptions, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
		clientOptions = append(clientOptions, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	}
	if outer {
		serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
		clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
	}
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	server := udp.NewServer(serverOptions...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := udp.Dial(listener.LocalAddr().String(), clientOptions...)
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newRegistration := func() *pool.Message {
		req := cc.AcquireMessage(ctx)
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetToken(message.Token("observed"))
		require.NoError(t, req.SetPath("/observed"))
		req.SetObserve(0)
		if body > 0 {
			req.SetCode(codes.FETCH)
			req.SetContentFormat(message.AppOctets)
			req.SetBody(bytes.NewReader(bytes.Repeat([]byte("q"), body)))
		}
		return req
	}
	registration := newRegistration()
	defer cc.ReleaseMessage(registration)
	obs, err := cc.DoObserve(registration, func(*pool.Message) {
		// Only the deregistration matters.
	})
	require.NoError(t, err)

	armed.Store(true)
	refresh := newRegistration()
	defer cc.ReleaseMessage(refresh)
	require.NoError(t, cc.WriteMessage(refresh))
	select {
	case <-held:
	case <-ctx.Done():
		require.Fail(t, "no response to the refresh")
	}
	require.ErrorContains(t, obs.Cancel(ctx), codes.NotFound.String())
}
