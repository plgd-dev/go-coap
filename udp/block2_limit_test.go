package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// TestBlock2ResponseOverReceiveLimitFailsRequest checks that a response
// received in Block2 blocks is not reassembled beyond the limit of received
// responses: the request fails before the rest of the body is requested.
func TestBlock2ResponseOverReceiveLimitFailsRequest(t *testing.T) {
	const limit = 4096
	for _, tc := range []struct {
		name     string
		bodySize int
		wantErr  bool
	}{
		{name: "within limit", bodySize: limit},
		{name: "over limit", bodySize: 8 * limit, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			server := udp.NewServer(
				options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, tc.bodySize))); errS != nil {
						t.Errorf("cannot set response: %v", errS)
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
					require.Fail(t, "server did not stop")
				}
			}()

			cc, err := udp.Dial(listener.LocalAddr().String(),
				options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
				options.WithBlockwiseMaxReceiveResponseBodySize(limit),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			response, err := cc.Get(ctx, "/large")
			if !tc.wantErr {
				require.NoError(t, err)
				defer cc.ReleaseMessage(response)
				body, errR := response.ReadBody()
				require.NoError(t, errR)
				require.Len(t, body, tc.bodySize)
				return
			}
			// The request fails with the rejection, not with its deadline.
			require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
		})
	}
}

// zeroBody is a body of size zero bytes that is never held in memory, so a
// response can announce a Size2 above the default limit of received responses
// cheaply.
type zeroBody struct {
	size, off int64
}

func (z *zeroBody) Read(p []byte) (int, error) {
	if z.off >= z.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), z.size-z.off)
	clear(p[:n])
	z.off += n
	return int(n), nil
}

func (z *zeroBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += z.off
	case io.SeekEnd:
		offset += z.size
	default:
		return 0, errors.New("invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("negative offset")
	}
	z.off = offset
	return offset, nil
}

// TestBlock2ResponseLimitWiring checks that the limit of received responses,
// configured or the default one, applies to the requests of a client and to
// the requests that a server sends to a connected client.
func TestBlock2ResponseLimitWiring(t *testing.T) {
	const limit = 4096
	for _, tc := range []struct {
		name              string
		requesterIsServer bool
		limit             int64
		bodySize          int64
	}{
		{name: "client configured", limit: limit, bodySize: 8 * limit},
		{name: "server configured", requesterIsServer: true, limit: limit, bodySize: 8 * limit},
		{name: "client default", bodySize: config.DefaultBlockwiseMaxReceiveResponseBodySize + 1},
		{name: "server default", requesterIsServer: true, bodySize: config.DefaultBlockwiseMaxReceiveResponseBodySize + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testBlock2ResponseLimitWiring(t, tc.requesterIsServer, tc.limit, tc.bodySize)
		})
	}
}

func testBlock2ResponseLimitWiring(t *testing.T, requesterIsServer bool, limit, bodySize int64) {
	// A handler that answers /large with a body of bodySize, sent in Block2
	// blocks that carry Size2.
	handler := func(conns chan<- *client.Conn) func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
		return func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			path, err := r.Path()
			if err != nil {
				t.Errorf("cannot get path: %v", err)
				return
			}
			var body io.ReadSeeker
			if path == "/large" {
				body = &zeroBody{size: bodySize}
			} else if conns != nil {
				select {
				case conns <- w.Conn():
				default:
				}
			}
			if errS := w.SetResponse(codes.Content, message.AppOctets, body); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}
	}
	serverConns := make(chan *client.Conn, 1)
	serverOpts := []server.Option{
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(handler(serverConns)),
	}
	clientOpts := []udp.Option{
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(handler(nil)),
	}
	if limit > 0 {
		if requesterIsServer {
			serverOpts = append(serverOpts, options.WithBlockwiseMaxReceiveResponseBodySize(limit))
		} else {
			clientOpts = append(clientOpts, options.WithBlockwiseMaxReceiveResponseBodySize(limit))
		}
	}

	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(serverOpts...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(), clientOpts...)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hello, err := cc.Get(ctx, "/hello")
	require.NoError(t, err)
	cc.ReleaseMessage(hello)

	requester := cc
	if requesterIsServer {
		select {
		case requester = <-serverConns:
		case <-ctx.Done():
			require.Fail(t, "server did not see the client")
		}
	}
	start := time.Now()
	response, err := requester.Get(ctx, "/large")
	if err == nil {
		requester.ReleaseMessage(response)
	}
	// The request fails with the rejection, not with its deadline.
	require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
	require.Less(t, time.Since(start), 3*time.Second)
}

// rawUDPPeer is a CoAP endpoint made of a bare UDP socket, which sends the
// messages a test builds, as a peer that go-coap cannot be made to imitate.
type rawUDPPeer struct {
	conn      *net.UDPConn
	closeOnce sync.Once
}

