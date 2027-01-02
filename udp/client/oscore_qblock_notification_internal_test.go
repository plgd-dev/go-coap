package client

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// qOtherToken is the token of a request other than the one that a response of
// the tests answers.
const qOtherToken = "other"

// newQNotificationTestContext returns the security context of the side sender
// of the peer peer.
func newQNotificationTestContext(t *testing.T, peer, sender, recipient string) *oscore.Context {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("Q-Block notification test of " + peer),
		SenderID:                     []byte(sender),
		RecipientID:                  []byte(recipient),
	})
	require.NoError(t, err)
	return securityContext
}

// receiveQNotificationTestRequest lets cc handle a request, protected by peer
// unless peer is nil, and returns its exchange. observe is negative for a
// request without Observe.
func receiveQNotificationTestRequest(t *testing.T, cc *Conn, peer *oscore.Context, code codes.Code, token string, observe int) oscore.Exchange {
	t.Helper()
	plain := pool.NewMessage(context.Background())
	require.NoError(t, plain.SetPath("/observe"))
	if observe >= 0 {
		plain.SetObserve(uint32(observe))
	}
	if code == codes.GET {
		block, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
		require.NoError(t, err)
		plain.SetOptionUint32(message.QBlock2, block)
	}
	msg := message.Message{
		Code: code, Type: message.NonConfirmable, MessageID: cc.GetMessageID(),
		Token: message.Token(token), Options: plain.Options(),
	}
	var exchange oscore.Exchange
	if peer != nil {
		var err error
		msg, exchange, err = peer.ProtectRequest(msg)
		require.NoError(t, err)
	}
	request := cc.AcquireMessage(cc.Context())
	request.SetMessage(msg)
	if peer != nil {
		datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
	}
	cc.ProcessReceivedMessage(request)
	return exchange
}

// acknowledgeConfirmable acknowledges msg, which cc is writing, if it is
// confirmable.
func acknowledgeConfirmable(cc *Conn, msg *pool.Message) {
	if msg.Type() != message.Confirmable {
		return
	}
	ack := pool.NewMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(msg.MessageID())
	go func() {
		if data, err := ack.MarshalWithEncoder(coder.DefaultCoder); err == nil {
			_ = cc.Process(nil, data)
		}
	}()
}

// A Q-Block notification is for the peer that registered the observation,
// whatever request its context belongs to: it is protected with the keys of
// that peer, or sent as it is to one that registered without protection.
func TestOSCOREQBlockNotificationProtectedForItsObserver(t *testing.T) {
	const observerToken = "observer"
	for _, test := range []struct {
		name string
		// trigger is the code of the request whose handler notifies the
		// observer with the context of that request, codes.Empty for a
		// notification written with the context of the connection.
		trigger codes.Code
		// triggerObserve is the Observe value of that request, or -1.
		triggerObserve int
		// ownTrigger lets the observer send that request rather than
		// another peer.
		ownTrigger bool
		// renewed lets the observer register twice, and writes the
		// notification with the context of the first registration.
		renewed bool
		// plaintext lets the observer register without protection.
		plaintext bool
		final     bool
		body      int
		payloads  int
	}{
		{name: "context of the connection", body: 40, payloads: 3},
		{name: "context of the connection, final", final: true, body: 10, payloads: 1},
		{name: "context of the connection, final in blocks", final: true, body: 40, payloads: 3},
		{name: "request of another peer", trigger: codes.PUT, triggerObserve: -1, body: 40, payloads: 3},
		{name: "request of another peer, final", trigger: codes.PUT, triggerObserve: -1, final: true, body: 40, payloads: 3},
		{name: "registration of another peer", trigger: codes.GET, body: 40, payloads: 3},
		{name: "registration of another peer, final", trigger: codes.GET, final: true, body: 40, payloads: 3},
		{name: "another request of the observer", trigger: codes.PUT, triggerObserve: -1, ownTrigger: true, body: 40, payloads: 3},
		{name: "another request of the observer, final", trigger: codes.PUT, triggerObserve: -1, ownTrigger: true, final: true, body: 40, payloads: 3},
		{name: "registration renewed by the observer", renewed: true, body: 40, payloads: 3},
		{name: "registration renewed by the observer, final", renewed: true, final: true, body: 40, payloads: 3},
		{name: "plaintext observer, request of another peer", trigger: codes.PUT, triggerObserve: -1, plaintext: true, body: 40, payloads: 3},
		{name: "plaintext observer, registration of another peer", trigger: codes.GET, plaintext: true, final: true, body: 40, payloads: 3},
	} {
		for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
			t.Run(test.name+"/"+typ.String(), func(t *testing.T) {
				clientA, clientB := newQNotificationTestContext(t, "A", "clientA", "server"), newQNotificationTestContext(t, "B", "clientB", "server")
				processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
					Contexts:        []*oscore.Context{newQNotificationTestContext(t, "A", "server", "clientA"), newQNotificationTestContext(t, "B", "server", "clientB")},
					PlaintextPolicy: oscore.PlaintextAllowed,
				})
				require.NoError(t, err)
				session := newRecordingSession()
				notify := func(ctx context.Context, cc *Conn) {
					// The rest of the body is sent once the context has ended.
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					notification := cc.AcquireMessage(ctx)
					defer cc.ReleaseMessage(notification)
					notification.SetCode(codes.Content)
					notification.SetType(typ)
					notification.SetToken(message.Token(observerToken))
					if !test.final {
						notification.SetObserve(11)
					}
					notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("n"), test.body)))
					assert.NoError(t, cc.WriteMessage(notification))
				}
				cfg := DefaultConfig
				cfg.OSCORE = processor
				cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
				cfg.BlockwiseSZX = blockwise.SZX16
				cfg.Errors = func(err error) { t.Log(err) }
				var registration context.Context
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					if registration == nil {
						registration = r.Context()
					}
					if string(r.Token()) == qOtherToken {
						notify(r.Context(), w.Conn())
						assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
						return
					}
					assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
						message.Option{ID: message.Observe, Value: []byte{10}}))
				}
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, nil)
				}))
				defer func() { require.NoError(t, cc.Close()) }()
				session.writeHook = func(msg *pool.Message) { acknowledgeConfirmable(cc, msg) }
				observer := clientB
				if test.plaintext {
					observer = nil
				}
				registrations := 1
				if test.renewed {
					receiveQNotificationTestRequest(t, cc, clientB, codes.GET, observerToken, 0)
					registrations++
				}
				exchange := receiveQNotificationTestRequest(t, cc, observer, codes.GET, observerToken, 0)
				sentTo := func(token string) []*pool.Message {
					session.mu.Lock()
					defer session.mu.Unlock()
					var sent []*pool.Message
					for _, msg := range session.written {
						if string(msg.Token()) == token {
							sent = append(sent, msg)
						}
					}
					return sent
				}
				toObserver := func() []*pool.Message { return sentTo(observerToken) }
				require.Len(t, toObserver(), registrations, "the registration is answered")

				switch {
				case test.renewed:
					notify(registration, cc)
				case test.trigger == codes.Empty:
					notify(cc.Context(), cc)
				default:
					peer := clientA
					if test.ownTrigger {
						peer = clientB
					}
					otherExchange := receiveQNotificationTestRequest(t, cc, peer, test.trigger, qOtherToken, test.triggerObserve)
					answers := sentTo(qOtherToken)
					require.Len(t, answers, 1, "the request that made the application notify is answered")
					answer, errA := udpPoolMessageToOSCOREMessage(answers[0])
					require.NoError(t, errA)
					answer, errA = peer.UnprotectResponse(answer, otherExchange)
					require.NoError(t, errA)
					require.Equal(t, codes.Changed, answer.Code)
				}

				require.Eventually(t, func() bool { return len(toObserver()) >= registrations+test.payloads }, 3*time.Second, time.Millisecond,
					"the observer gets every payload")
				var body []byte
				nonces := make(map[string]struct{})
				for _, msg := range toObserver()[registrations:] {
					payload, errP := udpPoolMessageToOSCOREMessage(msg)
					require.NoError(t, errP)
					require.Equal(t, !test.plaintext, msg.HasOption(message.OSCORE))
					if !test.plaintext {
						nonces[string(findOSCOREOption(payload.Options))] = struct{}{}
						payload, errP = clientB.UnprotectResponse(payload, exchange)
						require.NoError(t, errP, "the notification is protected for its observer")
					}
					body = append(body, payload.Payload...)
				}
				require.Len(t, body, test.body)
				if test.plaintext {
					return
				}
				require.Len(t, nonces, test.payloads, "every payload has its own Partial IV")
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				_, observed := cc.oscoreObservations[observerToken]
				require.Equal(t, !test.final, observed, "only a final notification ends the observation")
				state, _ := cc.protectedTokensLocked().Get(observerToken, time.Now())
				if test.final {
					require.Equal(t, protectedtokens.Ended, state)
				}
			})
		}
	}
}

