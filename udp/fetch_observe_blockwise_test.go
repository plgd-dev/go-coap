package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The observer of a FETCH resource gets the whole body of each notification
// sent in blocks: it fetches the rest of a notification with Block2
// continuations (RFC 7959 section 2.6), whose responses are not notifications.
func TestFetchObserveNotificationInBlocksReachesTheObserverWhole(t *testing.T) {
	query := []byte(`{"q":1}`)
	registration := bytes.Repeat([]byte{'A'}, 40)
	notification := bytes.Repeat([]byte{'B'}, 40)

	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	notify := make(chan func(), 1)
	sd := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			obs, errO := r.Options().Observe()
			if r.Code() != codes.FETCH || errO != nil || obs != 0 || isBlock2Continuation(r) {
				return
			}
			cc := w.Conn()
			token := append(message.Token(nil), r.Token()...)
			select {
			case notify <- func() {
				msg := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(msg)
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetContentFormat(message.TextPlain)
				msg.SetObserve(3)
				msg.SetBody(bytes.NewReader(notification))
				assert.NoError(t, cc.WriteMessage(msg))
			}:
			default:
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(registration),
				message.Option{ID: message.Observe, Value: []byte{2}}))
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		wg.Wait()
	}()

	cc, err := udp.Dial(ld.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader(query))
	bodies := make(chan []byte, 8)
	obs, err := cc.DoObserve(req, func(r *pool.Message) {
		body, errR := r.ReadBody()
		assert.NoError(t, errR)
		bodies <- body
	})
	require.NoError(t, err)
	defer func() {
		cancelCtx, cancelCancel := context.WithTimeout(context.Background(), time.Second)
		defer cancelCancel()
		_ = obs.Cancel(cancelCtx)
	}()

	receive := func() []byte {
		select {
		case body := <-bodies:
			return body
		case <-ctx.Done():
			require.FailNow(t, "no notification")
			return nil
		}
	}
	require.Equal(t, registration, receive())
	(<-notify)()
	require.Equal(t, notification, receive())
}

func isBlock2Continuation(r *pool.Message) bool {
	block, err := r.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	_, num, _, err := blockwise.DecodeBlockOption(block)
	return err == nil && num > 0
}

// Two FETCH observations of one resource with different queries, from one
// client, each get the whole body of their own notifications. The client
// fetches the rest of a notification with Block2 continuations that carry a
// new token and no payload (RFC 7959 section 2.6), but the Request-Tag of the
// registration, which tells the server which observation they continue. The
// responses to the registrations are sent in blocks too.
func TestFetchObserveNotificationsOfTwoQueriesReachTheirObservers(t *testing.T) {
	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	type notifier struct {
		query  string
		notify func()
	}
	notifiers := make(chan notifier, 2)
	sd := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			obs, errO := r.Options().Observe()
			if r.Code() != codes.FETCH || errO != nil || obs != 0 || isBlock2Continuation(r) {
				return
			}
			query, errR := r.ReadBody()
			if errR != nil || len(query) == 0 {
				assert.Failf(t, "cannot read the query", "%v", errR)
				return
			}
			cc := w.Conn()
			token := append(message.Token(nil), r.Token()...)
			notification := bytes.Repeat(query, 40)
			notifiers <- notifier{query: string(query), notify: func() {
				msg := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(msg)
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetContentFormat(message.TextPlain)
				msg.SetObserve(3)
				msg.SetBody(bytes.NewReader(notification))
				assert.NoError(t, cc.WriteMessage(msg))
			}}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(bytes.Repeat(query, 32)),
				message.Option{ID: message.Observe, Value: []byte{2}}))
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		wg.Wait()
	}()

	relay := newContinuationRelay(t, ld.LocalAddr().String())
	cc, err := udp.Dial(relay.addr(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bodies := map[string]chan []byte{}
	for _, query := range []string{"x", "y"} {
		req, errR := cc.NewObserveRequest(ctx, "/records")
		require.NoError(t, errR)
		req.SetCode(codes.FETCH)
		req.SetContentFormat(message.TextPlain)
		req.SetBody(bytes.NewReader([]byte(query)))
		received := make(chan []byte, 8)
		bodies[query] = received
		obs, errO := cc.DoObserve(req, func(r *pool.Message) {
			body, errB := r.ReadBody()
			assert.NoError(t, errB)
			received <- body
		})
		cc.ReleaseMessage(req)
		require.NoError(t, errO)
		defer func() {
			cancelCtx, cancelCancel := context.WithTimeout(context.Background(), time.Second)
			defer cancelCancel()
			_ = obs.Cancel(cancelCtx)
		}()
		select {
		case body := <-received:
			require.Equal(t, bytes.Repeat([]byte(query), 32), body)
		case <-ctx.Done():
			require.FailNow(t, "no registration response")
		}
	}

	pending := make([]notifier, 0, 2)
	for range 2 {
		pending = append(pending, <-notifiers)
	}
	// Both notifications are in the server's cache before either is
	// continued: the relay holds the continuations until both are written,
	// and WriteMessage stores a notification before it sends its first block.
	relay.hold()
	for _, n := range pending {
		n.notify()
	}
	// The first continuation is held, so the server stored both
	// notifications before it gets any continuation. The client asks for the
	// rest of the second notification only once it has the first whole.
	require.Eventually(t, func() bool { return relay.heldContinuations() > 0 }, 5*time.Second, 10*time.Millisecond,
		"the relay holds a continuation")
	relay.release()
	for _, n := range pending {
		select {
		case body := <-bodies[n.query]:
			require.Equal(t, bytes.Repeat([]byte(n.query), 40), body)
		case <-ctx.Done():
			require.FailNowf(t, "no notification", "query %q", n.query)
		}
	}
}

// continuationRelay forwards datagrams between a client and a server. While
// it holds, it keeps the Block2 continuations the client sends, requests for
// a block other than the first, until release forwards them.
type continuationRelay struct {
	conn     net.PacketConn
	upstream *net.UDPConn
	mutex    sync.Mutex
	client   net.Addr
	holding  bool
	held     [][]byte
	// heldIDs are the message IDs of the held continuations: a
	// retransmission repeats one.
	heldIDs map[int32]struct{}
	// inspect, when set, gets every datagram before it is forwarded.
	inspect func(fromClient bool, datagram []byte)
}

func newContinuationRelay(t *testing.T, server string) *continuationRelay {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	serverAddr, err := net.ResolveUDPAddr("udp4", server)
	require.NoError(t, err)
	upstream, err := net.DialUDP("udp4", nil, serverAddr)
	require.NoError(t, err)
	r := &continuationRelay{conn: conn, upstream: upstream}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 2048)
		for {
			n, from, errR := conn.ReadFrom(buf)
			if errR != nil {
				return
			}
			r.fromClient(from, bytes.Clone(buf[:n]))
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 2048)
		for {
			n, errR := upstream.Read(buf)
			if errR != nil {
				return
			}
			r.mutex.Lock()
			client := r.client
			if r.inspect != nil {
				r.inspect(false, buf[:n])
			}
			r.mutex.Unlock()
			if client != nil {
				_, _ = conn.WriteTo(buf[:n], client)
			}
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = upstream.Close()
		wg.Wait()
	})
	return r
}

