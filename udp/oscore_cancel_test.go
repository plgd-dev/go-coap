package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// deregistrationRejectingRelay forwards datagrams between a client and a
// server, but answers the first deregistration, an OSCORE request, so FETCH,
// with Observe 1, itself with an unprotected 4.01, as anyone on the path
// could.
type deregistrationRejectingRelay struct {
	conn     net.PacketConn
	upstream *net.UDPConn
	mutex    sync.Mutex
	client   net.Addr
	rejected bool
}

func newDeregistrationRejectingRelay(t *testing.T, server string) *deregistrationRejectingRelay {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	serverAddr, err := net.ResolveUDPAddr("udp4", server)
	require.NoError(t, err)
	upstream, err := net.DialUDP("udp4", nil, serverAddr)
	require.NoError(t, err)
	r := &deregistrationRejectingRelay{conn: conn, upstream: upstream}
	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 2048)
		for {
			n, from, errR := conn.ReadFrom(buf)
			if errR != nil {
				return
			}
			r.fromClient(from, bytes.Clone(buf[:n]))
		}
	})
	wg.Go(func() {
		buf := make([]byte, 2048)
		for {
			n, errR := upstream.Read(buf)
			if errR != nil {
				return
			}
			r.mutex.Lock()
			client := r.client
			r.mutex.Unlock()
			if client != nil {
				_, _ = conn.WriteTo(buf[:n], client)
			}
		}
	})
	t.Cleanup(func() {
		_ = conn.Close()
		_ = upstream.Close()
		wg.Wait()
	})
	return r
}

func (r *deregistrationRejectingRelay) fromClient(from net.Addr, datagram []byte) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.client = from
	msg := message.Message{Options: make(message.Options, 0, 16)}
	if _, err := coder.DefaultCoder.Decode(datagram, &msg); err == nil && !r.rejected &&
		msg.Type == message.Confirmable && msg.Code == codes.FETCH {
		if observe, errO := msg.Options.Observe(); errO == nil && observe == 1 {
			r.rejected = true
			rejection := message.Message{
				Token: msg.Token, Code: codes.Unauthorized,
				Type: message.Acknowledgement, MessageID: msg.MessageID,
			}
			buf := make([]byte, 64)
			if n, errE := coder.DefaultCoder.Encode(rejection, buf); errE == nil {
				_, _ = r.conn.WriteTo(buf[:n], from)
			}
			return
		}
	}
	_, _ = r.upstream.Write(datagram)
}

// An unprotected OSCORE error to a deregistration may come from anyone on the
// path, so Cancel reports it and the next Cancel repeats the deregistration,
// which then reaches the server.
func TestOSCOREUDPCancelRepeatsDeregistrationRejectedByUnprotectedError(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	var deregistrations atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, observeErr := req.Observe()
			if observeErr != nil {
				t.Errorf("get Observe request option: %v", observeErr)
				return
			}
			if observe == 1 {
				deregistrations.Add(1)
			}
			if responseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); responseErr != nil {
				t.Errorf("set response: %v", responseErr)
				return
			}
			if observe == 0 {
				w.Message().SetObserve(0)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "UDP Observe server did not stop")
		}
	}()
	relay := newDeregistrationRejectingRelay(t, listener.LocalAddr().String())

	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := udp.Dial(relay.conn.LocalAddr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	received := make(chan struct{}, 1)
	observation, err := cc.Observe(ctx, "/oscore-cancel", func(*pool.Message) {
		select {
		case received <- struct{}{}:
		default:
		}
	})
	require.NoError(t, err)
	<-received

	require.ErrorContains(t, observation.Cancel(ctx), "unexpected return code")
	require.Zero(t, deregistrations.Load(), "the relay answered the first deregistration")
	require.NoError(t, observation.Cancel(ctx))
	require.Equal(t, int32(1), deregistrations.Load(), "the deregistration is repeated")
	require.NoError(t, observation.Cancel(ctx))
	require.Equal(t, int32(1), deregistrations.Load())
}