func startRawUDPPeer(t *testing.T) *rawUDPPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	p := &rawUDPPeer{conn: conn}
	t.Cleanup(p.close)
	return p
}

func (p *rawUDPPeer) close() {
	p.closeOnce.Do(func() { _ = p.conn.Close() })
}

func (p *rawUDPPeer) addr() string {
	return p.conn.LocalAddr().String()
}

// read returns the next message the peer receives within timeout.
func (p *rawUDPPeer) read(timeout time.Duration) (*pool.Message, *net.UDPAddr, error) {
	if err := p.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, nil, err
	}
	buf := make([]byte, 1500)
	n, from, err := p.conn.ReadFromUDP(buf)
	if err != nil {
		return nil, nil, err
	}
	msg := pool.NewMessage(context.Background())
	if _, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err != nil {
		return nil, nil, err
	}
	return msg, from, nil
}

func (p *rawUDPPeer) write(msg *pool.Message, to *net.UDPAddr) error {
	datagram, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	_, err = p.conn.WriteToUDP(datagram, to)
	return err
}

// newRawMessage returns a 2.05 (Content) message.
func newRawMessage(typ message.Type, mid int32, token message.Token) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetType(typ)
	msg.SetCode(codes.Content)
	msg.SetMessageID(mid)
	msg.SetToken(token)
	return msg
}

// setRawBlock2 sets the Block2 option of msg to block num of 16 bytes, and
// the payload to 16 bytes.
func setRawBlock2(t *testing.T, msg *pool.Message, num int64, more bool) {
	t.Helper()
	blockValue, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	msg.SetOptionUint32(message.Block2, blockValue)
	msg.SetContentFormat(message.AppOctets)
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, 16)))
}

// TestBlock2ResponseWithoutSize2OverReceiveLimitFailsRequest checks that a
// response whose blocks carry no Size2 is rejected by the offset of the block
// that would exceed the limit of received responses, and that the request
// fails at once, not with its deadline.
func TestBlock2ResponseWithoutSize2OverReceiveLimitFailsRequest(t *testing.T) {
	// Blocks 0 and 1 fit, block 2 ends at offset 48.
	const limit = 40
	p := startRawUDPPeer(t)
	var requests atomic.Int32
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		// A resource without an end: every block has more blocks after it.
		for {
			req, from, err := p.read(10 * time.Second)
			if err != nil {
				return
			}
			if req.Code() != codes.GET {
				continue
			}
			requests.Add(1)
			var num int64
			if blockValue, errB := req.GetOptionUint32(message.Block2); errB == nil {
				_, num, _, errB = blockwise.DecodeBlockOption(blockValue)
				if errB != nil {
					t.Errorf("cannot decode Block2: %v", errB)
					return
				}
			}
			resp := newRawMessage(message.Acknowledgement, req.MessageID(), req.Token())
			blockValue, errE := blockwise.EncodeBlockOption(blockwise.SZX16, num, true)
			if errE != nil {
				t.Errorf("cannot encode Block2: %v", errE)
				return
			}
			resp.SetOptionUint32(message.Block2, blockValue)
			resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, 16)))
			if errW := p.write(resp, from); errW != nil {
				t.Errorf("cannot write block %v: %v", num, errW)
				return
			}
		}
	}()
	defer func() {
		p.close()
		<-peerDone
	}()

	cc, err := udp.Dial(p.addr(),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(limit),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	response, err := cc.Get(ctx, "/endless")
	if err == nil {
		cc.ReleaseMessage(response)
	}
	require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
	require.Less(t, time.Since(start), 3*time.Second, "the request must fail with the rejection, not with its deadline")
	require.Equal(t, int32(3), requests.Load(), "no block after the rejected one may be requested")
}

// TestObserveOversizedNotificationIsAcknowledgedAndDropped checks that a
// confirmable notification over the limit of received responses is reported
// to the error handler and dropped, but acknowledged, not reset, so the
// observation goes on and a later notification that fits is delivered.
func TestObserveOversizedNotificationIsAcknowledgedAndDropped(t *testing.T) {
	for _, tc := range []struct {
		name string
		// more sends the oversized notification as the first block of more.
		more bool
		// later makes the second block, fetched on the token of a
		// continuation, oversized, instead of the first.
		later bool
	}{
		{name: "first block", more: true},
		{name: "one block"},
		{name: "later block", more: true, later: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testObserveOversizedNotificationIsAcknowledgedAndDropped(t, tc.more, tc.later)
		})
	}
}

