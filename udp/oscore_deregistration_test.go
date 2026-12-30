package udp_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/oscorederegistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// plainPath is the path of a resource that is requested in plaintext.
const plainPath = "/plain"

// The deregistration of an observation is protected with the context that
// protected its registration, in every message it is sent in.
func TestOSCOREUDPDeregistrationUsesContextOfRegistration(t *testing.T) {
	// A body of 5 blocks, and a response of 2.
	body, response := bytes.Repeat([]byte("q"), 300), bytes.Repeat([]byte("r"), 100)
	for _, test := range []struct {
		name string
		cfg  oscorederegistration.Config
	}{
		{name: "GET", cfg: oscorederegistration.Config{
			Response: response, Messages: 2,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, false),
		}},
		{name: "FETCH in Block1 blocks", cfg: oscorederegistration.Config{
			Body: body, Response: response, Messages: 6,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, false),
		}},
		{name: "FETCH with Outer Block-wise", cfg: oscorederegistration.Config{
			Body: body, Response: response, Messages: 6,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, true),
		}},
		{name: "GET with a response in Q-Block2 blocks", cfg: oscorederegistration.Config{
			Response: response, Messages: 1,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseOnly, false),
		}},
		{name: "FETCH in Q-Block1 blocks", cfg: oscorederegistration.Config{
			Body: body, Messages: 5,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseOnly, false),
		}},
	} {
		t.Run(test.name, func(t *testing.T) { oscorederegistration.Run(t, test.cfg) })
	}
}

func startOSCOREDeregistrationUDP(clientQBlock options.QBlockwiseMode, outerBlockwise bool) oscorederegistration.Transport {
	return func(t *testing.T, peer *oscorederegistration.Peer, serverProcessor, clientProcessor *oscore.Processor) oscorederegistration.Conn {
		listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
		require.NoError(t, err)
		serverQBlock := options.QBlockwiseDisabled
		if clientQBlock != options.QBlockwiseDisabled {
			serverQBlock = options.QBlockwiseAuto
		}
		serverOptions := []udpServer.Option{
			options.WithOSCORE(serverProcessor),
			options.WithQBlockwise(serverQBlock),
			options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
			options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
				peer.Monitor(req)
				return false, nil
			}),
			options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				oscorederegistration.Handle(t, peer, w, req)
			}),
		}
		clientOptions := []udp.Option{
			options.WithOSCORE(clientProcessor),
			options.WithQBlockwise(clientQBlock),
			options.WithErrors(func(err error) {
				// A lost response would only be asked for again.
				if errors.Is(err, oscore.ErrNoSecurityContext) {
					t.Errorf("the client dropped a response: %v", err)
				}
			}),
			options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		}
		if outerBlockwise {
			serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
			clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
		}
		server := udp.NewServer(serverOptions...)
		serverDone := make(chan error, 1)
		go func() { serverDone <- server.Serve(listener) }()
		t.Cleanup(func() {
			server.Stop()
			select {
			case serverErr := <-serverDone:
				require.NoError(t, serverErr)
			case <-time.After(5 * time.Second):
				require.Fail(t, "UDP server did not stop")
			}
		})
		cc, err := udp.Dial(listener.LocalAddr().String(), clientOptions...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc
	}
}

// firstPayloadRelay forwards datagrams between a client and a server. Once
// armed, it drops the next piggybacked response, which carries the first
// payload of a Q-Block2 body, or, when after is set, forwards it only after
// that many other messages of the server.
type firstPayloadRelay struct {
	conn     net.PacketConn
	upstream *net.UDPConn
	after    int

	mutex  sync.Mutex
	client net.Addr
	armed  bool
	taken  bool
	held   []byte
	others int
}