// Another client registers with the token of an observation while the payloads
// of its notification are sent. The rest of a final notification is still sent,
// protected for the earlier observer; that of another one is not, as its
// observation was replaced. The newer observer gets its own notification.
func TestOSCOREQBlockNotificationWhileTokenIsReused(t *testing.T) {
	const token = "t"
	for _, final := range []bool{false, true} {
		t.Run(fmt.Sprintf("final=%t", final), func(t *testing.T) {
			clientA, clientB := newQNotificationTestContext(t, "A", "clientA", "server"), newQNotificationTestContext(t, "B", "clientB", "server")
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts:        []*oscore.Context{newQNotificationTestContext(t, "A", "server", "clientA"), newQNotificationTestContext(t, "B", "server", "clientB")},
				PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			session := newGatedSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
			cfg.Errors = func(err error) { t.Log(err) }
			var registration context.Context
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				registration = r.Context()
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
					message.Option{ID: message.Observe, Value: []byte{1}}))
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			var exchangeA, exchangeB oscore.Exchange
			received := make(map[string]string)
			// next adds the payload written next to what its observer received.
			next := func() *pool.Message {
				t.Helper()
				select {
				case written := <-session.writes:
					outer, errW := udpPoolMessageToOSCOREMessage(written)
					require.NoError(t, errW)
					require.True(t, outer.Options.HasOption(message.OSCORE))
					if plain, errA := clientA.UnprotectResponse(outer, exchangeA); errA == nil {
						received["A"] += string(plain.Payload)
						return written
					}
					plain, errW := clientB.UnprotectResponse(outer, exchangeB)
					require.NoError(t, errW)
					received["B"] += string(plain.Payload)
					return written
				case <-time.After(5 * time.Second):
					require.FailNow(t, "nothing was written")
					return nil
				}
			}
			notify := func(body string, final bool) error {
				ctx, cancel := context.WithCancel(registration)
				defer cancel()
				notification := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(notification)
				notification.SetCode(codes.NotFound)
				notification.SetType(message.Confirmable)
				notification.SetToken(message.Token(token))
				if !final {
					notification.SetCode(codes.Content)
					notification.SetObserve(2)
				}
				notification.SetBody(strings.NewReader(strings.Repeat(body, 48)))
				return cc.WriteMessage(notification)
			}

			exchangeA = receiveQNotificationTestRequest(t, cc, clientA, codes.GET, token, 0)
			next()
			written := make(chan error, 1)
			go func() { written <- notify("a", final) }()
			acknowledgeConfirmable(cc, next())
			require.NoError(t, <-written)
			second := next()
			exchangeB = receiveQNotificationTestRequest(t, cc, clientB, codes.GET, token, 0)
			next()
			acknowledgeConfirmable(cc, second)
			left := 3
			want := map[string]string{"A": "initial" + strings.Repeat("a", 32), "B": "initial" + strings.Repeat("b", 48)}
			if final {
				left++
				want["A"] += strings.Repeat("a", 16)
			}
			go func() { written <- notify("b", false) }()
			for range left {
				acknowledgeConfirmable(cc, next())
			}
			require.NoError(t, <-written)
			require.Equal(t, want, received)
		})
	}
}