// testObserveOversizedNotificationIsAcknowledgedAndDropped sends an oversized
// notification; see TestObserveOversizedNotificationIsAcknowledgedAndDropped.
func testObserveOversizedNotificationIsAcknowledgedAndDropped(t *testing.T, more, later bool) {
	const limit = 64
	// The response to the request of a continuation is reported with the
	// token of the continuation.
	fetchesLater := later
	p := startRawUDPPeer(t)
	errs := make(chan error, 16)
	cc, err := udp.Dial(p.addr(),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(limit),
		options.WithErrors(func(err error) {
			select {
			case errs <- err:
			default:
			}
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	notifications := make(chan []byte, 8)
	type observeResult struct {
		obs interface{ Canceled() bool }
		err error
	}
	observed := make(chan observeResult, 1)
	go func() {
		obs, errO := cc.Observe(ctx, "/obs", func(n *pool.Message) {
			body, errR := n.ReadBody()
			if errR != nil {
				t.Errorf("cannot read notification: %v", errR)
			}
			notifications <- body
		})
		observed <- observeResult{obs: obs, err: errO}
	}()

	// The registration, answered with a notification in one block.
	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	observe, err := reg.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	token := reg.Token()
	resp := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	resp.SetObserve(2)
	resp.SetContentFormat(message.TextPlain)
	resp.SetBody(bytes.NewReader([]byte("v1")))
	require.NoError(t, p.write(resp, from))
	var result observeResult
	select {
	case result = <-observed:
	case <-ctx.Done():
		require.Fail(t, "the observation was not registered")
	}
	require.NoError(t, result.err)
	select {
	case body := <-notifications:
		require.Equal(t, []byte("v1"), body)
	case <-ctx.Done():
		require.Fail(t, "the first notification was not delivered")
	}

	// A confirmable notification whose Size2 exceeds the limit.
	const oversizedMID = 0x7001
	oversized := newRawMessage(message.Confirmable, oversizedMID, token)
	oversized.SetObserve(3)
	setRawBlock2(t, oversized, 0, more)
	if !later {
		oversized.SetOptionUint32(message.Size2, 4*limit)
	}
	require.NoError(t, p.write(oversized, from))
	var acknowledged bool
	for !acknowledged {
		reply, _, errR := p.read(5 * time.Second)
		require.NoError(t, errR)
		if later && reply.Code() == codes.GET {
			// The request for the second block, on the token of the
			// continuation, is answered with a block over the limit.
			require.NotEqual(t, token, reply.Token())
			second := newRawMessage(message.Acknowledgement, reply.MessageID(), reply.Token())
			second.SetObserve(3)
			setRawBlock2(t, second, 1, true)
			second.SetOptionUint32(message.Size2, 4*limit)
			require.NoError(t, p.write(second, from))
			later = false
			continue
		}
		require.Equal(t, message.Acknowledgement, reply.Type(), "an oversized notification must be acknowledged, not reset")
		require.Equal(t, int32(oversizedMID), reply.MessageID())
		require.Equal(t, codes.Empty, reply.Code())
		acknowledged = true
	}
	if later {
		// The ACK came before the request for the second block.
		req, _, errR := p.read(5 * time.Second)
		require.NoError(t, errR)
		require.Equal(t, codes.GET, req.Code())
		require.NotEqual(t, token, req.Token())
		second := newRawMessage(message.Acknowledgement, req.MessageID(), req.Token())
		second.SetObserve(3)
		setRawBlock2(t, second, 1, true)
		second.SetOptionUint32(message.Size2, 4*limit)
		require.NoError(t, p.write(second, from))
	}
	// Neither a request for the next block nor a deregistration follows.
	extra, _, err := p.read(200 * time.Millisecond)
	require.Error(t, err, "unexpected message %v", extra)
	require.False(t, result.obs.Canceled(), "the observation must go on")

	var reported error
	for reported == nil {
		select {
		case errR := <-errs:
			if errors.Is(errR, blockwise.ErrRequestEntityTooLarge) {
				reported = errR
				if !fetchesLater {
					// The report names the token of the observation.
					require.Contains(t, errR.Error(), fmt.Sprintf("token=%x", []byte(token)))
				}
			}
		case <-ctx.Done():
			require.Fail(t, "the oversized notification was not reported")
		}
	}

	// A later notification that fits is delivered.
	small := newRawMessage(message.NonConfirmable, 0x7002, token)
	small.SetObserve(4)
	small.SetContentFormat(message.TextPlain)
	small.SetBody(bytes.NewReader([]byte("v2")))
	require.NoError(t, p.write(small, from))
	select {
	case body := <-notifications:
		require.Equal(t, []byte("v2"), body, "the oversized notification must not be delivered")
	case <-ctx.Done():
		require.Fail(t, "the notification after the oversized one was not delivered")
	}
}

// TestObserveRequestOversizedSingleBlockResponseFailsDo checks that a Do of an
// Observe registration whose response comes in one Block2 block over the
// limit of received responses returns the rejection at once.
func TestObserveRequestOversizedSingleBlockResponseFailsDo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int64
		size2 uint32
	}{
		{name: "Size2 over limit", limit: 64, size2: 256},
		{name: "payload over limit", limit: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startRawUDPPeer(t)
			peerErr := make(chan error, 1)
			go func() {
				req, from, err := p.read(5 * time.Second)
				if err != nil {
					peerErr <- err
					return
				}
				resp := newRawMessage(message.Acknowledgement, req.MessageID(), req.Token())
				resp.SetObserve(2)
				blockValue, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
				if err != nil {
					peerErr <- err
					return
				}
				resp.SetOptionUint32(message.Block2, blockValue)
				if tc.size2 > 0 {
					resp.SetOptionUint32(message.Size2, tc.size2)
				}
				resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 16)))
				peerErr <- p.write(resp, from)
			}()

			cc, err := udp.Dial(p.addr(),
				options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
				options.WithBlockwiseMaxReceiveResponseBodySize(tc.limit),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := cc.NewGetRequest(ctx, "/obs")
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetObserve(0)
			start := time.Now()
			response, err := cc.Do(req)
			if err == nil {
				cc.ReleaseMessage(response)
			}
			require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
			require.Less(t, time.Since(start), 3*time.Second, "Do must fail with the rejection, not with its deadline")
			require.NoError(t, <-peerErr)
		})
	}
}

