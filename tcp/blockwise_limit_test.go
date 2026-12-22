package tcp

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRejectsBlock1BodyAboveConfiguredLimit(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var handlerCalls atomic.Int32
	s := NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Second*10),
		options.WithBlockwiseMaxReceiveBodySize(32),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls.Add(1)
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}),
	)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	require.NoError(t, writeBlockwiseCSM(cc))
	// The blocks of one transfer, as the peer sends them (RFC 7959 section 2.5).
	sendBlock := func(num int64, more bool) (codes.Code, uint32) {
		blockValue, errE := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		require.NoError(t, errE)
		req, errR := cc.NewPostRequest(ctx, "/upload", message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 16)))
		require.NoError(t, errR)
		defer cc.ReleaseMessage(req)
		req.SetToken(message.Token{0x01})
		req.SetOptionUint32(message.Block1, blockValue)
		resp, errD := cc.Do(req)
		require.NoError(t, errD)
		defer cc.ReleaseMessage(resp)
		size1, _ := resp.GetOptionUint32(message.Size1)
		return resp.Code(), size1
	}
	code, _ := sendBlock(0, true)
	require.Equal(t, codes.Continue, code)
	code, _ = sendBlock(1, true)
	require.Equal(t, codes.Continue, code)
	code, size1 := sendBlock(2, false)
	require.Equal(t, codes.RequestEntityTooLarge, code)
	require.Equal(t, uint32(32), size1, "4.13 must carry the limit in Size1 (RFC 7959 section 2.9.3)")
	require.Zero(t, handlerCalls.Load(), "oversized Block1 body must not reach the application")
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
	// blocks that carry Size2. The server answers /hello after its CSM, for
	// TCP sends block-wise only to a peer that announced it in CSM (RFC 8323
	// section 5.3.2).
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
				if errW := writeBlockwiseCSM(w.Conn()); errW != nil {
					t.Errorf("cannot write CSM: %v", errW)
				}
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
	clientOpts := []Option{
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

	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	s := NewServer(serverOpts...)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String(), clientOpts...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, writeBlockwiseCSM(cc))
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

// TestObserveRegistrationOversizedResponseFailsObserve checks that the
// Observe call whose registration is answered with a Block2 response over the
// limit of received responses returns ErrRequestEntityTooLarge at once, even
// without a deadline, so it does not hold its request slot, and ends the
// observation at the server.
func TestObserveRegistrationOversizedResponseFailsObserve(t *testing.T) {
	const limit = 1500
	deregistered := make(chan struct{}, 1)
	handler := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, err := r.Observe()
		if err != nil {
			// The request that follows the CSM of the client, answered
			// after the CSM of the server, as in testBlock2ResponseLimitWiring.
			if errW := writeBlockwiseCSM(w.Conn()); errW != nil {
				t.Errorf("cannot write CSM: %v", errW)
			}
			if errS := w.SetResponse(codes.Content, message.TextPlain, nil); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
			return
		}
		if observe == 1 {
			select {
			case deregistered <- struct{}{}:
			default:
			}
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("bye"))); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
			return
		}
		// The registration, answered in blocks whose Size2 exceeds the
		// limit of the client.
		if errS := w.SetResponse(codes.Content, message.AppOctets, &zeroBody{size: 4 * limit}); errS != nil {
			t.Errorf("cannot set response: %v", errS)
			return
		}
		w.Message().SetObserve(2)
	}
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	s := NewServer(
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(handler),
	)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String(),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(limit),
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, writeBlockwiseCSM(cc))
	hello, err := cc.Get(ctx, "/hello")
	require.NoError(t, err)
	cc.ReleaseMessage(hello)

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
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrRequestEntityTooLarge)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the rejection")
	}
	select {
	case <-deregistered:
	case <-ctx.Done():
		require.Fail(t, "the observation was not ended at the server")
	}
}

// rawBlockServerLimit is the limit of received responses of the client of
// dialRawBlockServer.
const rawBlockServerLimit = 4096

