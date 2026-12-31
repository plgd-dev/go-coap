package client

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A separate response to an earlier request that is committed only after
// another response completed that request, and the peer reused its token, does
// not replace the state of the later request: when the response to that one is
// then certainly not sent, it still waits for its answer.
func TestOSCORELateSeparateResponseKeepsLaterRequestUndoable(t *testing.T) {
	const key = "t"
	for _, test := range []struct {
		name string
		// earlier and later are the Observe values of the requests, -1 for
		// none.
		earlier, later int
		// want is the state of the token once the later request is answered.
		want protectedtokens.State
	}{
		{name: "request, later request", earlier: -1, later: -1, want: protectedtokens.Answered},
		{name: "request, later registration", earlier: -1, later: 0, want: protectedtokens.Unknown},
		{name: "deregistration, later registration", earlier: 1, later: 0, want: protectedtokens.Unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			earlier := notSentTestPendingOf(t, peer, server, test.earlier)
			earlier.binding.arrival = 1
			later := notSentTestPendingOf(t, peer, server, test.later)
			later.binding.arrival = 2
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			remember := func(pending udpPendingOSCOREResponse) {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				cc.protectedTokensLocked().SetPending(key, pending, time.Now())
			}
			state := func() (protectedtokens.State, udpPendingOSCOREResponse) {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				return cc.protectedTokensLocked().Get(key, time.Now())
			}
			// The late response is protected, and pauses before it is
			// committed.
			remember(earlier)
			late := newNotSentTestResponse(-1)
			plain, err := udpPoolMessageToOSCOREMessage(late)
			require.NoError(t, err)
			protected, err := server.ProtectResponseWithPartialIV(plain, earlier.binding.exchange)
			require.NoError(t, err)
			// The earlier request ends meanwhile, and a later one is answered.
			cc.endPendingOSCOREResponse(message.Token(key), earlier.binding.exchange, true)
			remember(later)
			notSent, err := cc.protectObservationResponse(newNotSentTestResponse(test.later))
			require.NoError(t, err)

			_, err = cc.commitSeparateResponse(late, protected, key, earlier)
			require.ErrorIs(t, err, oscore.ErrOSCORERequired)
			require.False(t, late.HasOption(message.OSCORE), "a refused response is left as it is")
			current, _ := state()
			require.Equal(t, test.want, current)

			notSent()
			current, record := state()
			require.Equal(t, protectedtokens.Pending, current, "the later request waits for its answer again")
			require.Equal(t, later.binding.exchange, record.binding.exchange)
			_, err = cc.protectObservationResponse(newNotSentTestResponse(test.later))
			require.NoError(t, err)
			current, _ = state()
			require.Equal(t, test.want, current)
		})
	}
}

// The exchange of a Q-Block request protects more than one response, so two
// separate responses to it may be written at once: the one committed last does
// not take the token from a later request.
func TestOSCORELateSeparateResponseToQBlockRequest(t *testing.T) {
	const key = "t"
	peer, server, processor := newNotSentTestContexts(t)
	protectedRequest, _, err := peer.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token(key), Options: message.Options{{ID: message.QBlock2, Value: []byte{}}},
	})
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(protectedRequest)
	require.NoError(t, err)
	earlier := udpPendingOSCOREResponse{binding: udpOSCORERequestContext{context: server, exchange: exchange, arrival: 1}}
	later := notSentTestPendingOf(t, peer, server, -1)
	later.binding.arrival = 2
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	remember := func(pending udpPendingOSCOREResponse) {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.protectedTokensLocked().SetPending(key, pending, time.Now())
	}
	remember(earlier)
	late := newNotSentTestResponse(-1)
	plain, err := udpPoolMessageToOSCOREMessage(late)
	require.NoError(t, err)
	protected, err := server.ProtectResponseWithPartialIV(plain, exchange)
	require.NoError(t, err)
	_, err = cc.protectObservationResponse(newNotSentTestResponse(-1))
	require.NoError(t, err, "another response answers the earlier request")
	remember(later)
	notSent, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
	require.NoError(t, err)
	_, err = cc.commitSeparateResponse(late, protected, key, earlier)
	require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	notSent()
	_, err = cc.protectObservationResponse(newNotSentTestResponse(-1))
	require.NoError(t, err, "the later request is answered again")
}

// hookedBody is a body that calls hook when it is read first.
type hookedBody struct {
	io.ReadSeeker
	hook func()
	// sizeHook runs once when the size of the body is asked for, and
	// not when it is read.
	sizeHook func()
}

func (b *hookedBody) Seek(offset int64, whence int) (int64, error) {
	if hook := b.sizeHook; hook != nil && whence == io.SeekEnd {
		b.sizeHook = nil
		hook()
	}
	return b.ReadSeeker.Seek(offset, whence)
}

func (b *hookedBody) Read(p []byte) (int, error) {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	return b.ReadSeeker.Read(p)
}