// TestObserveRegistrationOversizedResponseFailsObserve checks that the
// Observe call whose registration is answered with a Block2 response over the
// limit of received responses returns ErrRequestEntityTooLarge at once, even
// without a deadline, so it does not hold its request slot, and ends the
// observation at the server.
func TestObserveRegistrationOversizedResponseFailsObserve(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int64
		// size2 is the Size2 of the first block, none when zero.
		size2 uint32
		// more sends the first block as the first of more.
		more bool
		// later answers the request for the second block with a block over
		// the limit.
		later bool
		// noObserve answers without the Observe option.
		noObserve bool
	}{
		{name: "one block, Size2 over limit", limit: 64, size2: 256},
		{name: "one block, payload over limit", limit: 8},
		{name: "first block, Size2 over limit", limit: 64, size2: 256, more: true},
		{name: "later block over limit", limit: 64, more: true, later: true},
		{name: "without Observe, Size2 over limit", limit: 64, size2: 256, more: true, noObserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startRawUDPPeer(t)
			cc, err := udp.Dial(p.addr(),
				options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
				options.WithBlockwiseMaxReceiveResponseBodySize(tc.limit),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			observed := make(chan error, 1)
			go func() {
				// No deadline: only the refusal ends the registration.
				obs, errO := cc.Observe(context.Background(), "/obs", func(*pool.Message) {
					t.Error("the refused response must not be delivered")
				})
				if errO == nil && obs != nil {
					t.Error("Observe must not register the observation")
				}
				observed <- errO
			}()

			reg, from, err := p.read(5 * time.Second)
			require.NoError(t, err)
			require.Equal(t, codes.GET, reg.Code())
			token := reg.Token()
			resp := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
			if !tc.noObserve {
				resp.SetObserve(2)
			}
			setRawBlock2(t, resp, 0, tc.more)
			if tc.size2 > 0 {
				resp.SetOptionUint32(message.Size2, tc.size2)
			}
			require.NoError(t, p.write(resp, from))
			if tc.later {
				next, _, errR := p.read(5 * time.Second)
				require.NoError(t, errR)
				require.Equal(t, codes.GET, next.Code())
				second := newRawMessage(message.Acknowledgement, next.MessageID(), next.Token())
				second.SetObserve(2)
				setRawBlock2(t, second, 1, true)
				second.SetOptionUint32(message.Size2, 4*uint32(tc.limit))
				require.NoError(t, p.write(second, from))
			}
			select {
			case errO := <-observed:
				require.ErrorIs(t, errO, blockwise.ErrRequestEntityTooLarge)
			case <-time.After(3 * time.Second):
				require.Fail(t, "Observe must return the rejection")
			}

			// The observation is ended at the server.
			dereg, _, err := p.read(5 * time.Second)
			require.NoError(t, err)
			require.Equal(t, codes.GET, dereg.Code())
			require.Equal(t, token, dereg.Token())
			observe, err := dereg.Observe()
			require.NoError(t, err)
			require.Equal(t, uint32(1), observe)
			ack := newRawMessage(message.Acknowledgement, dereg.MessageID(), dereg.Token())
			ack.SetContentFormat(message.TextPlain)
			ack.SetBody(bytes.NewReader([]byte("bye")))
			require.NoError(t, p.write(ack, from))
		})
	}
}

// readUntil returns the next message the peer receives that match accepts,
// skipping others, such as retransmissions.
func (p *rawUDPPeer) readUntil(t *testing.T, match func(*pool.Message) bool) *pool.Message {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		msg, _, err := p.read(time.Until(deadline))
		require.NoError(t, err)
		if match(msg) {
			return msg
		}
	}
}