// dialRawBlockServer starts a server without block-wise, whose handler
// answers the requests of the client with handle, and returns a client with
// block-wise and the limit of received responses rawBlockServerLimit. The
// server answers the request that follows the CSM of the client with its own
// CSM, which offers block-wise, as in testBlock2ResponseLimitWiring, so
// handle builds the blocks of its responses itself.
func dialRawBlockServer(t *testing.T, handle func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message)) *client.Conn {
	t.Helper()
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := NewServer(options.WithBlockwise(false, blockwise.SZX1024, 5*time.Second), options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		if path, _ := r.Path(); path == "/hello" {
			if errW := writeBlockwiseCSM(w.Conn()); errW != nil {
				t.Errorf("cannot write CSM: %v", errW)
			}
			if errS := w.SetResponse(codes.Content, message.TextPlain, nil); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
			return
		}
		handle(w, r)
	}))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()
	t.Cleanup(func() {
		s.Stop()
		wg.Wait()
		assert.NoError(t, l.Close())
	})
	cc, err := Dial(l.Addr().String(),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithBlockwiseMaxReceiveResponseBodySize(rawBlockServerLimit),
	)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cc.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, writeBlockwiseCSM(cc))
	hello, err := cc.Get(ctx, "/hello")
	require.NoError(t, err)
	cc.ReleaseMessage(hello)
	return cc
}

// setRawBlock2 makes msg block num of 1024 bytes of value num, or of size
// bytes in the last block.
func setRawBlock2(t *testing.T, msg *pool.Message, num int64, more bool, size int) {
	t.Helper()
	blockValue, err := blockwise.EncodeBlockOption(blockwise.SZX1024, num, more)
	require.NoError(t, err)
	msg.SetOptionUint32(message.Block2, blockValue)
	msg.SetContentFormat(message.AppOctets)
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, size)))
}

// requestedBlock2 returns the number of the block that r, a request, asks
// for with its Block2 option, or -1 when it has none.
func requestedBlock2(r *pool.Message) int64 {
	value, err := r.GetOptionUint32(message.Block2)
	if err != nil {
		return -1
	}
	_, num, _, err := blockwise.DecodeBlockOption(value)
	if err != nil {
		return -1
	}
	return num
}

// writeNotification writes, on conn, a message with token and Observe that
// build sets up.
func writeNotification(t *testing.T, conn *client.Conn, token message.Token, observe uint32, build func(*pool.Message)) {
	t.Helper()
	msg := conn.AcquireMessage(conn.Context())
	defer conn.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(observe)
	build(msg)
	if err := conn.WriteMessage(msg); err != nil {
		t.Errorf("cannot write notification: %v", err)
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

// answerDeregistration answers a deregistration, which ends each test.
func answerDeregistration(t *testing.T, w *responsewriter.ResponseWriter[*client.Conn]) {
	if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("bye"))); errS != nil {
		t.Errorf("cannot set response: %v", errS)
	}
}

// TestObserveRegistrationOversizedNotificationDuringFirstResponse checks that
// a notification over the limit of received responses that arrives while the
// rest of the first response to the registration, which fits, is still being
// fetched, is dropped as any oversized notification, rather than refused as
// the first response: the first response completes and is delivered, and
// Observe succeeds.
func TestObserveRegistrationOversizedNotificationDuringFirstResponse(t *testing.T) {
	const limit = rawBlockServerLimit
	var token atomic.Value
	cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, errO := r.Observe()
		switch {
		case errO == nil && observe == 1:
			answerDeregistration(t, w)
		case errO == nil && observe == 0:
			// The first response, which fits, in two blocks.
			token.Store(append(message.Token{}, r.Token()...))
			w.Message().SetCode(codes.Content)
			w.Message().SetObserve(2)
			setRawBlock2(t, w.Message(), 0, true, 1024)
		default:
			// The request for the second block, on the token of a
			// continuation. A newer notification over the limit comes
			// before the block.
			writeNotification(t, w.Conn(), token.Load().(message.Token), 3, func(n *pool.Message) {
				setRawBlock2(t, n, 0, true, 1024)
				n.SetOptionUint32(message.Size2, 4*limit)
			})
			w.Message().SetCode(codes.Content)
			setRawBlock2(t, w.Message(), requestedBlock2(r), false, 100)
		}
	})
	observed, notifications := observeInBackground(t, cc)
	select {
	case errO := <-observed:
		require.NoError(t, errO)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return once its first response completes")
	}
	select {
	case body := <-notifications:
		require.True(t, bytes.Equal(append(bytes.Repeat([]byte{0}, 1024), bytes.Repeat([]byte{1}, 100)...), body), "body of %d bytes", len(body))
	case <-time.After(3 * time.Second):
		require.Fail(t, "the first response was not delivered")
	}
}