// Responses with a Q-Block option that the application sets are protected for
// the request in their context only if they answer that request.
func TestOSCOREQBlockResponseWithContextOfRequest(t *testing.T) {
	const token = "t"
	for _, test := range []struct {
		name string
		// own writes the responses with the context of the request that they
		// answer, rather than with that of a request of another peer.
		own bool
		// forgotten drops the record of the request before.
		forgotten bool
		// sameToken gives the request of the other peer, which came on
		// another connection, the token of the request.
		sameToken bool
		responses int
	}{
		{name: "context of the request", own: true, responses: 2},
		{name: "context of the request, no longer remembered", own: true, forgotten: true, responses: 2},
		{name: "context of another request", responses: 1},
		{name: "context of another request with the token", sameToken: true, responses: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientA, clientB := newQNotificationTestContext(t, "A", "clientA", "server"), newQNotificationTestContext(t, "B", "clientB", "server")
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts:        []*oscore.Context{newQNotificationTestContext(t, "A", "server", "clientA"), newQNotificationTestContext(t, "B", "server", "clientB")},
				PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			contexts := make(map[*Conn]context.Context)
			newConn := func() (*Conn, *recordingSession) {
				session := newRecordingSession()
				cfg := DefaultConfig
				cfg.OSCORE = processor
				cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					// The answer is left to separate responses.
					contexts[w.Conn()] = r.Context()
				}
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, nil)
				}))
				t.Cleanup(func() { require.NoError(t, cc.Close()) })
				return cc, session
			}
			cc, session := newConn()
			exchange := receiveQNotificationTestRequest(t, cc, clientB, codes.GET, token, -1)
			ctx := contexts[cc]
			if !test.own {
				other, _ := newConn()
				tokenOfOther := qOtherToken
				if test.sameToken {
					tokenOfOther = token
				}
				receiveQNotificationTestRequest(t, other, clientA, codes.GET, tokenOfOther, -1)
				ctx = contexts[other]
			}
			require.NotNil(t, ctx)
			if test.forgotten {
				cc.oscoreMu.Lock()
				cc.protectedTokensLocked().Remove(token)
				cc.oscoreMu.Unlock()
			}
			for num := range test.responses {
				resp := cc.AcquireMessage(ctx)
				resp.SetCode(codes.Content)
				resp.SetType(message.NonConfirmable)
				resp.SetToken(message.Token(token))
				block, errB := blockwise.EncodeQBlockOption(blockwise.SZX16, int64(num), num+1 < test.responses)
				require.NoError(t, errB)
				resp.SetOptionUint32(message.QBlock2, block)
				resp.SetBody(bytes.NewReader(bytes.Repeat([]byte("n"), 16)))
				require.NoError(t, cc.WriteMessage(resp))
				require.Equal(t, ctx, resp.Context(), "the context of the message is restored")
				cc.ReleaseMessage(resp)
			}
			session.mu.Lock()
			defer session.mu.Unlock()
			require.Len(t, session.written, test.responses)
			for _, msg := range session.written {
				outer, errO := udpPoolMessageToOSCOREMessage(msg)
				require.NoError(t, errO)
				_, errO = clientB.UnprotectResponse(outer, exchange)
				require.NoError(t, errO, "the response is protected for the request that it answers")
			}
		})
	}
}

// A final Q-Block notification whose first payload was certainly not sent
// leaves the observation as it was: the next notification is sent, protected
// for it.
func TestOSCOREFinalQBlockNotificationNotSent(t *testing.T) {
	const token = "t"
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	exchange := receiveQNotificationTestRequest(t, cc, peer, codes.GET, token, 0)
	write := func(code codes.Code, observe int) error {
		notification := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(notification)
		notification.SetCode(code)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(message.Token(token))
		if observe >= 0 {
			notification.SetObserve(uint32(observe))
		}
		notification.SetBody(bytes.NewReader([]byte("next")))
		return cc.WriteMessage(notification)
	}
	notSent := &requestnotsent.Error{Err: context.Canceled}
	session.setWriteError(notSent)
	require.ErrorIs(t, write(codes.NotFound, -1), notSent)
	session.setWriteError(nil)
	require.NoError(t, write(codes.Content, 2))
	session.mu.Lock()
	sent := session.written[len(session.written)-1]
	outer, err := udpPoolMessageToOSCOREMessage(sent)
	session.mu.Unlock()
	require.NoError(t, err)
	plain, err := peer.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.Equal(t, []byte("next"), plain.Payload)
	require.True(t, plain.Options.HasOption(message.Observe))
}