// observeInBackground calls Observe of cc on /obs without a deadline, so only
// a response or a refusal ends the registration, and returns the channel of
// its error and the channel of the bodies delivered to its callback.
func observeInBackground(t *testing.T, cc *client.Conn) (<-chan error, <-chan []byte) {
	t.Helper()
	observed := make(chan error, 1)
	notifications := make(chan []byte, 8)
	go func() {
		obs, errO := cc.Observe(context.Background(), "/obs", func(n *pool.Message) {
			body, errR := n.ReadBody()
			if errR != nil {
				t.Errorf("cannot read notification: %v", errR)
			}
			notifications <- body
		})
		if errO == nil && obs == nil {
			t.Error("Observe returned no observation and no error")
		}
		observed <- errO
	}()
	return observed, notifications
}

// TestObserveRegistrationOversizedNotificationDuringFirstResponse checks that
// a notification over the limit of received responses that arrives while the
// rest of the first response to the registration, which fits, is still being
// fetched, is dropped as any oversized notification, rather than refused as
// the first response: the first response completes and is delivered, and
// Observe succeeds.
func TestObserveRegistrationOversizedNotificationDuringFirstResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		// more sends the oversized notification as the first block of more.
		more bool
	}{
		{name: "first block of more", more: true},
		{name: "one block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const limit = 64
			p := startRawUDPPeer(t)
			cc, err := udp.Dial(p.addr(),
				options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
				options.WithBlockwiseMaxReceiveResponseBodySize(limit),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			observed, notifications := observeInBackground(t, cc)

			// The first response, which fits, in two blocks.
			reg, from, err := p.read(5 * time.Second)
			require.NoError(t, err)
			require.Equal(t, codes.GET, reg.Code())
			token := reg.Token()
			first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
			first.SetObserve(2)
			setRawBlock2(t, first, 0, true)
			require.NoError(t, p.write(first, from))

			// The request for the second block, on the token of a
			// continuation, is acknowledged; its block comes later.
			next := p.readUntil(t, func(m *pool.Message) bool {
				return m.Code() == codes.GET && !bytes.Equal(m.Token(), token)
			})
			require.NoError(t, p.write(newRawEmptyAck(next.MessageID()), from))

			// A newer confirmable notification over the limit, dropped but
			// acknowledged.
			const oversizedMID = 0x7101
			oversized := newRawMessage(message.Confirmable, oversizedMID, token)
			oversized.SetObserve(3)
			setRawBlock2(t, oversized, 0, tc.more)
			oversized.SetOptionUint32(message.Size2, 4*limit)
			require.NoError(t, p.write(oversized, from))
			ack := p.readUntil(t, func(m *pool.Message) bool {
				return m.Type() == message.Acknowledgement || m.Type() == message.Reset ||
					bytes.Equal(m.Token(), token)
			})
			require.Equal(t, message.Acknowledgement, ack.Type(), "unexpected message %v", ack)
			require.Equal(t, int32(oversizedMID), ack.MessageID())
			select {
			case errO := <-observed:
				require.Fail(t, "Observe must wait for the rest of its first response", "err=%v", errO)
			default:
			}

			// The second block completes the first response.
			const secondMID = 0x7102
			second := newRawMessage(message.Confirmable, secondMID, next.Token())
			setRawBlock2(t, second, 1, false)
			require.NoError(t, p.write(second, from))
			select {
			case errO := <-observed:
				require.NoError(t, errO)
			case <-time.After(3 * time.Second):
				require.Fail(t, "Observe must return once its first response completes")
			}
			select {
			case body := <-notifications:
				require.Equal(t, append(bytes.Repeat([]byte{0}, 16), bytes.Repeat([]byte{1}, 16)...), body)
			case <-time.After(3 * time.Second):
				require.Fail(t, "the first response was not delivered")
			}
		})
	}
}

// TestObserveRegistrationRejectedResponseWithoutObserveFailsObserve checks
// that the Observe call whose registration is answered, without Observe, with
// a Block2 response that is rejected for another reason than its size, here a
// later block with another response code, returns the rejection at once, as a
// Do does, rather than waiting, without a deadline, for a notification that
// will not come.
func TestObserveRegistrationRejectedResponseWithoutObserveFailsObserve(t *testing.T) {
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, notifications := observeInBackground(t, cc)

	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	token := reg.Token()
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))

	// The request for the second block, on the token of the registration,
	// is answered with a block of another response code.
	next := p.readUntil(t, func(m *pool.Message) bool { return m.Code() == codes.GET })
	require.Equal(t, token, next.Token())
	second := newRawMessage(message.Acknowledgement, next.MessageID(), next.Token())
	setRawBlock2(t, second, 1, false)
	second.SetCode(codes.InternalServerError)
	require.NoError(t, p.write(second, from))
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrBlock2ETagMismatch)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the rejection")
	}
	select {
	case body := <-notifications:
		require.Fail(t, "the rejected response must not be delivered", "body=%x", body)
	default:
	}
}