// TestObserveRegistrationRejectedResponseWithoutObserveFailsObserve checks
// that the Observe call whose registration is answered, without Observe, with
// a Block2 response that is rejected for another reason than its size, here a
// later block with another response code, returns the rejection at once, as a
// Do does, rather than waiting, without a deadline, for a notification that
// will not come.
func TestObserveRegistrationRejectedResponseWithoutObserveFailsObserve(t *testing.T) {
	cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, errO := r.Observe()
		switch {
		case errO == nil && observe == 1:
			answerDeregistration(t, w)
		case requestedBlock2(r) <= 0:
			w.Message().SetCode(codes.Content)
			setRawBlock2(t, w.Message(), 0, true, 1024)
		default:
			// The second block comes with another response code.
			w.Message().SetCode(codes.InternalServerError)
			setRawBlock2(t, w.Message(), requestedBlock2(r), false, 100)
		}
	})
	observed, notifications := observeInBackground(t, cc)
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
	var token atomic.Value
	cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, errO := r.Observe()
		switch {
		case errO == nil && observe == 1:
			answerDeregistration(t, w)
		case errO == nil && observe == 0:
			token.Store(append(message.Token{}, r.Token()...))
			w.Message().SetCode(codes.Content)
			w.Message().SetObserve(2)
			setRawBlock2(t, w.Message(), 0, true, 1024)
		default:
			// The request for the second block, on the token of a
			// continuation, is answered with 5.00, and then the next
			// notification, in one message, comes.
			failed := w.Conn().AcquireMessage(w.Conn().Context())
			defer w.Conn().ReleaseMessage(failed)
			failed.SetCode(codes.InternalServerError)
			failed.SetToken(r.Token())
			if errW := w.Conn().WriteMessage(failed); errW != nil {
				t.Errorf("cannot write response: %v", errW)
			}
			writeNotification(t, w.Conn(), token.Load().(message.Token), 3, func(n *pool.Message) {
				n.SetContentFormat(message.TextPlain)
				n.SetBody(bytes.NewReader([]byte("v2")))
			})
		}
	})
	observed, notifications := observeInBackground(t, cc)
	select {
	case errO := <-observed:
		require.NoError(t, errO)
	case <-time.After(3 * time.Second):
		require.Fail(t, "the notification must complete the registration")
	}
	select {
	case body := <-notifications:
		require.True(t, bytes.Equal([]byte("v2"), body), "body of %d bytes", len(body))
	case <-time.After(3 * time.Second):
		require.Fail(t, "the notification was not delivered")
	}
}

// TestObserveRegistrationOversizedNotificationThenFailedFirstResponse checks
// that a notification over the limit of received responses, dropped while the
// rest of the first response was fetched, ends the registration once the
// request for that rest fails for another reason: no response can complete
// the registration any longer.
func TestObserveRegistrationOversizedNotificationThenFailedFirstResponse(t *testing.T) {
	const limit = rawBlockServerLimit
	var token atomic.Value
	deregistered := make(chan struct{}, 1)
	cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, errO := r.Observe()
		switch {
		case errO == nil && observe == 1:
			select {
			case deregistered <- struct{}{}:
			default:
			}
			answerDeregistration(t, w)
		case errO == nil && observe == 0:
			token.Store(append(message.Token{}, r.Token()...))
			w.Message().SetCode(codes.Content)
			w.Message().SetObserve(2)
			setRawBlock2(t, w.Message(), 0, true, 1024)
		default:
			// The request for the second block, on the token of a
			// continuation: a newer notification over the limit comes
			// first, and then the request fails with 5.03.
			writeNotification(t, w.Conn(), token.Load().(message.Token), 3, func(n *pool.Message) {
				setRawBlock2(t, n, 0, true, 1024)
				n.SetOptionUint32(message.Size2, 4*limit)
			})
			w.Message().SetCode(codes.ServiceUnavailable)
		}
	})
	observed, notifications := observeInBackground(t, cc)
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrRequestEntityTooLarge)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the refusal of the oversized notification")
	}
	select {
	case <-deregistered:
	case <-time.After(3 * time.Second):
		require.Fail(t, "the observation was not ended at the server")
	}
	select {
	case body := <-notifications:
		require.Fail(t, "nothing must be delivered", "body of %d bytes", len(body))
	default:
	}
}