// A client registers again while a final Q-Block notification is prepared for
// its earlier registration: the notification is refused, and the newer
// registration gets the next one.
func TestOSCOREFinalQBlockNotificationRegisteredAgain(t *testing.T) {
	const token = "t"
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	written := func() []*pool.Message {
		session.mu.Lock()
		defer session.mu.Unlock()
		return append([]*pool.Message(nil), session.written...)
	}
	final := func() *pool.Message {
		notification := cc.AcquireMessage(cc.Context())
		notification.SetCode(codes.NotFound)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(message.Token(token))
		notification.SetBody(bytes.NewReader([]byte("gone")))
		return notification
	}
	receiveQNotificationTestRequest(t, cc, peer, codes.GET, token, 0)
	earlier := final()
	defer cc.ReleaseMessage(earlier)
	restore := cc.withObservationRequestInfo(earlier)
	exchange := receiveQNotificationTestRequest(t, cc, peer, codes.GET, token, 0)
	require.Len(t, written(), 2, "both registrations are answered")
	err := cc.blockWise.WriteMessage(earlier, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), cc.writeMessage)
	var errNotSent *client.RequestNotSentError
	require.ErrorAs(t, err, &errNotSent)
	require.NotErrorIs(t, err, oscore.ErrOSCORERequired)
	restore()
	require.Len(t, written(), 2, "nothing is sent")

	later := final()
	defer cc.ReleaseMessage(later)
	require.NoError(t, cc.WriteMessage(later))
	sent := written()
	require.Len(t, sent, 3)
	outer, err := udpPoolMessageToOSCOREMessage(sent[2])
	require.NoError(t, err)
	plain, err := peer.UnprotectResponse(outer, exchange)
	require.NoError(t, err, "it is protected for the newer registration")
	require.Equal(t, codes.NotFound, plain.Code)
}

// receiveQBlock1TestPayload lets cc handle payload num of a FETCH body of
// three payloads, protected by peer, and returns its exchange.
func receiveQBlock1TestPayload(t *testing.T, cc *Conn, peer *oscore.Context, token string, observe uint32, tag byte, num int64) oscore.Exchange {
	t.Helper()
	block2, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	return receiveQBlock1TestPayloadWith(t, cc, peer, qBlock1TestPayload{token: token, observe: int(observe), tag: tag, num: num}, message.Option{ID: message.QBlock2, Value: []byte{byte(block2)}})
}

// qBlock1TestPayload is payload num of the Q-Block1 body with the Request-Tag
// tag, and its Observe value, or none if observe is negative.
type qBlock1TestPayload struct {
	token   string
	observe int
	tag     byte
	num     int64
}

// receiveQBlock1TestPayloadWith is receiveQBlock1TestPayload for a payload
// with opts rather than with a Q-Block2 option, and without Observe if observe
// is negative.
func receiveQBlock1TestPayloadWith(t *testing.T, cc *Conn, peer *oscore.Context, payload qBlock1TestPayload, opts ...message.Option) oscore.Exchange {
	t.Helper()
	plain := pool.NewMessage(context.Background())
	require.NoError(t, plain.SetPath("/observe"))
	if payload.observe >= 0 {
		plain.SetObserve(uint32(payload.observe))
	}
	block1, err := blockwise.EncodeQBlockOption(blockwise.SZX16, payload.num, payload.num < 2)
	require.NoError(t, err)
	plain.SetOptionUint32(message.QBlock1, block1)
	for _, opt := range opts {
		plain.SetOptionBytes(opt.ID, opt.Value)
	}
	plain.SetOptionUint32(message.Size1, 48)
	require.NoError(t, plain.SetRequestTag([]byte{payload.tag}))
	msg, exchange, err := peer.ProtectRequest(message.Message{
		Code: codes.FETCH, Type: message.NonConfirmable, MessageID: cc.GetMessageID(),
		Token: message.Token(payload.token), Options: plain.Options(), Payload: bytes.Repeat([]byte{'q'}, 16),
	})
	require.NoError(t, err)
	request := cc.AcquireMessage(cc.Context())
	request.SetMessage(msg)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
	cc.ProcessReceivedMessage(request)
	return exchange
}