// TestObserveRegistrationNonSizeRejectionWaitsForNotification checks that a
// first response with Observe that is rejected for another reason than its
// size, here as the request for its rest is answered with an error, leaves
// the registration waiting: the server observes, and the next notification
// that fits completes the registration.
func TestObserveRegistrationNonSizeRejectionWaitsForNotification(t *testing.T) {
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(64),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, notifications := observeInBackground(t, cc)

	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	token := reg.Token()
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	first.SetObserve(2)
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))

	// The request for the second block, on the token of a continuation, is
	// acknowledged and then answered, confirmably, with 5.00.
	next := p.readUntil(t, func(m *pool.Message) bool {
		return m.Code() == codes.GET && !bytes.Equal(m.Token(), token)
	})
	require.NoError(t, p.write(newRawEmptyAck(next.MessageID()), from))
	const failedMID = 0x7201
	failed := newRawMessage(message.Confirmable, failedMID, next.Token())
	failed.SetCode(codes.InternalServerError)
	require.NoError(t, p.write(failed, from))
	ack := p.readUntil(t, func(m *pool.Message) bool {
		return m.Type() == message.Acknowledgement || m.Type() == message.Reset || bytes.Equal(m.Token(), token)
	})
	require.Equal(t, message.Acknowledgement, ack.Type(), "unexpected message %v", ack)
	require.Equal(t, int32(failedMID), ack.MessageID())
	select {
	case errO := <-observed:
		require.Fail(t, "Observe must wait for a notification", "err=%v", errO)
	default:
	}

	// The next notification, in one message, completes the registration.
	small := newRawMessage(message.NonConfirmable, 0x7202, token)
	small.SetObserve(3)
	small.SetContentFormat(message.TextPlain)
	small.SetBody(bytes.NewReader([]byte("v2")))
	require.NoError(t, p.write(small, from))
	select {
	case errO := <-observed:
		require.NoError(t, errO)
	case <-time.After(3 * time.Second):
		require.Fail(t, "the notification must complete the registration")
	}
	select {
	case body := <-notifications:
		require.Equal(t, []byte("v2"), body)
	case <-time.After(3 * time.Second):
		require.Fail(t, "the notification was not delivered")
	}
}

// newRawEmptyAck returns an empty acknowledgement of the message with mid.
func newRawEmptyAck(mid int32) *pool.Message {
	msg := newRawMessage(message.Acknowledgement, mid, nil)
	msg.SetCode(codes.Empty)
	return msg
}

// startFirstResponseTransfer answers the registration that cc sends to p with
// the first of two blocks of a response with Observe, which fits the limit of
// 64 bytes, acknowledges the request for the second block, on the token of a
// continuation, without answering it yet, and returns the address of cc, the
// token of the registration and the request for the second block.
func startFirstResponseTransfer(t *testing.T, p *rawUDPPeer) (*net.UDPAddr, message.Token, *pool.Message) {
	t.Helper()
	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	token := reg.Token()
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	first.SetObserve(2)
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))
	next := p.readUntil(t, func(m *pool.Message) bool {
		return m.Code() == codes.GET && !bytes.Equal(m.Token(), token)
	})
	require.NoError(t, p.write(newRawEmptyAck(next.MessageID()), from))
	return from, token, next
}

// writeAcknowledged writes the confirmable msg to cc at from and waits for
// its acknowledgement, so cc has processed msg.
func (p *rawUDPPeer) writeAcknowledged(t *testing.T, msg *pool.Message, from *net.UDPAddr) {
	t.Helper()
	require.Equal(t, message.Confirmable, msg.Type())
	require.NoError(t, p.write(msg, from))
	ack := p.readUntil(t, func(m *pool.Message) bool {
		return (m.Type() == message.Acknowledgement || m.Type() == message.Reset) && m.MessageID() == msg.MessageID()
	})
	require.Equal(t, message.Acknowledgement, ack.Type())
}

// newOversizedNotification returns a confirmable notification on token whose
// Size2 exceeds the limit of 64 bytes.
func newOversizedNotification(t *testing.T, mid int32, token message.Token) *pool.Message {
	oversized := newRawMessage(message.Confirmable, mid, token)
	oversized.SetObserve(3)
	setRawBlock2(t, oversized, 0, true)
	oversized.SetOptionUint32(message.Size2, 256)
	return oversized
}