// TestObserveRegistrationRejectedLaterBlockRepeatingObserveFailsObserve
// checks that a response whose block 0 has no Observe is a response without
// Observe even when a later block repeats Observe: its rejection, here for
// another response code, ends the registration at once.
func TestObserveRegistrationRejectedLaterBlockRepeatingObserveFailsObserve(t *testing.T) {
	cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		observe, errO := r.Observe()
		switch {
		case errO == nil && observe == 1:
			answerDeregistration(t, w)
		case requestedBlock2(r) <= 0:
			w.Message().SetCode(codes.Content)
			setRawBlock2(t, w.Message(), 0, true, 1024)
		default:
			w.Message().SetCode(codes.InternalServerError)
			w.Message().SetObserve(2)
			setRawBlock2(t, w.Message(), requestedBlock2(r), false, 100)
		}
	})
	observed, _ := observeInBackground(t, cc)
	select {
	case errO := <-observed:
		require.ErrorIs(t, errO, blockwise.ErrBlock2ETagMismatch)
	case <-time.After(3 * time.Second):
		require.Fail(t, "Observe must return the rejection")
	}
}

// TestObserveRegistrationOversizedNotificationDuringResponseWithoutObserve
// checks that a notification over the limit of received responses that comes
// while the rest of a response without Observe is fetched, with the token of
// the registration, does not end the registration: that response completes
// it, or, when it is rejected, Observe returns the refusal.
func TestObserveRegistrationOversizedNotificationDuringResponseWithoutObserve(t *testing.T) {
	const limit = rawBlockServerLimit
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "response completes", true: "response is rejected"}[rejected], func(t *testing.T) {
			cc := dialRawBlockServer(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				observe, errO := r.Observe()
				switch {
				case errO == nil && observe == 1:
					answerDeregistration(t, w)
				case requestedBlock2(r) <= 0:
					w.Message().SetCode(codes.Content)
					setRawBlock2(t, w.Message(), 0, true, 1024)
				default:
					// The notification comes before the second block.
					writeNotification(t, w.Conn(), r.Token(), 4, func(n *pool.Message) {
						setRawBlock2(t, n, 0, true, 1024)
						n.SetOptionUint32(message.Size2, 4*limit)
					})
					w.Message().SetCode(codes.Content)
					if rejected {
						w.Message().SetCode(codes.InternalServerError)
					}
					setRawBlock2(t, w.Message(), requestedBlock2(r), false, 100)
				}
			})
			observed, notifications := observeInBackground(t, cc)
			select {
			case errO := <-observed:
				if rejected {
					require.ErrorIs(t, errO, blockwise.ErrRequestEntityTooLarge)
					require.ErrorIs(t, errO, blockwise.ErrBlock2ETagMismatch)
					return
				}
				require.NoError(t, errO)
			case <-time.After(3 * time.Second):
				require.Fail(t, "Observe must return once the response ends")
			}
			select {
			case body := <-notifications:
				require.True(t, bytes.Equal(append(bytes.Repeat([]byte{0}, 1024), bytes.Repeat([]byte{1}, 100)...), body), "body of %d bytes", len(body))
			case <-time.After(3 * time.Second):
				require.Fail(t, "the response was not delivered")
			}
		})
	}
}