// A response in Block-wise blocks whose transfer is stored for one OSCORE
// identity is not sent to another one, which could not fetch the rest. It may
// be written again, as nothing was sent. It is stored for the peer whose
// request it answers, whatever context it is written with, and only that peer
// gets the rest.
func TestOSCOREBlockwiseResponseOfAnotherIdentityNotSent(t *testing.T) {
	newContext := func(peer, sender, recipient string) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("block-wise identity test of " + peer),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return securityContext
	}
	const key = "t"
	big := bytes.Repeat([]byte{7}, 3000)
	for _, test := range []struct {
		name string
		// observed tells that the token is that of an observation rather than
		// of a request that waits for its answer.
		observed bool
		// notification gives the response an Observe option: without it, it
		// ends the observation.
		notification bool
		// code is the code of the response, 2.05 when it is not set.
		code codes.Code
		body []byte
		// staleContext writes the response with the context of the request
		// of the first peer, rather than changing the request meanwhile.
		staleContext bool
		sent         bool
		// stored tells that the rest of the response is served to the second
		// peer from the stored transfer.
		stored bool
	}{
		{name: "final notification, registered by another peer meanwhile", observed: true, body: big},
		{name: "separate response, request of another peer meanwhile", body: big},
		{name: "final notification with the context of another peer", observed: true, body: big, staleContext: true, sent: true, stored: true},
		{name: "separate response with the context of another peer", body: big, staleContext: true, sent: true, stored: true},
		{name: "final notification 2.00", observed: true, code: codes.ResponseClassMin, body: big, staleContext: true, sent: true, stored: true},
		{name: "separate response 2.00", code: codes.ResponseClassMin, body: big, staleContext: true, sent: true, stored: true},
		{name: "in one message", body: []byte("small"), staleContext: true, sent: true},
		{name: "notification, registered by another peer meanwhile", observed: true, notification: true, body: big},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverA, serverB := newContext("A", "server", "clientA"), newContext("B", "server", "clientB")
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverA, serverB}})
			require.NoError(t, err)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			handled := 0
			cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { handled++ }
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			written := func() int {
				session.mu.Lock()
				defer session.mu.Unlock()
				return len(session.written)
			}
			requestObserve := -1
			if test.observed {
				requestObserve = 0
			}
			clientA, clientB := newContext("A", "clientA", "server"), newContext("B", "clientB", "server")
			requestA, exchangeA := notSentTestExchangeOf(t, clientA, serverA, requestObserve)
			requestB, exchangeB := notSentTestExchangeOf(t, clientB, serverB, requestObserve)
			own := func(pending udpPendingOSCOREResponse) {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				if test.observed {
					cc.storeObservationLocked(key, pending.binding)
					return
				}
				cc.protectedTokensLocked().SetPending(key, pending, time.Now())
			}
			write := func(ctx context.Context, hook func()) error {
				resp := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(resp)
				resp.SetCode(cmp.Or(test.code, codes.Content))
				resp.SetToken(message.Token(key))
				resp.SetType(message.NonConfirmable)
				if test.notification {
					resp.SetObserve(2)
				}
				resp.SetBody(&hookedBody{ReadSeeker: bytes.NewReader(test.body), hook: hook})
				return cc.WriteMessage(resp)
			}
			// The response is for the second peer: the first one cannot read it.
			requireForSecondPeer := func() {
				t.Helper()
				require.Equal(t, 1, written())
				session.mu.Lock()
				outer, errO := udpPoolMessageToOSCOREMessage(session.written[0])
				session.mu.Unlock()
				require.NoError(t, errO)
				_, errA := clientA.UnprotectResponse(outer, exchangeA)
				require.Error(t, errA)
				plain, errB := clientB.UnprotectResponse(outer, exchangeB)
				require.NoError(t, errB)
				require.Equal(t, cmp.Or(test.code, codes.Content), plain.Code)
				require.Equal(t, test.body[:min(len(test.body), 1024)], plain.Payload)
			}
			if test.staleContext {
				own(requestB)
				err = write(oscore.ContextWithRequestInfo(context.Background(), serverA.RequestInfo()), nil)
			} else {
				own(requestA)
				err = write(context.Background(), func() { own(requestB) })
			}
			if test.sent {
				require.NoError(t, err)
				requireForSecondPeer()
				if test.stored {
					continuationA := receiveContinuation(t, cc, clientA, key)
					require.Equal(t, 1, handled, "the transfer is not served to the peer of the context")
					require.Equal(t, 1, written())
					continuationB := receiveContinuation(t, cc, clientB, key)
					require.Equal(t, 1, handled, "the transfer is served to the peer that the response is protected for")
					require.Equal(t, 2, written())
					session.mu.Lock()
					outer, errO := udpPoolMessageToOSCOREMessage(session.written[1])
					session.mu.Unlock()
					require.NoError(t, errO)
					_, errA := clientA.UnprotectResponse(outer, continuationA)
					require.Error(t, errA)
					rest, errB := clientB.UnprotectResponse(outer, continuationB)
					require.NoError(t, errB)
					require.Equal(t, cmp.Or(test.code, codes.Content), rest.Code)
					require.Equal(t, test.body[1024:2048], rest.Payload)
				}
				return
			}
			require.ErrorIs(t, err, observationidentity.ErrAmbiguousToken)
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			require.NotErrorIs(t, err, oscore.ErrOSCORERequired, "the response may be written again")
			require.Zero(t, written())
			require.NoError(t, write(context.Background(), nil))
			requireForSecondPeer()
		})
	}
}