// requireObserveRefused requires that Observe returns ErrRequestEntityTooLarge
// and that the observation is ended at the server.
func requireObserveRefused(t *testing.T, p *rawUDPPeer, observed <-chan error, token message.Token, from *net.UDPAddr) {
	t.Helper()
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrRequestEntityTooLarge)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the refusal of the oversized notification")
	}
	dereg := p.readUntil(t, func(m *pool.Message) bool {
		observe, err := m.Observe()
		return m.Code() == codes.GET && err == nil && observe == 1
	})
	require.Equal(t, token, dereg.Token())
	ack := newRawMessage(message.Acknowledgement, dereg.MessageID(), dereg.Token())
	ack.SetContentFormat(message.TextPlain)
	ack.SetBody(bytes.NewReader([]byte("bye")))
	require.NoError(t, p.write(ack, from))
}

// TestObserveRegistrationOversizedNotificationThenFailedFirstResponse checks
// that a notification over the limit of received responses, dropped while the
// rest of the first response was fetched, ends the registration once the
// request for that rest fails for another reason: no response can complete
// the registration any longer.
func TestObserveRegistrationOversizedNotificationThenFailedFirstResponse(t *testing.T) {
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(64),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, notifications := observeInBackground(t, cc)
	from, token, next := startFirstResponseTransfer(t, p)

	p.writeAcknowledged(t, newOversizedNotification(t, 0x7301, token), from)
	select {
	case errO := <-observed:
		require.Fail(t, "Observe must wait for the rest of its first response", "err=%v", errO)
	default:
	}
	// The request for the rest of the first response fails with 5.03.
	failed := newRawMessage(message.Confirmable, 0x7302, next.Token())
	failed.SetCode(codes.ServiceUnavailable)
	// The refusal ends Observe at once, so the deregistration may come before the
	// acknowledgement: it is not waited for.
	require.NoError(t, p.write(failed, from))
	requireObserveRefused(t, p, observed, token, from)
	select {
	case body := <-notifications:
		require.Fail(t, "nothing must be delivered", "body=%x", body)
	default:
	}
}

// TestObserveRegistrationOversizedNotificationAfterContinuationExpired checks
// that a continuation that expired, but that no cleanup removed yet, does not
// keep a notification over the limit of received responses from ending the
// registration.
func TestObserveRegistrationOversizedNotificationAfterContinuationExpired(t *testing.T) {
	const expiration = 500 * time.Millisecond
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(),
		options.WithBlockwise(true, blockwise.SZX16, expiration),
		options.WithBlockwiseMaxReceiveResponseBodySize(64),
		// No cleanup removes the expired continuation.
		options.WithPeriodicRunner(func(func(time.Time) bool) {}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, _ := observeInBackground(t, cc)
	from, token, _ := startFirstResponseTransfer(t, p)

	time.Sleep(2 * expiration)
	// The refusal ends Observe at once, so the deregistration may come before the
	// acknowledgement: it is not waited for.
	require.NoError(t, p.write(newOversizedNotification(t, 0x7401, token), from))
	requireObserveRefused(t, p, observed, token, from)
}

// TestObserveRegistrationUnverifiedRejectedResponseKeepsWaiting checks that a
// rejected block of a response without Observe that OSCORE has not verified
// yet, as a block with the OSCORE option of an Outer Block-wise transfer,
// does not end the registration: anyone who can send to the client with the
// token of the registration could have sent it. An authentic response still
// completes the registration.
func TestObserveRegistrationUnverifiedRejectedResponseKeepsWaiting(t *testing.T) {
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, _ := observeInBackground(t, cc)

	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	token := reg.Token()
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	first.SetOptionBytes(message.OSCORE, []byte{0x09, 0x01})
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))

	// The request for the second block is answered with a block of another
	// response code.
	next := p.readUntil(t, func(m *pool.Message) bool { return m.Code() == codes.GET })
	require.Equal(t, token, next.Token())
	second := newRawMessage(message.Acknowledgement, next.MessageID(), token)
	second.SetOptionBytes(message.OSCORE, []byte{0x09, 0x02})
	setRawBlock2(t, second, 1, false)
	second.SetCode(codes.InternalServerError)
	require.NoError(t, p.write(second, from))
	time.Sleep(300 * time.Millisecond)
	select {
	case errO := <-observed:
		require.Fail(t, "an unverified block must not end the registration", "err=%v", errO)
	default:
	}

	// An authentic response, without Observe, completes the registration.
	resp := newRawMessage(message.Confirmable, 0x7502, token)
	resp.SetContentFormat(message.TextPlain)
	resp.SetBody(bytes.NewReader([]byte("v1")))
	require.NoError(t, p.write(resp, from))
	select {
	case errO := <-observed:
		require.NoError(t, errO)
	case <-time.After(3 * time.Second):
		require.Fail(t, "the authentic response must complete the registration")
	}
}

