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