func (r *continuationRelay) addr() string {
	return r.conn.LocalAddr().String()
}

func (r *continuationRelay) fromClient(from net.Addr, datagram []byte) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.client = from
	if r.inspect != nil {
		r.inspect(true, datagram)
	}
	if id, ok := block2ContinuationID(datagram); r.holding && ok {
		r.held = append(r.held, datagram)
		r.heldIDs[id] = struct{}{}
		return
	}
	_, _ = r.upstream.Write(datagram)
}

// setInspect sets the function that gets every datagram. Its calls do not
// overlap.
func (r *continuationRelay) setInspect(inspect func(fromClient bool, datagram []byte)) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.inspect = inspect
}

func (r *continuationRelay) hold() {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.holding = true
	r.heldIDs = make(map[int32]struct{})
}

// heldContinuations returns how many continuations the relay holds, counting
// retransmissions once.
func (r *continuationRelay) heldContinuations() int {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return len(r.heldIDs)
}

// release forwards the held continuations and stops holding.
func (r *continuationRelay) release() {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.holding = false
	for _, datagram := range r.held {
		_, _ = r.upstream.Write(datagram)
	}
	r.held = nil
}

// block2ContinuationID returns the message ID of datagram when it is a FETCH
// Block2 continuation, a request for a block other than the first.
func block2ContinuationID(datagram []byte) (int32, bool) {
	// Decode keeps the options in the capacity of msg.Options.
	msg := message.Message{Options: make(message.Options, 0, 32)}
	if _, err := coder.DefaultCoder.Decode(datagram, &msg); err != nil || msg.Code != codes.FETCH {
		return 0, false
	}
	block, err := msg.Options.GetUint32(message.Block2)
	if err != nil {
		return 0, false
	}
	_, num, _, err := blockwise.DecodeBlockOption(block)
	return msg.MessageID, err == nil && num > 0
}

// The relay recognizes a FETCH Block2 continuation and nothing else.
func TestContinuationRelayRecognizesBlock2Continuations(t *testing.T) {
	encode := func(code codes.Code, num int64) []byte {
		msg := pool.NewMessage(context.Background())
		msg.SetCode(code)
		msg.SetType(message.Confirmable)
		msg.SetMessageID(7)
		msg.SetToken(message.Token{1, 2})
		require.NoError(t, msg.SetPath("/records"))
		require.NoError(t, msg.SetRequestTag([]byte("tag")))
		block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, false)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, block)
		data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		return data
	}
	id, ok := block2ContinuationID(encode(codes.FETCH, 1))
	require.True(t, ok)
	require.Equal(t, int32(7), id)
	_, ok = block2ContinuationID(encode(codes.FETCH, 0))
	require.False(t, ok, "a request for the first block")
	_, ok = block2ContinuationID(encode(codes.GET, 1))
	require.False(t, ok, "a GET")
}