// TestObserveRegistrationRejectedLaterBlockRepeatingObserveFailsObserve
// checks that a response whose block 0 has no Observe is a response without
// Observe even when a later block repeats Observe: its rejection, here for
// another response code, ends the registration at once.
func TestObserveRegistrationRejectedLaterBlockRepeatingObserveFailsObserve(t *testing.T) {
	p := startRawUDPPeer(t)
	cc, err := udp.Dial(p.addr(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	observed, _ := observeInBackground(t, cc)

	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	token := reg.Token()
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), token)
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))

	next := p.readUntil(t, func(m *pool.Message) bool { return m.Code() == codes.GET })
	require.Equal(t, token, next.Token())
	second := newRawMessage(message.Acknowledgement, next.MessageID(), next.Token())
	second.SetObserve(2)
	setRawBlock2(t, second, 1, false)
	second.SetCode(codes.InternalServerError)
	require.NoError(t, p.write(second, from))
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrBlock2ETagMismatch)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the rejection")
	}
}

// startResponseWithoutObserve answers the registration that cc sends to p with
// the first of two blocks of a response without Observe, which fits the limit
// of 64 bytes, acknowledges the request for the second block, which has the
// token of the registration, without answering it yet, and returns the address
// of cc and the token.
func startResponseWithoutObserve(t *testing.T, p *rawUDPPeer) (*net.UDPAddr, message.Token) {
	t.Helper()
	reg, from, err := p.read(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, codes.GET, reg.Code())
	first := newRawMessage(message.Acknowledgement, reg.MessageID(), reg.Token())
	setRawBlock2(t, first, 0, true)
	require.NoError(t, p.write(first, from))
	next := p.readUntil(t, func(m *pool.Message) bool {
		return m.Code() == codes.GET && m.HasOption(message.Block2)
	})
	require.Equal(t, reg.Token(), next.Token())
	require.NoError(t, p.write(newRawEmptyAck(next.MessageID()), from))
	return from, reg.Token()
}

// TestObserveRegistrationOversizedNotificationDuringResponseWithoutObserve
// checks that a notification over the limit of received responses that comes
// while the rest of a response without Observe is fetched, with the token of
// the registration, does not end the registration while that response may
// still complete it. When that response is rejected or expires, Observe
// returns the refusal at once.
func TestObserveRegistrationOversizedNotificationDuringResponseWithoutObserve(t *testing.T) {
	const (
		completes = "response completes"
		rejected  = "response is rejected"
		expires   = "response expires"
		// The cleanup did not remove the transfer yet when the notification comes.
		expired = "response expired before"
	)
	for _, name := range []string{completes, rejected, expires, expired} {
		t.Run(name, func(t *testing.T) {
			p := startRawUDPPeer(t)
			expiration := 5 * time.Second
			opts := []udp.Option{options.WithBlockwiseMaxReceiveResponseBodySize(64)}
			switch name {
			case expires:
				expiration = time.Second
				opts = append(opts, options.WithPeriodicRunner(func(f func(time.Time) bool) {
					go func() {
						for f(time.Now()) {
							time.Sleep(10 * time.Millisecond)
						}
					}()
				}))
			case expired:
				expiration = 500 * time.Millisecond
				opts = append(opts, options.WithPeriodicRunner(func(func(time.Time) bool) {}))
			}
			cc, err := udp.Dial(p.addr(), append(opts, options.WithBlockwise(true, blockwise.SZX16, expiration))...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			observed, notifications := observeInBackground(t, cc)
			from, token := startResponseWithoutObserve(t, p)

			if name == expired {
				time.Sleep(2 * expiration)
				// The refusal ends Observe at once, so the deregistration
				// may come before the acknowledgement: it is not waited for.
				require.NoError(t, p.write(newOversizedNotification(t, 0x7601, token), from))
				requireObserveRefused(t, p, observed, token, from)
				return
			}
			p.writeAcknowledged(t, newOversizedNotification(t, 0x7601, token), from)
			select {
			case errO := <-observed:
				require.Fail(t, "Observe must wait for the rest of the response", "err=%v", errO)
			default:
			}
			if name == expires {
				requireObserveRefused(t, p, observed, token, from)
				return
			}
			last := newRawMessage(message.NonConfirmable, 0x7602, token)
			setRawBlock2(t, last, 1, false)
			if name == rejected {
				last.SetCode(codes.InternalServerError)
				require.NoError(t, p.write(last, from))
				requireObserveRefused(t, p, observed, token, from)
				return
			}
			require.NoError(t, p.write(last, from))
			select {
			case errO := <-observed:
				require.NoError(t, errO)
			case <-time.After(3 * time.Second):
				require.Fail(t, "the response must complete the registration")
			}
			select {
			case body := <-notifications:
				require.Equal(t, append(bytes.Repeat([]byte{0}, 16), bytes.Repeat([]byte{1}, 16)...), body)
			case <-time.After(3 * time.Second):
				require.Fail(t, "the response was not delivered")
			}
		})
	}
}