// A registration or deregistration sent in several Q-Block1 payloads is that
// of its first payload, whatever payload completes the body: its token and
// exchange name the observation, and each response is protected for the
// payload whose token it has.
func TestOSCOREQBlock1ObservationOfFirstPayload(t *testing.T) {
	type payload struct {
		token string
		num   int64
	}
	inOrder := []payload{{"t", 0}, {"t1", 1}, {"t2", 2}}
	for _, test := range []struct {
		name     string
		payloads []payload
		answer   int
		code     codes.Code
		// end ends the observation with a deregistration in several payloads.
		end bool
		// again lets the client register again while a final notification is
		// prepared.
		again bool
		// forget lets the record of the first payload expire.
		forget bool
	}{
		{name: "in order", payloads: inOrder, answer: 7},
		{name: "in order, answer in blocks", payloads: inOrder, answer: 40},
		{name: "out of order", payloads: []payload{{"t2", 2}, {"t1", 1}, {"t", 0}}, answer: 7},
		{name: "out of order, answer in blocks", payloads: []payload{{"t2", 2}, {"t", 0}, {"t1", 1}}, answer: 40},
		{name: "first payload sent again", payloads: []payload{{"t", 0}, {"t1", 1}, {"t", 0}, {"t2", 2}}, answer: 7},
		{name: "first payload sent again, answer in blocks", payloads: []payload{{"t", 0}, {"t1", 1}, {"t", 0}, {"t2", 2}}, answer: 40},
		{name: "one token", payloads: []payload{{"t", 0}, {"t", 1}, {"t", 2}}, answer: 40},
		{name: "refused", payloads: inOrder, answer: 7, code: codes.Forbidden},
		{name: "deregistered", payloads: inOrder, answer: 7, end: true},
		{name: "deregistered, answer in blocks", payloads: inOrder, answer: 40, end: true},
		{name: "registered again", payloads: inOrder, answer: 7, again: true},
		{name: "registered again, answer in blocks", payloads: inOrder, answer: 40, again: true},
		{name: "record gone", payloads: inOrder, answer: 7, forget: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, _, processor := newNotSentTestContexts(t)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
			cfg.BlockwiseSZX = blockwise.SZX16
			cfg.Errors = func(err error) { t.Log(err) }
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				assert.Equal(t, message.Token("t"), r.Token())
				code := codes.Content
				var opts []message.Option
				if observe, err := r.Observe(); err == nil && observe == 0 {
					opts = append(opts, message.Option{ID: message.Observe, Value: []byte{1}})
				}
				if test.code != codes.Empty {
					code, opts = test.code, nil
				}
				assert.NoError(t, w.SetResponse(code, message.TextPlain, bytes.NewReader(bytes.Repeat([]byte("a"), test.answer)), opts...))
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(err error) { t.Log(err) }, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()

			exchanges := make(map[string]oscore.Exchange)
			checked := 0
			// next waits until the client got a body of size since.
			next := func(size int) {
				var body []byte
				require.Eventually(t, func() bool {
					session.mu.Lock()
					defer session.mu.Unlock()
					for ; checked < len(session.written); checked++ {
						outer, err := udpPoolMessageToOSCOREMessage(session.written[checked])
						if !assert.NoError(t, err) {
							return true
						}
						plain, err := peer.UnprotectResponse(outer, exchanges[string(outer.Token)])
						if !assert.NoError(t, err, "it is protected for the request with its token") {
							return true
						}
						body = append(body, plain.Payload...)
					}
					return len(body) >= size
				}, 3*time.Second, time.Millisecond)
				require.Len(t, body, size)
			}
			upload := func(observe uint32, tag byte) {
				for _, p := range test.payloads {
					exchanges[p.token] = receiveQBlock1TestPayload(t, cc, peer, p.token, observe, tag, p.num)
				}
				next(test.answer)
			}
			state := func() (observed bool, state protectedtokens.State) {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				for token := range cc.oscoreObservations {
					require.Equal(t, "t", token, "the observation has the token of the first payload only")
				}
				_, observed = cc.oscoreObservations["t"]
				state, _ = cc.protectedTokensLocked().Get("t", time.Now())
				return observed, state
			}
			notification := func(code codes.Code, observe uint32) *pool.Message {
				msg := cc.AcquireMessage(cc.Context())
				msg.SetCode(code)
				msg.SetType(message.NonConfirmable)
				msg.SetToken(message.Token("t"))
				if observe > 0 {
					msg.SetObserve(observe)
				}
				msg.SetBody(bytes.NewReader(bytes.Repeat([]byte("n"), 40)))
				return msg
			}

			upload(0, 1)
			observed, record := state()
			if test.code != codes.Empty {
				require.False(t, observed)
				require.Equal(t, protectedtokens.Answered, record)
				require.ErrorIs(t, cc.WriteMessage(notification(codes.Content, 2)), oscore.ErrOSCORERequired)
				return
			}
			require.True(t, observed)
			require.Equal(t, protectedtokens.Unknown, record, "the first payload is answered")
			if test.forget {
				cc.oscoreMu.Lock()
				cc.protectedTokensLocked().Expire(time.Now().Add(2 * ExchangeLifetime))
				cc.oscoreMu.Unlock()
			}
			if test.end {
				upload(1, 2)
				observed, record = state()
				require.False(t, observed)
				require.Equal(t, protectedtokens.Ended, record)
				require.Error(t, cc.WriteMessage(notification(codes.Content, 2)))
				return
			}
			require.NoError(t, cc.WriteMessage(notification(codes.Content, 2)))
			next(40)
			if test.again {
				earlier := notification(codes.NotFound, 0)
				restore := cc.withObservationRequestInfo(earlier)
				upload(0, 2)
				err := cc.blockWise.WriteMessage(earlier, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), cc.writeMessage)
				var errNotSent *client.RequestNotSentError
				require.ErrorAs(t, err, &errNotSent)
				restore()
				require.NoError(t, cc.WriteMessage(notification(codes.Content, 3)))
				next(40)
			}
			require.NoError(t, cc.WriteMessage(notification(codes.NotFound, 0)))
			next(40)
			observed, record = state()
			require.False(t, observed)
			require.Equal(t, protectedtokens.Ended, record)
		})
	}
}

// A response protected for a request, but with the context of a registration in
// several Q-Block1 payloads, leaves the observation of that registration alone.
func TestOSCOREQBlock1RegistrationContextOfOtherResponse(t *testing.T) {
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	contexts := make(map[string]context.Context)
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		contexts[string(r.Token())] = r.Context()
		if string(r.Token()) == qOtherToken {
			return
		}
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	for num, token := range []string{"t", "t1", "t2"} {
		receiveQBlock1TestPayload(t, cc, peer, token, 0, 1, int64(num))
	}
	exchange := receiveQNotificationTestRequest(t, cc, peer, codes.PUT, qOtherToken, -1)
	resp := cc.AcquireMessage(contexts["t"])
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Changed)
	resp.SetToken(message.Token(qOtherToken))
	require.NoError(t, cc.protectResponseForRequestData(contexts[qOtherToken], resp.Token(), 0, false, resp))
	outer, err := udpPoolMessageToOSCOREMessage(resp)
	require.NoError(t, err)
	plain, err := peer.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.Changed, plain.Code)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	require.Contains(t, cc.oscoreObservations, "t")
}