// A final notification of a FETCH observation that was certainly not sent
// leaves the observation as it was: the next notification is sent, and its
// blocks can be retrieved with another token.
func TestOSCOREFinalFetchNotificationNotSentKeepsRegistration(t *testing.T) {
	for _, code := range []codes.Code{codes.Content, codes.ResponseClassMin} {
		t.Run(code.String(), func(t *testing.T) { testFinalFetchNotificationNotSent(t, code) })
	}
}

// testFinalFetchNotificationNotSent answers the registration and sends the
// notifications with successCode.
func testFinalFetchNotificationNotSent(t *testing.T, successCode codes.Code) {
	t.Helper()
	const key = "t"
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	handled := 0
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handled++
		assert.NoError(t, w.SetResponse(successCode, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	written := func() int {
		session.mu.Lock()
		defer session.mu.Unlock()
		return len(session.written)
	}
	receive := func(token string, option message.Option, payload []byte) oscore.Exchange {
		protected, exchange, err := peer.ProtectRequest(message.Message{
			Code: codes.FETCH, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(token),
			Options: message.Options{option}, Payload: payload,
		})
		require.NoError(t, err)
		request := cc.AcquireMessage(context.Background())
		request.SetMessage(protected)
		datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
		cc.ProcessReceivedMessage(request)
		return exchange
	}
	write := func(ctx context.Context, code codes.Code, observe int, fill byte) error {
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(code)
		resp.SetToken(message.Token(key))
		resp.SetType(message.NonConfirmable)
		if observe >= 0 {
			resp.SetObserve(uint32(observe))
		}
		resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 3000)))
		return cc.WriteMessage(resp)
	}
	receive(key, message.Option{ID: message.Observe, Value: []byte{}}, []byte("query"))
	require.Equal(t, 1, handled)
	require.Equal(t, 1, written())
	notSent := &requestnotsent.Error{Err: context.Canceled}
	session.setWriteError(notSent)
	require.ErrorIs(t, write(context.Background(), codes.NotFound, -1, 6), notSent)
	session.setWriteError(nil)
	require.NoError(t, write(context.Background(), successCode, 2, 7))
	require.Equal(t, 2, written())
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	value := make([]byte, 4)
	n, err := message.EncodeUint32(value, block)
	require.NoError(t, err)
	exchange := receive("u", message.Option{ID: message.Block2, Value: value[:n]}, nil)
	require.Equal(t, 1, handled)
	require.Equal(t, 3, written())
	session.mu.Lock()
	outer, err := udpPoolMessageToOSCOREMessage(session.written[2])
	session.mu.Unlock()
	require.NoError(t, err)
	plain, err := peer.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.Equal(t, successCode, plain.Code, "the continuation is served from the notification")
	require.Equal(t, bytes.Repeat([]byte{7}, 1024), plain.Payload)
}

// receiveContinuation lets cc handle a request of peer with token for the
// second block of a response. It returns the exchange with which peer
// unprotects the response.
func receiveContinuation(t *testing.T, cc *Conn, peer *oscore.Context, token string) oscore.Exchange {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	plain := pool.NewMessage(context.Background())
	require.NoError(t, plain.SetPath("/observe"))
	plain.SetOptionUint32(message.Block2, block)
	protected, exchange, err := peer.ProtectRequest(message.Message{
		Code: codes.GET, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(token), Options: plain.Options(),
	})
	require.NoError(t, err)
	request := cc.AcquireMessage(context.Background())
	request.SetMessage(protected)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
	cc.ProcessReceivedMessage(request)
	return exchange
}

// A continuation served before the first block of its response is found not
// sent is a later request with the token when it has the token of the
// response: the response then counts as sent, and is refused when written
// again. One with another token leaves the request waiting for its answer.
func TestOSCOREBlockwiseResponseNotSentAfterContinuation(t *testing.T) {
	for _, test := range []struct {
		name    string
		token   string
		refused bool
	}{
		{name: "same token", token: "t", refused: true},
		{name: "another token", token: "u"},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			cc.oscoreMu.Lock()
			cc.protectedTokensLocked().SetPending("t", notSentTestPendingOf(t, peer, server, -1), time.Now())
			cc.oscoreMu.Unlock()
			write := func() error {
				resp := newNotSentTestResponse(-1)
				resp.SetType(message.NonConfirmable)
				resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 3000)))
				return cc.WriteMessage(resp)
			}
			setHook := func(hook func(*pool.Message)) {
				session.mu.Lock()
				defer session.mu.Unlock()
				session.writeHook = hook
			}
			notSent := &requestnotsent.Error{Err: context.Canceled}
			setHook(func(*pool.Message) {
				setHook(nil)
				receiveContinuation(t, cc, peer, test.token)
				if test.refused {
					session.mu.Lock()
					served := len(session.written)
					session.mu.Unlock()
					require.Equal(t, 1, served, "the continuation is served")
				}
				session.setWriteError(notSent)
			})
			require.ErrorIs(t, write(), notSent)
			session.setWriteError(nil)
			err := write()
			if test.refused {
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				return
			}
			require.NoError(t, err)
		})
	}
}