func newFirstPayloadRelay(t *testing.T, server string, after int) *firstPayloadRelay {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	serverAddr, err := net.ResolveUDPAddr("udp4", server)
	require.NoError(t, err)
	upstream, err := net.DialUDP("udp4", nil, serverAddr)
	require.NoError(t, err)
	r := &firstPayloadRelay{conn: conn, upstream: upstream, after: after}
	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 2048)
		for {
			n, from, errR := conn.ReadFrom(buf)
			if errR != nil {
				return
			}
			r.mutex.Lock()
			r.client = from
			r.mutex.Unlock()
			_, _ = upstream.Write(buf[:n])
		}
	})
	wg.Go(func() {
		buf := make([]byte, 2048)
		for {
			n, errR := upstream.Read(buf)
			if errR != nil {
				return
			}
			r.fromServer(bytes.Clone(buf[:n]))
		}
	})
	t.Cleanup(func() {
		_ = conn.Close()
		_ = upstream.Close()
		wg.Wait()
	})
	return r
}

func (r *firstPayloadRelay) fromServer(datagram []byte) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	msg := message.Message{Options: make(message.Options, 0, 16)}
	_, err := coder.DefaultCoder.Decode(datagram, &msg)
	response := r.armed && err == nil && msg.Code != codes.Empty
	if response && !r.taken && msg.Type == message.Acknowledgement {
		r.taken = true
		r.held = datagram
		return
	}
	_, _ = r.conn.WriteTo(datagram, r.client)
	if response && r.taken {
		if r.others++; r.others == r.after {
			_, _ = r.conn.WriteTo(r.held, r.client)
		}
	}
}

func (r *firstPayloadRelay) arm() {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.armed = true
}

func (r *firstPayloadRelay) tookFirstPayload() bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.taken
}

// The first payload of a Q-Block2 response to a deregistration comes in the
// acknowledgement, the others in messages of their own, so the one with the
// last block can arrive before it. Cancel gets the whole response, and the
// token is free afterwards.
func TestOSCOREUDPDeregistrationQBlock2FirstPayloadLate(t *testing.T) {
	for _, test := range []struct {
		name string
		size int
		// after is the number of messages that overtake the first payload,
		// or 0 when it is lost.
		after int
	}{
		{name: "2 payloads, overtaken", size: 100, after: 1},
		{name: "2 payloads, lost", size: 100},
		{name: "8 payloads, overtaken", size: 500, after: 7},
		{name: "8 payloads, lost", size: 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			testDeregistrationFirstPayloadLate(t, bytes.Repeat([]byte("r"), test.size), test.after)
		})
	}
}

func testDeregistrationFirstPayloadLate(t *testing.T, response []byte, after int) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{serverContext}, PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{clientContext},
		PlaintextAllowlist: func(request message.Message) bool {
			path, errP := request.Options.Path()
			return errP == nil && path == plainPath
		},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	server := udp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			body := []byte("state")
			observe, errO := req.Observe()
			if errO == nil && observe == 1 {
				body = response
			}
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			if errO == nil && observe == 0 {
				w.Message().SetObserve(2)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	})
	relay := newFirstPayloadRelay(t, listener.LocalAddr().String(), after)
	cc, err := udp.Dial(relay.conn.LocalAddr().String(),
		options.WithOSCORE(clientProcessor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	newRequest := func(path string) *pool.Message {
		req := cc.AcquireMessage(ctx)
		req.SetCode(codes.GET)
		req.SetToken(message.Token("observed"))
		require.NoError(t, req.SetPath(path))
		return req
	}
	registration := newRequest("/observed")
	defer cc.ReleaseMessage(registration)
	registration.SetObserve(0)
	obs, err := cc.DoObserve(registration, func(*pool.Message) {})
	require.NoError(t, err)

	relay.arm()
	require.NoError(t, obs.Cancel(ctx))
	require.True(t, relay.tookFirstPayload())

	plain := newRequest(plainPath)
	defer cc.ReleaseMessage(plain)
	resp, err := cc.Do(plain)
	require.NoError(t, err, "the exchange of the deregistration was kept")
	cc.ReleaseMessage(resp)
}