// The answer to a registration, written with the context of the registration,
// is protected, or refused once the record of the registration is gone, but
// never goes out in plaintext, also when the registration came in several
// Q-Block1 payloads: its context is that of the last payload, its token that
// of the first.
func TestOSCOREQBlock1RegistrationAnsweredLater(t *testing.T) {
	const token = "t"
	expire := func(cc *Conn) {
		cc.protectedTokensLocked().Expire(time.Now().Add(2 * ExchangeLifetime))
	}
	pushOut := func(cc *Conn) {
		for i := range MaxOSCOREProtectedTokens {
			cc.protectedTokensLocked().SetPending(fmt.Sprintf("later%d", i), udpPendingOSCOREResponse{}, time.Now())
		}
	}
	for _, payloads := range []int{1, 3} {
		for _, record := range []struct {
			name string
			by   func(cc *Conn)
		}{{"expired", expire}, {"pushed out", pushOut}, {"kept", nil}} {
			for _, test := range []struct {
				name    string
				size    int
				observe bool
				// block sets the Q-Block2 option as an application does that
				// sends the payloads of its answer itself.
				block bool
				// background writes the answer with another context, so that
				// the connection cannot tell what it answers.
				background bool
				// protected tells that the answer is sent, protected for the
				// registration, rather than refused.
				protected bool
			}{
				{name: "answer", size: 7, observe: true},
				{name: "answer in blocks", size: 40, observe: true},
				{name: "answer without Observe", size: 7},
				{name: "answer without Observe in blocks", size: 40},
				{name: "payload of an answer", size: 7, block: true, protected: true},
				{name: "context of the connection", size: 7, observe: true, background: true},
			} {
				t.Run(fmt.Sprintf("%d payloads, %s, %s", payloads, record.name, test.name), func(t *testing.T) {
					peer, server, _ := newNotSentTestContexts(t)
					processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
						Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
					})
					require.NoError(t, err)
					session := newRecordingSession()
					cfg := DefaultConfig
					cfg.OSCORE = processor
					cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
					cfg.BlockwiseSZX = blockwise.SZX16
					var ctx context.Context
					cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
						// The answer is left to a separate response.
						ctx = r.Context()
					}
					cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
						return blockwise.New(cc, time.Minute, func(error) {}, nil)
					}))
					defer func() { require.NoError(t, cc.Close()) }()
					var exchange oscore.Exchange
					if payloads == 1 {
						exchange = receiveQNotificationTestRequest(t, cc, peer, codes.GET, token, 0)
					} else {
						exchange = receiveQBlock1TestPayload(t, cc, peer, token, 0, 1, 0)
						receiveQBlock1TestPayload(t, cc, peer, "t1", 0, 1, 1)
						receiveQBlock1TestPayload(t, cc, peer, "t2", 0, 1, 2)
					}
					require.NotNil(t, ctx)
					cc.oscoreMu.Lock()
					if record.by != nil {
						record.by(cc)
						state, _ := cc.protectedTokensLocked().Get(token, time.Now())
						assert.Equal(t, protectedtokens.Unknown, state)
					}
					cc.oscoreMu.Unlock()
					if test.background {
						ctx = cc.Context()
					}

					resp := cc.AcquireMessage(ctx)
					defer cc.ReleaseMessage(resp)
					resp.SetCode(codes.Content)
					resp.SetType(message.NonConfirmable)
					resp.SetToken(message.Token(token))
					if test.observe {
						resp.SetObserve(1)
					}
					if test.block {
						block, errB := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, false)
						require.NoError(t, errB)
						resp.SetOptionUint32(message.QBlock2, block)
					}
					resp.SetBody(bytes.NewReader(bytes.Repeat([]byte("a"), test.size)))
					err = cc.WriteMessage(resp)
					session.mu.Lock()
					defer session.mu.Unlock()
					switch {
					case test.background && record.by != nil:
						require.NoError(t, err)
						require.Len(t, session.written, 1)
					case test.protected || record.by == nil:
						require.NoError(t, err)
						require.Len(t, session.written, 1)
						outer, errO := udpPoolMessageToOSCOREMessage(session.written[0])
						require.NoError(t, errO)
						_, errO = peer.UnprotectResponse(outer, exchange)
						require.NoError(t, errO, "it is protected for the registration")
						cc.oscoreMu.Lock()
						_, observed := cc.oscoreObservations[token]
						cc.oscoreMu.Unlock()
						require.Equal(t, test.observe, observed)
					default:
						for _, msg := range session.written {
							assert.True(t, msg.HasOption(message.OSCORE), "nothing is sent in plaintext")
						}
						require.ErrorIs(t, err, oscore.ErrOSCORERequired)
						require.Empty(t, session.written)
					}
				})
			}
		}
	}
}