// A response in Block-wise blocks that is sent as it is, to a plaintext
// request, is stored for the peer that gets it, also when it is written with
// the context of a protected request of another exchange, which may have come
// over another connection or transport. The response to a protected request that
// is no longer remembered is not sent.
func TestOSCOREBlockwisePlaintextResponseWithProtectedContext(t *testing.T) {
	const key = "t"
	for _, test := range []struct {
		name string
		// pending records the plaintext request as waiting for its answer.
		pending bool
		// token is that of the protected request in the context.
		token string
		// otherConn lets that request come over another connection of the
		// transport, and otherTransport over another transport.
		otherConn, otherTransport bool
		// withoutOSCORE writes the response on a connection without OSCORE.
		withoutOSCORE bool
		refused       bool
		// stored sends a response in blocks to a plaintext request with the
		// token before.
		stored bool
	}{
		{name: "request that waits", pending: true, token: qOtherToken},
		{name: "request not remembered", token: qOtherToken},
		{name: "request with the token on another connection", pending: true, token: key, otherConn: true},
		{name: "request over another transport", pending: true, otherTransport: true},
		{name: "request over another transport, without OSCORE", otherTransport: true, withoutOSCORE: true},
		{name: "context of the request with the token", token: key, refused: true},
		{name: "context of the request with the token, reused", pending: true, token: key, refused: true},
		{name: "context of the request with the token, its transfer in use", token: key, refused: true, stored: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, _ := newNotSentTestContexts(t)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			session := newRecordingSession()
			cfg := DefaultConfig
			if !test.withoutOSCORE {
				cfg.OSCORE = processor
			}
			handled := 0
			cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { handled++ }
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			written := func() int {
				session.mu.Lock()
				defer session.mu.Unlock()
				return len(session.written)
			}
			protected := notSentTestPendingOf(t, peer, server, -1).binding
			protected.conn, protected.token = cc, test.token
			if test.otherConn {
				protected.conn = &Conn{}
			}
			if test.pending {
				cc.oscoreMu.Lock()
				cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
				cc.oscoreMu.Unlock()
			}
			ctx := context.Background()
			if !test.otherTransport {
				ctx = context.WithValue(ctx, udpOSCORERequestContextKey{}, protected)
			}
			ctx = oscore.ContextWithRequestInfo(ctx, server.RequestInfo())
			before := 0
			if test.stored {
				earlier := newNotSentTestResponse(-1)
				earlier.SetType(message.NonConfirmable)
				earlier.SetBody(bytes.NewReader(bytes.Repeat([]byte{6}, 3000)))
				require.NoError(t, cc.WriteMessage(earlier))
				before = 1
			}
			resp := newNotSentTestResponse(-1)
			resp.SetContext(ctx)
			resp.SetType(message.NonConfirmable)
			resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 3000)))
			err = cc.WriteMessage(resp)
			require.Equal(t, ctx, resp.Context(), "the context of the message is restored")
			if test.refused {
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				require.Equal(t, before, written())
				resp = newNotSentTestResponse(-1)
				resp.SetContext(ctx)
				require.ErrorIs(t, cc.WriteMessage(resp), oscore.ErrOSCORERequired, "in one message")
				require.Equal(t, before, written())
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, written())

			block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
			require.NoError(t, err)
			request := cc.AcquireMessage(cc.Context())
			request.SetCode(codes.GET)
			request.SetToken(message.Token(key))
			request.SetType(message.NonConfirmable)
			request.SetMessageID(cc.GetMessageID())
			request.SetOptionUint32(message.Block2, block)
			cc.ProcessReceivedMessage(request)
			require.Zero(t, handled, "the rest is served from the stored transfer")
			require.Equal(t, 2, written())
		})
	}
}

