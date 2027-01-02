package udp_test

import (
	"bytes"
	"context"
	"io"
	"math"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dialOuterBlockwise starts a server with handler and returns a client of it.
// Both use OSCORE with Outer Block-wise and the limit maxPayloadSize.
func dialOuterBlockwise(t *testing.T, maxPayloadSize uint32, handler client.HandlerFunc) *client.Conn {
	t.Helper()
	_, address := startOSCOREUDPServer(t,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
		options.WithErrors(func(err error) { t.Log(err) }),
		options.WithHandlerFunc(handler),
	)
	cc, err := udp.Dial(address,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc
}

// outerBlockwisePeer writes datagrams to an OSCORE server, which has Outer
// Block-wise unless newOSCOREPeer started it.
type outerBlockwisePeer struct {
	t         *testing.T
	conn      net.Conn
	context   *oscore.Context
	messageID int32
}

func newOuterBlockwisePeer(t *testing.T, allowPlaintext bool, handler client.HandlerFunc, opts ...udpServer.Option) *outerBlockwisePeer {
	t.Helper()
	return newOSCOREPeer(t, allowPlaintext, handler, append(opts,
		options.WithOSCOREOuterBlockwise(),
		options.WithQBlockwise(options.QBlockwiseAuto),
	)...)
}

func newOSCOREPeer(t *testing.T, allowPlaintext bool, handler client.HandlerFunc, opts ...udpServer.Option) *outerBlockwisePeer {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	server := udp.NewServer(append([]udpServer.Option{
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", allowPlaintext)),
		options.WithErrors(func(err error) { t.Log(err) }),
		options.WithHandlerFunc(handler),
	}, opts...)...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	})
	conn, err := net.Dial("udp", listener.LocalAddr().String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	clientContext, _ := newUDPOSCOREContextPair(t, "client", "server")
	return &outerBlockwisePeer{t: t, conn: conn, context: clientContext}
}

func (p *outerBlockwisePeer) write(msg message.Message, typ message.Type) {
	p.t.Helper()
	p.messageID++
	msg.Type, msg.MessageID = typ, p.messageID
	buf := make([]byte, 1500)
	n, err := coder.DefaultCoder.Encode(msg, buf)
	require.NoError(p.t, err)
	_, err = p.conn.Write(buf[:n])
	require.NoError(p.t, err)
}

// exchange sends msg as a Confirmable message and returns its reply.
func (p *outerBlockwisePeer) exchange(msg message.Message) message.Message {
	p.t.Helper()
	p.write(msg, message.Confirmable)
	buf := make([]byte, 1500)
	require.NoError(p.t, p.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := p.conn.Read(buf)
	require.NoError(p.t, err)
	reply := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(buf[:n], &reply)
	require.NoError(p.t, err)
	require.Equal(p.t, p.messageID, reply.MessageID)
	return reply
}

func testBlockOption(t *testing.T, id message.OptionID, szx blockwise.SZX, num int64, more bool) message.Option {
	t.Helper()
	value, err := blockwise.EncodeBlockOption(szx, num, more)
	require.NoError(t, err)
	opts, _, err := message.Options{}.SetUint32(make([]byte, 4), id, value)
	require.NoError(t, err)
	return opts[0]
}

func withOption(msg message.Message, option message.Option) message.Message {
	msg.Options = slices.Clone(msg.Options).Add(option)
	return msg
}

// A body over the limit may be of any size, so its size alone refuses it.
func TestOSCOREOuterBlockwiseDoesNotReadOversizedBody(t *testing.T) {
	const maxPayloadSize = 512
	// Protection adds the code, the Content-Format option, the payload marker
	// and the tag.
	const largestBody = maxPayloadSize - (1 + 2 + 1 + 8)
	responses := map[string]struct {
		body io.ReadSeeker
		code codes.Code
	}{
		"/fits":     {body: bytes.NewReader(make([]byte, largestBody)), code: codes.Content},
		"/one-over": {body: &unreadableBody{t: t, size: largestBody + 1}, code: codes.RequestEntityTooLarge},
		"/huge":     {body: &unreadableBody{t: t, size: math.MaxInt64}, code: codes.RequestEntityTooLarge},
	}
	cc := dialOuterBlockwise(t, maxPayloadSize, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, err := r.Path()
		assert.NoError(t, err)
		assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, responses[path].body))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for path, want := range responses {
		response, err := cc.Get(ctx, path)
		require.NoError(t, err, path)
		require.Equal(t, want.code, response.Code(), path)
		require.False(t, oscore.IsUnprotectedProcessingError(response.Context()), path)
		cc.ReleaseMessage(response)
	}

	for _, body := range []io.ReadSeeker{
		&unreadableBody{t: t, size: maxPayloadSize + 1},
		// Only protection makes it too large.
		bytes.NewReader(make([]byte, maxPayloadSize)),
	} {
		request, err := cc.NewPostRequest(ctx, "/upload", message.AppOctets, body)
		require.NoError(t, err)
		_, err = cc.Do(request)
		require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
		require.ErrorIs(t, cc.WriteMessage(request), blockwise.ErrRequestEntityTooLarge)
		cc.ReleaseMessage(request)
	}
}

// The client gets a protected error instead of a response that cannot be
// protected.
func TestOSCOREOuterBlockwiseReplacesUnprotectableResponse(t *testing.T) {
	for _, test := range []struct {
		name         string
		requestSize  int
		responseSize int
		option       message.Option
		want         codes.Code
	}{
		{name: "Observe without a registration", option: message.Option{ID: message.Observe}, want: codes.InternalServerError},
		{name: "Proxy-Uri", option: message.Option{ID: message.ProxyURI, Value: []byte("coap://a")}, want: codes.InternalServerError},
		{name: "Hop-Limit", option: message.Option{ID: message.HopLimit, Value: []byte{0}}, want: codes.InternalServerError},
		{name: "request in blocks", requestSize: 4096, option: message.Option{ID: message.Observe}, want: codes.InternalServerError},
		{name: "too large for the cipher", responseSize: oscore.MaxUnfragmentedSize, option: message.Option{ID: message.MaxAge}, want: codes.RequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := dialOuterBlockwise(t, 2*oscore.MaxUnfragmentedSize, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 1+test.responseSize)), test.option))
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			response, err := cc.Post(ctx, "/", message.AppOctets, bytes.NewReader(make([]byte, 1+test.requestSize)))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, test.want, response.Code())
			require.False(t, oscore.IsUnprotectedError(response.Context()))
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Empty(t, body)
		})
	}
}