// A payload of a registration that the client sends again once the body is
// answered gets the answer again, protected for that payload. Only the token of
// the first payload names the observation, so the repeated answer registers
// none for another token, and does not bring back one that has ended.
func TestOSCOREQBlock1PayloadSentAgainAfterAnswer(t *testing.T) {
	for _, test := range []struct {
		name  string
		token string
		num   int64
		ended bool
		// noQBlock2 leaves out the Q-Block2 option: the payload that
		// completes the body then names the observation.
		noQBlock2 bool
	}{
		{name: "new token", token: "t9", num: 1},
		{name: "first payload, new token", token: "t9", num: 0},
		{name: "last payload, its token", token: "t2", num: 2},
		{name: "first payload, its token", token: "t", num: 0},
		{name: "new token, observation ended", token: "t9", num: 1, ended: true},
		{name: "new token, no Q-Block2", token: "t9", num: 1, noQBlock2: true},
		{name: "first payload, its token, no Q-Block2", token: "t", num: 0, noQBlock2: true},
		{name: "last payload, its token, no Q-Block2", token: "t2", num: 2, noQBlock2: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, _, processor := newNotSentTestContexts(t)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
			cfg.BlockwiseSZX = blockwise.SZX16
			// The observation of the body is the only one that the connection
			// may have: a repeated answer is for that one.
			cfg.OSCOREMaxObservations = 1
			handled := 0
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				handled++
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
					message.Option{ID: message.Observe, Value: []byte{1}}))
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			name := "t"
			receive := func(token string, num int64) oscore.Exchange {
				return receiveQBlock1TestPayload(t, cc, peer, token, 0, 1, num)
			}
			if test.noQBlock2 {
				name = "t2"
				receive = func(token string, num int64) oscore.Exchange {
					return receiveQBlock1TestPayloadWith(t, cc, peer, qBlock1TestPayload{token: token, tag: 1, num: num})
				}
			}
			// last returns the last message sent, unprotected with exchange.
			last := func(exchange oscore.Exchange) message.Message {
				session.mu.Lock()
				defer session.mu.Unlock()
				require.NotEmpty(t, session.written)
				outer, err := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
				require.NoError(t, err)
				plain, err := peer.UnprotectResponse(outer, exchange)
				require.NoError(t, err)
				return plain
			}
			notify := func(code codes.Code, observe uint32) {
				msg := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(msg)
				msg.SetCode(code)
				msg.SetType(message.NonConfirmable)
				msg.SetToken(message.Token(name))
				if observe > 0 {
					msg.SetObserve(observe)
				}
				msg.SetBody(bytes.NewReader([]byte("next")))
				require.NoError(t, cc.WriteMessage(msg))
			}
			registration := receive("t", 0)
			receive("t1", 1)
			if completing := receive("t2", 2); test.noQBlock2 {
				registration = completing
			}
			if test.ended {
				notify(codes.NotFound, 0)
			}

			exchange := receive(test.token, test.num)
			answer := last(exchange)
			require.Equal(t, message.Token(test.token), answer.Token)
			require.Equal(t, []byte("initial"), answer.Payload)
			require.True(t, answer.Options.HasOption(message.Observe))
			require.Equal(t, 1, handled)
			cc.oscoreMu.Lock()
			observed := make([]string, 0, 1)
			for token := range cc.oscoreObservations {
				observed = append(observed, token)
			}
			state, _ := cc.protectedTokensLocked().Get(test.token, time.Now())
			cc.oscoreMu.Unlock()
			if test.ended {
				require.Empty(t, observed)
				return
			}
			require.Equal(t, []string{name}, observed)
			if test.token == name {
				// The client repeated the registration itself.
				registration = exchange
			} else {
				require.Equal(t, protectedtokens.Answered, state, "the payload is answered")
			}
			notify(codes.Content, 2)
			require.Equal(t, []byte("next"), last(registration).Payload)
		})
	}
}

// The client may send the first payload of a registration again before the
// registration is answered. Its answer, written with the context of the
// registration, is protected for the payload sent last.
func TestOSCOREQBlock1FirstPayloadSentAgainBeforeAnswer(t *testing.T) {
	const token = "t"
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cfg.BlockwiseSZX = blockwise.SZX16
	var ctx context.Context
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) { ctx = r.Context() }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	receiveQBlock1TestPayload(t, cc, peer, token, 0, 1, 0)
	receiveQBlock1TestPayload(t, cc, peer, "t1", 0, 1, 1)
	receiveQBlock1TestPayload(t, cc, peer, "t2", 0, 1, 2)
	require.NotNil(t, ctx)
	exchange := receiveQBlock1TestPayload(t, cc, peer, token, 0, 1, 0)
	resp := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetType(message.NonConfirmable)
	resp.SetToken(message.Token(token))
	resp.SetObserve(1)
	resp.SetBody(bytes.NewReader([]byte("answer")))
	require.NoError(t, cc.WriteMessage(resp))
	session.mu.Lock()
	defer session.mu.Unlock()
	require.Len(t, session.written, 1)
	outer, err := udpPoolMessageToOSCOREMessage(session.written[0])
	require.NoError(t, err)
	_, err = peer.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
}