// The peer may reuse the token of a request once the exchange of that request
// is over for it. A response written late with the context of the earlier
// request then neither answers the later one nor ends its observation, and is
// not sent in plaintext. A notification written with the context of an earlier
// registration of the resource still goes to the later one, and answers its
// deregistration.
func TestOSCORELateResponseWithContextOfEarlierRequest(t *testing.T) {
	const key = "t"
	type request struct {
		path string
		// observe is negative for a request without Observe.
		observe int
	}
	plain, other := request{"a", -1}, request{"b", -1}
	registration, otherRegistration, deregistration := request{"a", 0}, request{"b", 0}, request{"a", 1}
	for _, test := range []struct {
		name           string
		earlier, later request
		// ended ends the observation of the earlier request before.
		ended bool
		// forgotten drops the record of the earlier request before.
		forgotten bool
		// plaintext sends the later request without protection.
		plaintext bool
		// observed lets the handler answer the later request in blocks,
		// so that a registration is observed.
		observed bool
		// observe is the Observe value of the late response, or negative.
		observe int
		// sent tells that the late response is sent, for the later request.
		sent bool
		// meanwhile lets the exchange of the earlier request end, and the
		// later request come, while the late response is prepared.
		meanwhile bool
		// sizing lets both happen already while the size of the late
		// response is determined.
		sizing bool
	}{
		{name: "request while sizing", earlier: plain, later: other, sizing: true, observe: -1},
		{name: "registration answered while sizing", earlier: plain, later: registration, observed: true, sizing: true, observe: -1},
		{name: "ended registration, other registration answered while sizing", earlier: registration, later: otherRegistration, ended: true, observed: true, sizing: true, observe: 5},
		{name: "ended registration, other registration answered while sizing, final", earlier: registration, later: otherRegistration, ended: true, observed: true, sizing: true, observe: -1},
		{name: "request meanwhile", earlier: plain, later: other, meanwhile: true, observe: -1},
		{name: "another request", earlier: plain, later: other, observe: -1},
		{name: "same request", earlier: plain, later: plain, observe: -1},
		{name: "registration waits", earlier: plain, later: registration, observe: -1},
		{name: "registration answered", earlier: plain, later: registration, observed: true, observe: -1},
		{name: "another request answered in blocks", earlier: plain, later: other, observed: true, observe: -1},
		{name: "deregistration, registered again", earlier: deregistration, later: registration, observe: -1},
		{name: "deregistration, registered again and answered", earlier: deregistration, later: registration, observed: true, observe: -1},
		{name: "ended registration, request", earlier: registration, later: other, ended: true, observe: -1},
		{name: "ended registration, other registration", earlier: registration, later: otherRegistration, ended: true, observe: 5},
		{name: "ended registration, other registration answered", earlier: registration, later: otherRegistration, ended: true, observed: true, observe: 5},
		{name: "ended registration, other registration answered, final", earlier: registration, later: otherRegistration, ended: true, observed: true, observe: -1},
		{name: "plaintext request", earlier: plain, later: other, plaintext: true, observe: -1},
		{name: "plaintext request, record gone", earlier: plain, later: other, plaintext: true, forgotten: true, observe: -1},
		{name: "protected request, record gone", earlier: plain, later: other, forgotten: true, observe: -1},
		{name: "registration, deregistration", earlier: registration, later: deregistration, observe: -1, sent: true},
		{name: "registration, registered again", earlier: registration, later: registration, observe: 5, sent: true},
		{name: "ended registration, registered again", earlier: registration, later: registration, ended: true, observe: 5, sent: true},
		{name: "registration, registered again and answered", earlier: registration, later: registration, observed: true, observe: 5, sent: true},
		{name: "registration, registered again and ended", earlier: registration, later: registration, observed: true, observe: -1, sent: true},
		{name: "request that notifies the observer", earlier: plain, later: registration, observe: 5, sent: true},
		{name: "request that notifies the answered observer", earlier: plain, later: registration, observed: true, observe: 5, sent: true},
	} {
		for _, size := range []int{10, 3000} {
			if test.meanwhile && size == 10 {
				// It is not prepared before it is protected.
				continue
			}
			t.Run(fmt.Sprintf("%s, %d bytes", test.name, size), func(t *testing.T) {
				peer, server, _ := newNotSentTestContexts(t)
				processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
					Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
				})
				require.NoError(t, err)
				cfg := DefaultConfig
				cfg.OSCORE = processor
				var contexts []context.Context
				var exchange oscore.Exchange
				var onRead, onSize func()
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					contexts = append(contexts, r.Context())
					if test.observed && len(contexts) == 2 {
						errR := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(bytes.Repeat([]byte{1}, 3000)))
						if assert.NoError(t, errR) && test.later.observe == 0 {
							w.Message().SetObserve(4)
						}
					}
				}
				session := newRecordingSession()
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, nil)
				}))
				defer func() { require.NoError(t, cc.Close()) }()
				written := func() int {
					session.mu.Lock()
					defer session.mu.Unlock()
					return len(session.written)
				}
				last := func() message.Message {
					session.mu.Lock()
					defer session.mu.Unlock()
					msg, errM := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
					require.NoError(t, errM)
					return msg
				}
				receive := func(token string, r request, plaintext bool, opts ...message.Option) oscore.Exchange {
					msg := pool.NewMessage(context.Background())
					require.NoError(t, msg.SetPath("/"+r.path))
					if r.observe >= 0 {
						msg.SetObserve(uint32(r.observe))
					}
					for _, opt := range opts {
						msg.SetOptionBytes(opt.ID, opt.Value)
					}
					req := message.Message{Code: codes.FETCH, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(token), Options: msg.Options()}
					var sent oscore.Exchange
					if !plaintext {
						req, sent, err = peer.ProtectRequest(req)
						require.NoError(t, err)
					}
					received := cc.AcquireMessage(context.Background())
					received.SetMessage(req)
					datagram, errM := received.MarshalWithEncoder(coder.DefaultCoder)
					require.NoError(t, errM)
					require.False(t, cc.processIncomingOSCOREMessage(received, datagram))
					cc.ProcessReceivedMessage(received)
					return sent
				}
				write := func(ctx context.Context, code codes.Code, observe, size int) error {
					resp := cc.AcquireMessage(ctx)
					defer cc.ReleaseMessage(resp)
					resp.SetCode(code)
					resp.SetType(message.NonConfirmable)
					resp.SetToken(message.Token(key))
					if observe >= 0 {
						resp.SetObserve(uint32(observe))
					}
					resp.SetBody(&hookedBody{ReadSeeker: bytes.NewReader(bytes.Repeat([]byte{7}, size)), hook: onRead, sizeHook: onSize})
					defer func() { require.Equal(t, ctx, resp.Context(), "the context of the message is restored") }()
					return cc.WriteMessage(resp)
				}
				receive(key, test.earlier, false)
				require.Len(t, contexts, 1)
				if test.earlier.observe == 0 {
					require.NoError(t, write(contexts[0], codes.Content, 3, 1))
				}
				// The exchange of the earlier request ends.
				endEarlier := func() {
					if test.earlier.observe != 0 || test.ended {
						require.NoError(t, write(contexts[0], codes.NotFound, -1, 1))
					}
				}
				late := test.meanwhile || test.sizing
				if !late {
					endEarlier()
				}
				if test.forgotten {
					cc.oscoreMu.Lock()
					cc.protectedTokensLocked().Remove(key)
					cc.oscoreMu.Unlock()
				}
				before := 0
				receiveLater := func() {
					if late {
						onRead, onSize = nil, nil
						endEarlier()
					}
					exchange = receive(key, test.later, test.plaintext)
					before = written()
				}
				switch {
				case test.meanwhile:
					onRead = receiveLater
				case test.sizing:
					onSize = receiveLater
				default:
					receiveLater()
				}

				err = write(contexts[0], codes.Content, test.observe, size)
				onRead, onSize = nil, nil
				require.Len(t, contexts, 2)
				if test.sent {
					require.NoError(t, err)
					require.Equal(t, before+1, written())
					_, err = peer.UnprotectResponse(last(), exchange)
					require.NoError(t, err, "it is protected for the later request")
					return
				}
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				var notSent *requestnotsent.Error
				require.ErrorAs(t, err, &notSent)
				require.Equal(t, before, written(), "nothing is sent")
				switch {
				case test.observed:
					block, errB := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
					require.NoError(t, errB)
					next := receive("u", request{test.later.path, -1}, false, message.Option{ID: message.Block2, Value: []byte{byte(block)}})
					require.Len(t, contexts, 2, "the client still retrieves the answer to the later request")
					rest, errR := peer.UnprotectResponse(last(), next)
					require.NoError(t, errR)
					require.Equal(t, bytes.Repeat([]byte{1}, 1024), rest.Payload)
					if test.later.observe == 0 {
						require.NoError(t, write(contexts[1], codes.Content, 6, 1), "it is still observed")
					}
				case !test.plaintext || test.forgotten:
					require.NoError(t, write(contexts[1], codes.Content, test.later.observe, size), "the later request still waits for its answer")
					answer := last()
					if !test.plaintext {
						answer, err = peer.UnprotectResponse(answer, exchange)
						require.NoError(t, err)
					}
					require.NotEmpty(t, answer.Payload)
				}
			})
		}
	}
}