// An error that replaces a response follows the No-Response option of the request
// (RFC 7967), as any other response does.
func TestOSCORENoResponseSuppressesReplacementError(t *testing.T) {
	const noResponse4xx, noResponse5xx = 8, 16
	outerBlock := testBlockOption(t, message.Block2, blockwise.SZX1024, 0, false)
	unprotectable := message.Option{ID: message.HopLimit, Value: []byte{0}}
	for _, test := range []struct {
		name       string
		outer      bool
		limit      uint32
		size       int
		option     message.Option
		noResponse byte
		want       codes.Code
	}{
		{name: "unprotectable", option: unprotectable, noResponse: noResponse5xx},
		{name: "unprotectable, other class", option: unprotectable, noResponse: noResponse4xx, want: codes.InternalServerError},
		{name: "outer unprotectable", outer: true, limit: 512, option: unprotectable, noResponse: noResponse5xx},
		{name: "outer unprotectable, other class", outer: true, limit: 512, option: unprotectable, noResponse: noResponse4xx, want: codes.InternalServerError},
		{name: "outer too large for the cipher", outer: true, limit: 2 * oscore.MaxUnfragmentedSize, size: oscore.MaxUnfragmentedSize, noResponse: noResponse4xx},
		{name: "outer over the limit", outer: true, limit: 512, size: 513, noResponse: noResponse4xx},
		{name: "outer over the limit, other class", outer: true, limit: 512, size: 513, noResponse: noResponse5xx, want: codes.RequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			var handled atomic.Int32
			handler := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				handled.Add(1)
				if !r.HasOption(message.NoResponse) {
					assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
					return
				}
				var opts []message.Option
				if test.option.ID != 0 {
					opts = append(opts, test.option)
				}
				assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, test.size)), opts...))
			}
			var peer *outerBlockwisePeer
			if test.outer {
				peer = newOuterBlockwisePeer(t, false, handler, options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(test.limit))
			} else {
				peer = newOSCOREPeer(t, false, handler)
			}
			protect := func(token byte, inner ...message.Option) (message.Message, oscore.Exchange) {
				request, exchange, err := peer.context.ProtectRequest(message.Message{
					Code: codes.GET, Token: message.Token{token}, Options: inner,
				})
				require.NoError(t, err)
				if test.outer {
					request = withOption(request, outerBlock)
				}
				return request, exchange
			}
			noResponse := message.Option{ID: message.NoResponse, Value: []byte{test.noResponse}}

			request, exchange := protect(1, noResponse)
			reply := peer.exchange(request)
			require.Equal(t, message.Acknowledgement, reply.Type)
			if test.want != codes.Empty {
				response, err := peer.context.UnprotectResponse(reply, exchange)
				require.NoError(t, err)
				require.Equal(t, test.want, response.Code)
				return
			}
			require.Equal(t, codes.Empty, reply.Code)
			// A retransmission is acknowledged again, and not handled.
			peer.messageID--
			require.Equal(t, reply, peer.exchange(request))
			require.EqualValues(t, 1, handled.Load())

			// exchange fails if a response to the Non-confirmable request comes first.
			request, _ = protect(2, noResponse)
			peer.write(request, message.NonConfirmable)
			request, exchange = protect(3)
			response, err := peer.context.UnprotectResponse(peer.exchange(request), exchange)
			require.NoError(t, err)
			require.Equal(t, codes.Changed, response.Code)
			require.EqualValues(t, 3, handled.Load())
		})
	}
}