// The client may send a payload of a body again before the handler, which got
// the body, answers it. The answer, written with the context of the request, is
// protected for the payload sent last with its token. Another upload with the
// token is another request.
func TestOSCOREQBlock1PayloadSentAgainBeforeAnswer(t *testing.T) {
	type payload struct {
		token string
		tag   byte
		num   int64
	}
	ownTokens := []payload{{"t", 1, 0}, {"t1", 1, 1}, {"t2", 1, 2}}
	oneToken := []payload{{"t", 1, 0}, {"t", 1, 1}, {"t", 1, 2}}
	for _, test := range []struct {
		name     string
		body     []payload
		again    []payload
		observe  int
		answered bool
		// otherClient sends the payloads that come again with another
		// security context.
		otherClient bool
		refused     bool
	}{
		{name: "last payload of another client", body: ownTokens, again: []payload{{"t2", 1, 2}}, observe: -1, otherClient: true, refused: true},
		{name: "last payload", body: ownTokens, again: []payload{{"t2", 1, 2}}, observe: -1},
		{name: "last payload twice", body: ownTokens, again: []payload{{"t2", 1, 2}, {"t2", 1, 2}}, observe: -1},
		{name: "one token, first payload", body: oneToken, again: []payload{{"t", 1, 0}}, observe: -1},
		{name: "one token, all payloads", body: oneToken, again: oneToken, observe: -1},
		{name: "one token, registration", body: oneToken, again: []payload{{"t", 1, 1}}},
		{name: "one token, deregistration", body: oneToken, again: []payload{{"t", 1, 1}}, observe: 1},
		{name: "another body", body: ownTokens, again: []payload{{"t2", 2, 0}}, observe: -1, refused: true},
		{name: "another body, then a payload", body: ownTokens, again: []payload{{"t2", 2, 0}, {"t2", 1, 2}}, observe: -1, refused: true},
		{name: "another body, two payloads", body: ownTokens, again: []payload{{"t2", 2, 0}, {"t2", 2, 1}}, observe: -1, refused: true},
		{name: "answered before", body: ownTokens, again: []payload{{"t2", 1, 2}}, observe: -1, answered: true, refused: true},
	} {
		for _, size := range []int{10, 3000} {
			t.Run(fmt.Sprintf("%s, %d bytes", test.name, size), func(t *testing.T) {
				peer, server, _ := newNotSentTestContexts(t)
				newOther := func(sender, recipient string) *oscore.Context {
					other, errC := oscore.NewContext(oscore.ContextConfig{
						UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
						MasterSecret: []byte("another secret"), SenderID: []byte(sender), RecipientID: []byte(recipient),
					})
					require.NoError(t, errC)
					return other
				}
				otherPeer := newOther("other", "server")
				processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{server, newOther("server", "other")}})
				require.NoError(t, err)
				session := newRecordingSession()
				cfg := DefaultConfig
				cfg.OSCORE = processor
				cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
				var ctx context.Context
				var token message.Token
				cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					assert.Nil(t, ctx, "the body is handled once")
					ctx, token = r.Context(), bytes.Clone(r.Token())
				}
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, nil)
				}))
				defer func() { require.NoError(t, cc.Close()) }()
				var exchange oscore.Exchange
				receive := func(payloads []payload) {
					for _, p := range payloads {
						exchange = receiveQBlock1TestPayloadWith(t, cc, peer, qBlock1TestPayload{token: p.token, observe: test.observe, tag: p.tag, num: p.num})
					}
				}
				write := func() error {
					resp := cc.AcquireMessage(ctx)
					defer cc.ReleaseMessage(resp)
					resp.SetCode(codes.Content)
					resp.SetType(message.NonConfirmable)
					resp.SetToken(token)
					resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, size)))
					return cc.WriteMessage(resp)
				}
				written := func() []*pool.Message {
					session.mu.Lock()
					defer session.mu.Unlock()
					return append([]*pool.Message(nil), session.written...)
				}
				receive(test.body)
				require.NotNil(t, ctx)
				if test.answered {
					require.NoError(t, write())
				}
				if test.otherClient {
					peer = otherPeer
				}
				receive(test.again)
				before := len(written())
				err = write()
				if test.refused {
					require.ErrorIs(t, err, oscore.ErrOSCORERequired)
					require.Len(t, written(), before)
					return
				}
				require.NoError(t, err)
				sent := written()
				require.Len(t, sent, before+1)
				outer, err := udpPoolMessageToOSCOREMessage(sent[before])
				require.NoError(t, err)
				_, err = peer.UnprotectResponse(outer, exchange)
				require.NoError(t, err)
			})
		}
	}
}

// An upload with the options of an earlier one that was answered meanwhile, or
// is no longer remembered, is another request.
func TestOSCOREQBlock1UploadSince(t *testing.T) {
	const key = "t"
	_, _, processor := newNotSentTestContexts(t)
	request := func(num int, code codes.Code, arrival uint64) (context.Context, handlerRequest) {
		var options message.Options
		if num >= 0 {
			options = append(options, message.Option{ID: message.QBlock1, Value: []byte{byte(num << 4)}})
		}
		options = append(options, message.Option{ID: message.RequestTag, Value: []byte{1}})
		return context.WithValue(context.Background(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{
			options: observationidentity.NewRequestOptions(options), arrival: arrival, token: key,
		}), handlerRequest{code: code, token: message.Token(key)}
	}
	for _, test := range []struct {
		name string
		code codes.Code
		// meanwhile runs before the last payload comes.
		meanwhile func(cc *Conn)
		// before and last are the numbers of the payload that came before
		// the last one, and of the last one, or negative for a request
		// without Q-Block1.
		before, last int
		want         uint64
	}{
		{name: "waits", code: codes.PUT, before: 1, last: 1, want: 1},
		{name: "another method", code: codes.POST, before: 1, last: 1},
		{name: "no payloads", code: codes.PUT, before: -1, last: -1},
		{name: "payload after another request", code: codes.PUT, before: -1, last: 1},
		{name: "another request after a payload", code: codes.PUT, before: 1, last: -1},
		{name: "answered meanwhile", before: 1, last: 1, code: codes.PUT, meanwhile: func(cc *Conn) {
			cc.protectedTokensLocked().SetAnswered(key, udpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "not remembered", before: 1, last: 1, code: codes.PUT, meanwhile: func(cc *Conn) { cc.protectedTokensLocked().Remove(key) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			remember := func(num int, code codes.Code, arrival uint64) {
				ctx, req := request(num, code, arrival)
				_, protected, dispatch := cc.rememberOSCORERequest(ctx, req, false)
				require.True(t, protected && dispatch)
			}
			remember(0, codes.PUT, 1)
			remember(test.before, codes.PUT, 2)
			if test.meanwhile != nil {
				test.meanwhile(cc)
			}
			remember(test.last, test.code, 3)
			state, pending := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, protectedtokens.Pending, state)
			require.Equal(t, test.want, pending.uploadedSince)
		})
	}
}