// The last block of a body sent again in Block1 blocks, as a new request, is
// answered itself, as the body was already delivered: the answer to the body
// written later is refused.
func TestOSCOREBlock1LastBlockSentAgainBeforeAnswer(t *testing.T) {
	const key = "t"
	peer, _, processor := newNotSentTestContexts(t)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	var ctx context.Context
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		assert.Nil(t, ctx, "the body is handled once")
		ctx = r.Context()
	}
	session := newRecordingSession()
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	last := func() message.Message {
		session.mu.Lock()
		defer session.mu.Unlock()
		msg, err := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
		require.NoError(t, err)
		return msg
	}
	receive := func(num int64) oscore.Exchange {
		block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, num, num == 0)
		require.NoError(t, err)
		msg := pool.NewMessage(context.Background())
		msg.SetOptionUint32(message.Block1, block)
		protected, exchange, err := peer.ProtectRequest(message.Message{
			Code: codes.PUT, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(key), Options: msg.Options(), Payload: bytes.Repeat([]byte{1}, 1024),
		})
		require.NoError(t, err)
		received := cc.AcquireMessage(context.Background())
		received.SetMessage(protected)
		datagram, err := received.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.False(t, cc.processIncomingOSCOREMessage(received, datagram))
		cc.ProcessReceivedMessage(received)
		return exchange
	}
	write := func() error {
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Changed)
		resp.SetType(message.NonConfirmable)
		resp.SetToken(message.Token(key))
		return cc.WriteMessage(resp)
	}
	receive(0)
	receive(1)
	require.NotNil(t, ctx)
	exchange := receive(1)
	answer, err := peer.UnprotectResponse(last(), exchange)
	require.NoError(t, err)
	require.Equal(t, codes.RequestEntityIncomplete, answer.Code)
	require.ErrorIs(t, write(), oscore.ErrOSCORERequired)
}

// The peer may reuse the token of an answered protected request for a
// plaintext one. A separate response with the context of that plaintext request
// answers it. Any other one may be a late response to the protected request, or
// a late notification, and is refused, never sent in plaintext.
func TestOSCOREPlaintextRequestAfterProtectedExchange(t *testing.T) {
	const key, otherKey = "t", "u"
	// Observe values of the protected request.
	const plain, registration = -1, 0
	for _, test := range []struct {
		name string
		// earlier is the Observe value of the protected request.
		earlier int
		// waiting lets the plaintext request come while the protected one
		// waits for its answer, before it with first.
		first bool
		// token is that of the plaintext request.
		token string
		// context returns the context of the response, from those of the
		// protected and the plaintext request; that of the latter if nil.
		context func(protected, plaintext context.Context) context.Context
		observe int
		sent    bool
		// later lets another protected request with the token come.
		later bool
	}{
		{name: "context of the plaintext request", earlier: plain, token: key, observe: -1, sent: true},
		{name: "notification", earlier: plain, token: key, observe: 5},
		{name: "protected request waits", earlier: plain, token: key, observe: -1, later: true},
		{name: "ended observation", earlier: registration, token: key, observe: -1},
		{name: "ended observation, notification", earlier: registration, token: key, observe: 5},
		{name: "plaintext request came first", earlier: plain, first: true, token: key, observe: -1},
		{name: "plaintext request with another token", earlier: plain, token: otherKey, observe: -1},
		{name: "plaintext request on another connection", earlier: plain, token: key, observe: -1, context: func(_, plaintext context.Context) context.Context {
			request, _ := plaintext.Value(udpPlaintextRequestContextKey{}).(udpOSCORERequestContext)
			request.conn = &Conn{}
			return context.WithValue(plaintext, udpPlaintextRequestContextKey{}, request)
		}},
		{name: "context of the protected request", earlier: plain, token: key, observe: -1, context: func(protected, _ context.Context) context.Context { return protected }},
		{name: "other context", earlier: plain, token: key, observe: -1, context: func(context.Context, context.Context) context.Context { return context.Background() }},
	} {
		for _, size := range []int{10, 3000} {
			t.Run(fmt.Sprintf("%s, %d bytes", test.name, size), func(t *testing.T) {
				peer, server, _ := newNotSentTestContexts(t)
				processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
					Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
				})
				require.NoError(t, err)
				cfg := DefaultConfig
				cfg.OSCORE = processor
				var contexts []context.Context
				cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					contexts = append(contexts, r.Context())
				}
				session := newRecordingSession()
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, nil)
				}))
				defer func() { require.NoError(t, cc.Close()) }()
				written := func() int {
					session.mu.Lock()
					defer session.mu.Unlock()
					return len(session.written)
				}
				last := func() message.Message {
					session.mu.Lock()
					defer session.mu.Unlock()
					msg, errM := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
					require.NoError(t, errM)
					return msg
				}
				receive := func(token string, protected bool, observe int, block2 int64) {
					msg := pool.NewMessage(context.Background())
					if observe >= 0 {
						msg.SetObserve(uint32(observe))
					}
					if block2 > 0 {
						block, errB := blockwise.EncodeBlockOption(blockwise.SZX1024, block2, false)
						require.NoError(t, errB)
						msg.SetOptionUint32(message.Block2, block)
					}
					req := message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(token), Options: msg.Options()}
					if protected {
						req, _, err = peer.ProtectRequest(req)
						require.NoError(t, err)
					}
					received := cc.AcquireMessage(context.Background())
					received.SetMessage(req)
					datagram, errM := received.MarshalWithEncoder(coder.DefaultCoder)
					require.NoError(t, errM)
					require.False(t, cc.processIncomingOSCOREMessage(received, datagram))
					cc.ProcessReceivedMessage(received)
				}
				write := func(ctx context.Context, observe, size int) error {
					resp := cc.AcquireMessage(ctx)
					defer cc.ReleaseMessage(resp)
					resp.SetCode(codes.Content)
					resp.SetType(message.NonConfirmable)
					resp.SetToken(message.Token(key))
					if observe >= 0 {
						resp.SetObserve(uint32(observe))
					}
					resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, size)))
					return cc.WriteMessage(resp)
				}
				var protected, plaintext context.Context
				if test.first {
					receive(test.token, false, -1, 0)
					receive(key, true, test.earlier, 0)
					require.Len(t, contexts, 2)
					plaintext, protected = contexts[0], contexts[1]
				} else {
					receive(key, true, test.earlier, 0)
					require.Len(t, contexts, 1)
					protected = contexts[0]
					if test.earlier == registration {
						require.NoError(t, write(protected, 3, 1))
					}
					require.NoError(t, write(protected, -1, 1))
					receive(test.token, false, -1, 0)
					require.Len(t, contexts, 2)
					plaintext = contexts[1]
				}
				before := written()
				ctx := plaintext
				if test.context != nil {
					ctx = test.context(protected, plaintext)
				}
				if test.later {
					receive(key, true, plain, 0)
					require.Len(t, contexts, 3)
				}
				err = write(ctx, test.observe, size)
				if test.later {
					require.ErrorIs(t, err, oscore.ErrOSCORERequired)
					require.NoError(t, write(contexts[2], -1, size), "the later request still waits for its answer")
					require.True(t, last().Options.HasOption(message.OSCORE))
					return
				}
				if !test.sent {
					require.ErrorIs(t, err, oscore.ErrOSCORERequired)
					require.Equal(t, before, written(), "nothing is sent")
					return
				}
				require.NoError(t, err)
				require.Equal(t, before+1, written())
				require.False(t, last().Options.HasOption(message.OSCORE))
				require.ErrorIs(t, write(protected, -1, size), oscore.ErrOSCORERequired, "the late answer to the protected request")
				if size > 1024 {
					receive(key, false, -1, 1)
					require.Len(t, contexts, 2, "the rest is served from the stored transfer")
					require.Equal(t, bytes.Repeat([]byte{7}, 1024), last().Payload)
				}
			})
		}
	}
}

// A late notification that is refused, as the observation has ended, leaves the
// blocks of the final notification to the client.
func TestOSCORELateNotificationKeepsFinalNotification(t *testing.T) {
	for _, sizing := range []bool{false, true} {
		t.Run(fmt.Sprintf("final notification sent while sizing %v", sizing), func(t *testing.T) {
			testLateNotificationKeepsFinalNotification(t, sizing)
		})
	}
}

// testLateNotificationKeepsFinalNotification sends the final notification
// before the late one or, with sizing, while the size of the late one is
// determined.
func testLateNotificationKeepsFinalNotification(t *testing.T, sizing bool) {
	t.Helper()
	const key = "t"
	peer, _, processor := newNotSentTestContexts(t)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	handled := 0
	var registered context.Context
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled++
		registered = r.Context()
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	session := newRecordingSession()
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	last := func() message.Message {
		session.mu.Lock()
		defer session.mu.Unlock()
		msg, errM := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
		require.NoError(t, errM)
		return msg
	}
	receive := func(token string, option message.Option, payload []byte) oscore.Exchange {
		req, exchange, err := peer.ProtectRequest(message.Message{
			Code: codes.FETCH, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(token),
			Options: message.Options{option}, Payload: payload,
		})
		require.NoError(t, err)
		received := cc.AcquireMessage(context.Background())
		received.SetMessage(req)
		datagram, errM := received.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		require.False(t, cc.processIncomingOSCOREMessage(received, datagram))
		cc.ProcessReceivedMessage(received)
		return exchange
	}
	write := func(observe int, fill byte, sizeHook func()) error {
		resp := cc.AcquireMessage(registered)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetType(message.NonConfirmable)
		resp.SetToken(message.Token(key))
		if observe >= 0 {
			resp.SetObserve(uint32(observe))
		}
		resp.SetBody(&hookedBody{ReadSeeker: bytes.NewReader(bytes.Repeat([]byte{fill}, 3000)), sizeHook: sizeHook})
		return cc.WriteMessage(resp)
	}
	receive(key, message.Option{ID: message.Observe, Value: []byte{}}, []byte("query"))
	final := func() { require.NoError(t, write(-1, 7, nil)) }
	if sizing {
		require.ErrorIs(t, write(5, 8, final), oscore.ErrOSCORERequired)
	} else {
		final()
		require.ErrorIs(t, write(5, 8, nil), oscore.ErrOSCORERequired)
	}
	require.ErrorIs(t, write(-1, 9, nil), oscore.ErrOSCORERequired)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	exchange := receive("u", message.Option{ID: message.Block2, Value: []byte{byte(block)}}, nil)
	require.Equal(t, 1, handled)
	rest, err := peer.UnprotectResponse(last(), exchange)
	require.NoError(t, err)
	require.Equal(t, codes.Content, rest.Code)
	require.Equal(t, bytes.Repeat([]byte{7}, 1024), rest.Payload)
}

// The response of the handler of a plaintext request is sent as it is, also
// when a protected request with its token came, or registered an observation,
// while the handler ran: it is not taken for the response to that one.
func TestOSCOREPlaintextHandlerResponseAfterProtectedRequest(t *testing.T) {
	const key = "t"
	for _, observe := range []int{-1, 0} {
		t.Run(fmt.Sprintf("Observe %d", observe), func(t *testing.T) {
			peer, server, _ := newNotSentTestContexts(t)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			written := func() []*pool.Message {
				session.mu.Lock()
				defer session.mu.Unlock()
				return append([]*pool.Message(nil), session.written...)
			}
			receive := func(cc *Conn, protected bool, observe int) {
				msg := pool.NewMessage(context.Background())
				if observe >= 0 {
					msg.SetObserve(uint32(observe))
				}
				req := message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: message.Token(key), Options: msg.Options()}
				if protected {
					req, _, err = peer.ProtectRequest(req)
					require.NoError(t, err)
				}
				received := cc.AcquireMessage(context.Background())
				received.SetMessage(req)
				datagram, errM := received.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, errM)
				require.False(t, cc.processIncomingOSCOREMessage(received, datagram))
				cc.ProcessReceivedMessage(received)
			}
			handled := 0
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				handled++
				if handled == 1 {
					receive(w.Conn(), true, observe)
					assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("plaintext"))))
					return
				}
				errR := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("protected")))
				if assert.NoError(t, errR) && observe == 0 {
					w.Message().SetObserve(1)
				}
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			receive(cc, false, -1)
			require.Equal(t, 2, handled)
			require.Eventually(t, func() bool { return len(written()) == 2 }, time.Second, time.Millisecond)
			protected := 0
			for _, msg := range written() {
				if msg.HasOption(message.OSCORE) {
					protected++
				}
			}
			require.Equal(t, 1, protected)
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			require.Equal(t, observe == 0, len(cc.oscoreObservations) == 1, "the observation goes on")
		})
	}
}
