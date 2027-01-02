package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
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

// otherExchangeScope is a connection to a peer that may observe a resource with
// the token observeToken, and whose requests with requestToken are handled by
// setting a message with that of setToken.
type otherExchangeScope struct {
	t        *testing.T
	cc       *Conn
	peer     *oscore.Context
	session  *recordingSession
	reported int
	err      error
	handled  int
	// set returns the message the handler of a request with requestToken sets.
	set func() *pool.Message
	// unanswered tells the handler not to answer other requests.
	unanswered bool
	// setAlways tells the handler to answer every request with set.
	setAlways bool
	// hijack tells the handler to take over the request and release it.
	hijack         bool
	errorsMu       sync.Mutex
	requestContext context.Context
}

const (
	otherExchangeRequestToken = "x"
	otherExchangeObserveToken = "t"
	// otherExchangeUnknownToken is that of no exchange, and
	// otherExchangePlaintextToken that of a plaintext request.
	otherExchangeUnknownToken   = "n"
	otherExchangePlaintextToken = "p"
)

func newOtherExchangeScope(t *testing.T, protect, withBlockwise bool) *otherExchangeScope {
	t.Helper()
	peer, server, _ := newNotSentTestContexts(t)
	s := &otherExchangeScope{t: t, peer: peer, session: newRecordingSession()}
	cfg := DefaultConfig
	if protect {
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
		})
		require.NoError(t, err)
		cfg.OSCORE = processor
	}
	cfg.Errors = func(err error) {
		s.errorsMu.Lock()
		defer s.errorsMu.Unlock()
		s.reported, s.err = s.reported+1, err
	}
	var opts []Option
	if withBlockwise {
		cfg.QBlockwiseMode = blockwise.QBlockwiseAuto
		opts = append(opts, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
			return blockwise.New(cc, time.Minute, func(error) {}, nil)
		}))
	}
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		s.handled++
		if s.setAlways || string(r.Token()) == otherExchangeRequestToken {
			s.requestContext = context.WithoutCancel(r.Context())
			if s.hijack {
				// As the message pool does once the application released it.
				r.Hijack()
				r.Reset()
				r.SetContext(context.Background())
			}
			w.SetMessage(s.set())
			return
		}
		if s.unanswered {
			return
		}
		var options message.Options
		if observe, err := r.Observe(); err == nil && observe == 0 {
			options = message.Options{{ID: message.Observe, Value: []byte{1}}}
		}
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")), options...))
	}
	s.cc = NewConnWithOpts(s.session, &cfg, opts...)
	t.Cleanup(func() { require.NoError(t, s.cc.Close()) })
	return s
}

func (s *otherExchangeScope) errorCount() int {
	s.errorsMu.Lock()
	defer s.errorsMu.Unlock()
	return s.reported
}

func (s *otherExchangeScope) lastError() error {
	s.errorsMu.Lock()
	defer s.errorsMu.Unlock()
	return s.err
}

func (s *otherExchangeScope) written() []*pool.Message {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	return append([]*pool.Message(nil), s.session.written...)
}

func (s *otherExchangeScope) receive(req message.Message, protect bool) oscore.Exchange {
	s.t.Helper()
	req.MessageID = s.cc.GetMessageID()
	var exchange oscore.Exchange
	if protect {
		var err error
		req, exchange, err = s.peer.ProtectRequest(req)
		require.NoError(s.t, err)
	}
	received := s.cc.AcquireMessage(context.Background())
	received.SetMessage(req)
	datagram, err := received.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(s.t, err)
	require.False(s.t, s.cc.processIncomingOSCOREMessage(received, datagram))
	s.cc.ProcessReceivedMessage(received)
	return exchange
}

// observe sends a protected FETCH request with the Observe value.
func (s *otherExchangeScope) observe(value byte) oscore.Exchange {
	s.t.Helper()
	option := message.Option{ID: message.Observe}
	if value > 0 {
		option.Value = []byte{value}
	}
	return s.receive(message.Message{
		Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
		Options: message.Options{option}, Payload: []byte("query"),
	}, true)
}

// newMessage returns a message for the handler to set.
func (s *otherExchangeScope) newMessage(token string, typ message.Type, observe int, body []byte) *pool.Message {
	msg := s.cc.AcquireMessage(context.Background())
	msg.SetCode(codes.Content)
	msg.SetToken(message.Token(token))
	msg.SetType(typ)
	if observe >= 0 {
		msg.SetObserve(uint32(observe))
	}
	msg.SetBody(bytes.NewReader(body))
	return msg
}

func (s *otherExchangeScope) unprotect(msg *pool.Message, exchange oscore.Exchange, protected bool) message.Message {
	s.t.Helper()
	require.Equal(s.t, protected, msg.HasOption(message.OSCORE))
	plain, err := udpPoolMessageToOSCOREMessage(msg)
	require.NoError(s.t, err)
	if protected {
		plain, err = s.peer.UnprotectResponse(plain, exchange)
		require.NoError(s.t, err)
	}
	return plain
}

// secondBlock returns the option of a request for the second Block2 block.
func secondBlock(t *testing.T) message.Option {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	value := make([]byte, 4)
	n, err := message.EncodeUint32(value, block)
	require.NoError(t, err)
	return message.Option{ID: message.Block2, Value: value[:n]}
}

// A notification that the handler of another request sets reaches its
// observer, protected as with WriteMessage, and the observer can fetch the rest
// of it. The request gets no response, only the ACK of a confirmable one, and
// may still be answered.
func TestHandlerMessageOfAnotherExchangeReachesIt(t *testing.T) {
	const unset = message.Unset
	for _, protectRequest := range []bool{false, true} {
		for _, qBlock := range []bool{false, true} {
			for _, reqType := range []message.Type{message.Confirmable, message.NonConfirmable} {
				for _, typ := range []message.Type{unset, message.Acknowledgement, message.NonConfirmable, message.Confirmable} {
					for _, observe := range []int{2, -1} {
						for _, size := range []int{10, 3000} {
							t.Run(fmt.Sprintf("protected=%t qblock=%t request=%v message=%v observe=%d size=%d", protectRequest, qBlock, reqType, typ, observe, size), func(t *testing.T) {
								s := newOtherExchangeScope(t, true, true)
								testHandlerMessageReachesObserver(t, s, otherExchangeMessageTest{
									protectRequest: protectRequest, qBlock: qBlock, reqType: reqType, typ: typ, observe: observe, size: size,
								})
							})
						}
					}
				}
			}
		}
	}
}

// otherExchangeMessageTest is a message of the type typ, size bytes long, with
// the Observe value observe unless it is negative, that the handler of a
// request of the type reqType sets.
type otherExchangeMessageTest struct {
	protectRequest, qBlock bool
	reqType, typ           message.Type
	observe, size          int
}

func testHandlerMessageReachesObserver(t *testing.T, s *otherExchangeScope, test otherExchangeMessageTest) {
	t.Helper()
	reqType, typ, observe, size := test.reqType, test.typ, test.observe, test.size
	body := bytes.Repeat([]byte{7}, size)
	registration := s.observe(0)
	require.Len(t, s.written(), 1)
	s.set = func() *pool.Message { return s.newMessage(otherExchangeObserveToken, typ, observe, body) }
	req := message.Message{Code: codes.GET, Type: reqType, Token: message.Token(otherExchangeRequestToken)}
	if test.qBlock {
		req.Options = message.Options{{ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024)}}}
	}
	// It returns although the ACK of a confirmable message has not come.
	exchange := s.receive(req, test.protectRequest)
	want := 2
	if reqType == message.Confirmable {
		want = 3
	}
	require.Eventually(t, func() bool { return len(s.written()) == want }, time.Second, time.Millisecond)
	var notification *pool.Message
	acks := 0
	for _, msg := range s.written()[1:] {
		if msg.Type() == message.Acknowledgement {
			acks++
			require.Equal(t, codes.Empty, msg.Code())
			require.Empty(t, msg.Token())
			continue
		}
		notification = msg
	}
	require.Equal(t, want-2, acks)
	require.NotNil(t, notification)
	wantType := typ
	if typ != message.Confirmable && typ != message.NonConfirmable {
		wantType = reqType
	}
	require.Equal(t, wantType, notification.Type())
	require.Equal(t, message.Token(otherExchangeObserveToken), notification.Token())
	plain := s.unprotect(notification, registration, true)
	require.Equal(t, body[:min(size, 1024)], plain.Payload)
	require.Equal(t, observe >= 0, plain.Options.HasOption(message.Observe))
	if wantType == message.Confirmable {
		ack := pool.NewMessage(context.Background())
		ack.SetCode(codes.Empty)
		ack.SetType(message.Acknowledgement)
		ack.SetMessageID(notification.MessageID())
		datagram, err := ack.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.NoError(t, s.cc.Process(nil, datagram))
	}

	if size > 1024 {
		continuation := message.Message{
			Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token("u"), Options: message.Options{secondBlock(t)},
		}
		// A plaintext request does not get the rest.
		handled := s.handled
		s.receive(continuation, false)
		refused := s.unprotect(s.written()[want], oscore.Exchange{}, false)
		require.Equal(t, codes.RequestEntityIncomplete, refused.Code)
		continuation.Token = message.Token("v")
		rest := s.receive(continuation, true)
		served := s.unprotect(s.written()[want+1], rest, true)
		require.Equal(t, codes.Content, served.Code)
		require.Equal(t, body[1024:2048], served.Payload)
		require.Equal(t, handled, s.handled)
	}

	// The request still waits for its answer.
	answer := s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, []byte("answer"))
	defer s.cc.ReleaseMessage(answer)
	answer.SetContext(s.requestContext)
	require.NoError(t, s.cc.WriteMessage(answer))
	last := s.written()[len(s.written())-1]
	require.Equal(t, []byte("answer"), s.unprotect(last, exchange, test.protectRequest).Payload)
	require.Zero(t, s.reported)
}

// A message for an exchange that has ended is refused and reported: a
// confirmable request is acknowledged and the connection goes on.
func TestHandlerMessageOfEndedExchangeRefused(t *testing.T) {
	for _, protectRequest := range []bool{false, true} {
		for _, qBlock := range []bool{false, true} {
			for _, size := range []int{10, 3000} {
				t.Run(fmt.Sprintf("protected=%t qblock=%t size=%d", protectRequest, qBlock, size), func(t *testing.T) {
					s := newOtherExchangeScope(t, true, true)
					s.observe(0)
					s.observe(1)
					require.Len(t, s.written(), 2)
					s.set = func() *pool.Message {
						return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, bytes.Repeat([]byte{7}, size))
					}
					req := message.Message{Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken)}
					if qBlock {
						req.Options = message.Options{{ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024)}}}
					}
					s.receive(req, protectRequest)
					require.Len(t, s.written(), 3)
					ack := s.written()[2]
					require.Equal(t, message.Acknowledgement, ack.Type())
					require.Equal(t, codes.Empty, ack.Code())
					require.Equal(t, 1, s.reported)
					require.NoError(t, s.cc.Context().Err())
				})
			}
		}
	}
}

// The reply with the token of the request is sent as before, in the ACK of a
// confirmable request. Without OSCORE, so is one with another token.
func TestHandlerMessageOfOwnExchangeUnchanged(t *testing.T) {
	for _, test := range []struct {
		name            string
		oscore, protect bool
		token           string
	}{
		{name: "protected request", oscore: true, protect: true, token: otherExchangeRequestToken},
		{name: "request in plaintext", oscore: true, token: otherExchangeRequestToken},
		{name: "without OSCORE", token: otherExchangeRequestToken},
		{name: "without OSCORE, another token", token: otherExchangeObserveToken},
	} {
		for _, withBlockwise := range []bool{false, true} {
			for _, size := range []int{10, 3000} {
				t.Run(fmt.Sprintf("%s blockwise=%t size=%d", test.name, withBlockwise, size), func(t *testing.T) {
					s := newOtherExchangeScope(t, test.oscore, withBlockwise)
					body := bytes.Repeat([]byte{7}, size)
					s.set = func() *pool.Message { return s.newMessage(test.token, message.Unset, -1, body) }
					req := message.Message{Code: codes.POST, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken)}
					exchange := s.receive(req, test.protect)
					require.Len(t, s.written(), 1)
					reply := s.written()[0]
					require.Equal(t, message.Acknowledgement, reply.Type())
					require.Equal(t, message.Token(test.token), reply.Token())
					want := body
					if withBlockwise {
						want = body[:min(size, 1024)]
					}
					require.Equal(t, want, s.unprotect(reply, exchange, test.protect).Payload)
					if !withBlockwise || size <= 1024 {
						return
					}
					req.Options = message.Options{secondBlock(t)}
					exchange = s.receive(req, test.protect)
					require.Len(t, s.written(), 2)
					require.Equal(t, 1, s.handled)
					require.Equal(t, body[1024:2048], s.unprotect(s.written()[1], exchange, test.protect).Payload)
				})
			}
		}
	}
}

// A notification of a plaintext observation that the handler of a plaintext
// request sets is sent as it is, under a new Message ID, also without
// block-wise: that of the handler may be the one of the request. The handler of
// a protected request cannot set one, as it may be the answer to that request
// with a wrong token: it is refused, and the observation goes on.
func TestHandlerMessageOfPlaintextObservation(t *testing.T) {
	const updated = "updated"
	for _, protectRequest := range []bool{false, true} {
		for _, withBlockwise := range []bool{false, true} {
			for _, qBlock := range []bool{false, true} {
				if qBlock && !withBlockwise {
					continue
				}
				t.Run(fmt.Sprintf("protected=%t blockwise=%t qblock=%t", protectRequest, withBlockwise, qBlock), func(t *testing.T) {
					s := newOtherExchangeScope(t, true, withBlockwise)
					registration := message.Message{
						Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
						Options: message.Options{{ID: message.Observe}},
					}
					if qBlock {
						registration.Options = append(registration.Options, message.Option{ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024) | 0x8}})
					}
					s.receive(registration, false)
					require.Len(t, s.written(), 1)
					usedMessageID := s.cc.GetMessageID()
					s.set = func() *pool.Message {
						msg := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, []byte(updated))
						msg.SetMessageID(usedMessageID)
						return msg
					}
					s.receive(message.Message{
						Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken),
					}, protectRequest)
					written := s.written()[1:]
					ack := written[len(written)-1]
					require.Equal(t, message.Acknowledgement, ack.Type())
					require.Equal(t, codes.Empty, ack.Code())
					if protectRequest {
						require.Len(t, written, 1)
						require.Equal(t, 1, s.reported)
						require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
						// The application may write it itself.
						notification := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 3, []byte(updated))
						defer s.cc.ReleaseMessage(notification)
						require.NoError(t, s.cc.WriteMessage(notification))
						written = s.written()[2:]
					} else {
						require.Len(t, written, 2)
						require.Zero(t, s.reported)
						require.NotEqual(t, usedMessageID, written[0].MessageID())
					}
					require.Equal(t, []byte(updated), s.unprotect(written[0], oscore.Exchange{}, false).Payload)
				})
			}
		}
	}
}

// The limit on observations holds for the answer to a registration, not for a
// notification of another observation that its handler sets: that one goes on.
func TestHandlerNotificationOverObservationLimit(t *testing.T) {
	for _, withBlockwise := range []bool{false, true} {
		t.Run(fmt.Sprintf("blockwise=%t", withBlockwise), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, withBlockwise)
			s.cc.oscoreMaxObservations = 1
			observed := s.observe(0)
			require.Len(t, s.written(), 1)
			s.set = func() *pool.Message {
				return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, []byte("updated"))
			}
			s.receive(message.Message{
				Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken),
				Options: message.Options{{ID: message.Observe}},
			}, true)
			require.Len(t, s.written(), 2)
			notification := s.unprotect(s.written()[1], observed, true)
			require.Equal(t, []byte("updated"), notification.Payload)
			assert.True(t, notification.Options.HasOption(message.Observe))
			s.cc.oscoreMu.Lock()
			defer s.cc.oscoreMu.Unlock()
			assert.Contains(t, s.cc.oscoreObservations, otherExchangeObserveToken)
			require.NoError(t, s.lastError())
		})
	}
}

// The transfer of a Q-Block2 observation registered in plaintext is served to
// plaintext requests, so nothing that the handler of a protected request sets
// is stored for it, also while a protected request with its token waits for its
// answer.
func TestHandlerMessageNotStoredForPlaintextQObservation(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	registration := message.Message{
		Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
		Options: message.Options{{ID: message.Observe}, {ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024) | 0x8}}},
	}
	s.receive(registration, false)
	before := len(s.written())
	s.unanswered = true
	registration.Options = nil
	s.receive(registration, true)
	s.set = func() *pool.Message {
		return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, -1, bytes.Repeat([]byte{7}, 3000))
	}
	s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}, true)
	require.Equal(t, 1, s.reported)
	require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
	require.Len(t, s.written(), before)
}

// A handler passed to ProcessReceivedMessageWithHandler, not that of the
// configuration, sends no message of a protected exchange as it is either.
func TestMessageOfAnotherExchangeFromPassedHandler(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended=%t", ended), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			registration := s.observe(0)
			if ended {
				s.observe(1)
			}
			before := len(s.written())
			request := s.cc.AcquireMessage(context.Background())
			request.SetMessage(message.Message{
				Code: codes.POST, Type: message.NonConfirmable, MessageID: s.cc.GetMessageID(), Token: message.Token(otherExchangeRequestToken),
			})
			s.cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.SetMessage(s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, []byte("notification")))
			})
			require.NoError(t, s.cc.Context().Err())
			if ended {
				require.Len(t, s.written(), before)
				require.Equal(t, 1, s.reported)
				return
			}
			require.Len(t, s.written(), before+1)
			require.Equal(t, []byte("notification"), s.unprotect(s.written()[before], registration, true).Payload)
		})
	}
}

// The answer to a request whose token the handler did not set is the reply to
// the request: protected for a protected one, and its blocks are served only to
// protected requests. With Q-Block2 it has the token of the request.
func TestHandlerAnswerWithoutToken(t *testing.T) {
	for _, protectRequest := range []bool{false, true} {
		for _, requestToken := range []string{otherExchangeRequestToken, ""} {
			for _, withBlockwise := range []bool{false, true} {
				for _, qBlock := range []bool{false, true} {
					for _, size := range []int{10, 3000} {
						if qBlock && (!withBlockwise || requestToken == "") {
							continue
						}
						t.Run(fmt.Sprintf("protected=%t token=%q blockwise=%t qblock=%t size=%d", protectRequest, requestToken, withBlockwise, qBlock, size), func(t *testing.T) {
							testHandlerAnswerWithoutToken(t, protectRequest, requestToken, withBlockwise, qBlock, size)
						})
					}
				}
			}
		}
	}
}

func testHandlerAnswerWithoutToken(t *testing.T, protectRequest bool, requestToken string, withBlockwise, qBlock bool, size int) {
	t.Helper()
	s := newOtherExchangeScope(t, true, withBlockwise)
	s.setAlways = true
	body := bytes.Repeat([]byte{7}, size)
	s.set = func() *pool.Message { return s.newMessage("", message.Unset, -1, body) }
	req := message.Message{Code: codes.GET, Type: message.Confirmable, Token: message.Token(requestToken)}
	if qBlock {
		req.Options = message.Options{{ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024)}}}
	}
	exchange := s.receive(req, protectRequest)
	require.NotEmpty(t, s.written())
	reply := s.written()[0]
	require.Equal(t, message.Acknowledgement, reply.Type())
	if qBlock {
		require.Equal(t, message.Token(requestToken), reply.Token())
	} else {
		require.Empty(t, reply.Token())
	}
	want := body
	if withBlockwise {
		want = body[:min(size, 1024)]
	}
	// The peer matches a reply without the token of its request by the ACK.
	reply.SetToken(message.Token(requestToken))
	require.Equal(t, want, s.unprotect(reply, exchange, protectRequest).Payload)
	require.Zero(t, s.reported)
	if !withBlockwise || qBlock || size <= 1024 {
		return
	}
	req.Options = message.Options{secondBlock(t)}
	if protectRequest {
		// Handled again, not served from the transfer.
		answer := s.set
		s.set = func() *pool.Message { return s.newMessage("", message.Unset, -1, []byte("other")) }
		s.receive(req, false)
		for _, msg := range s.written()[1:] {
			require.NotContains(t, string(s.unprotect(msg, oscore.Exchange{}, false).Payload), string(body[:10]))
		}
		s.set = answer
	}
	before := len(s.written())
	exchange = s.receive(req, protectRequest)
	require.Len(t, s.written(), before+1)
	require.Equal(t, body[1024:2048], s.unprotect(s.written()[before], exchange, protectRequest).Payload)
}

// The answer to a protected request with a token that no protected exchange
// has, also that of a plaintext request which waits for its answer, is refused,
// not sent in plaintext. The request may come in Block1 or Q-Block1 blocks.
func TestHandlerAnswerWithWrongTokenRefused(t *testing.T) {
	for _, token := range []string{otherExchangeUnknownToken, otherExchangePlaintextToken} {
		for _, withBlockwise := range []bool{false, true} {
			for _, block := range []message.OptionID{0, message.QBlock2, message.Block1, message.QBlock1} {
				for _, typ := range []message.Type{message.Unset, message.Confirmable, message.NonConfirmable} {
					for _, observe := range []int{-1, 2} {
						for _, size := range []int{10, 3000} {
							if block != 0 && !withBlockwise {
								continue
							}
							t.Run(fmt.Sprintf("token=%s blockwise=%t block=%v message=%v observe=%d size=%d", token, withBlockwise, block, typ, observe, size), func(t *testing.T) {
								testHandlerAnswerWithWrongToken(t, token, withBlockwise, block, typ, observe, size)
							})
						}
					}
				}
			}
		}
	}
}

func testHandlerAnswerWithWrongToken(t *testing.T, token string, withBlockwise bool, block message.OptionID, typ message.Type, observe, size int) {
	t.Helper()
	s := newOtherExchangeScope(t, true, withBlockwise)
	s.unanswered = true
	s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangePlaintextToken)}, false)
	require.Empty(t, s.written())
	body := bytes.Repeat([]byte{7}, size)
	s.set = func() *pool.Message { return s.newMessage(token, typ, observe, body) }
	req := message.Message{Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken)}
	switch block {
	case message.QBlock2:
		req.Options = message.Options{{ID: block, Value: []byte{byte(blockwise.SZX1024)}}}
	case message.Block1, message.QBlock1:
		req.Code = codes.PUT
		req.Payload = bytes.Repeat([]byte{1}, 1024)
		req.Options = message.Options{{ID: block, Value: []byte{byte(blockwise.SZX1024) | 0x8}}, {ID: message.RequestTag, Value: []byte{1}}}
		if block == message.QBlock1 {
			req.Options = message.Options{req.Options[0], {ID: message.Size1, Value: []byte{4, 1}}, req.Options[1]}
		}
		s.receive(req, true)
		req.Payload = []byte{1}
		req.Options[0].Value = []byte{0x10 | byte(blockwise.SZX1024)}
	}
	before := len(s.written())
	s.receive(req, true)
	require.Equal(t, 2, s.handled)
	require.Eventually(t, func() bool { return s.errorCount() == 1 && len(s.written()) > before }, time.Second, time.Millisecond)
	require.ErrorIs(t, s.lastError(), oscore.ErrOSCORERequired)
	require.NoError(t, s.cc.Context().Err())
	ack := s.written()[before]
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, codes.Empty, ack.Code())
	// Nor is it stored for a later plaintext request.
	for _, continued := range []string{token, "later"} {
		s.receive(message.Message{
			Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(continued), Options: message.Options{secondBlock(t)},
		}, false)
	}
	for _, msg := range s.written()[before:] {
		payload, err := msg.ReadBody()
		require.NoError(t, err)
		require.NotContains(t, string(payload), string(body[:10]))
	}
}

// A response of a protected request's handler is refused where it is protected
// too, not only before: the exchange of its token may end in between.
func TestProtectionRequiredWhereResponseIsProtected(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	s.unanswered = true
	s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangePlaintextToken)}, false)
	for _, token := range []string{otherExchangeUnknownToken, otherExchangePlaintextToken} {
		for _, handlerResponse := range []bool{false, true} {
			msg := s.newMessage(token, message.NonConfirmable, -1, []byte("answer"))
			ctx := context.WithValue(context.Background(), handlerResponseContextKey{}, handlerResponse)
			msg.SetContext(responseadmission.WithProtection(ctx))
			require.ErrorIs(t, s.cc.writeMessage(msg), oscore.ErrOSCORERequired)
			s.cc.ReleaseMessage(msg)
		}
	}
	require.Empty(t, s.written())
}

// A response with the OSCORE option that the handler of a protected request
// passes on is not taken for one that is protected already.
func TestHandlerAnswerWithOSCOREOption(t *testing.T) {
	for _, token := range []string{"", otherExchangeRequestToken, otherExchangeObserveToken, otherExchangeUnknownToken} {
		t.Run(fmt.Sprintf("token=%q", token), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.observe(0)
			s.set = func() *pool.Message {
				msg := s.newMessage(token, message.Unset, -1, []byte("upstream"))
				msg.SetOptionBytes(message.OSCORE, nil)
				return msg
			}
			exchange := s.receive(message.Message{
				Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken),
			}, true)
			require.Len(t, s.written(), 2)
			require.Equal(t, 1, s.reported)
			reply := s.written()[1]
			require.Equal(t, message.Acknowledgement, reply.Type())
			if token != "" && token != otherExchangeRequestToken {
				require.Equal(t, codes.Empty, reply.Code())
				require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
				return
			}
			reply.SetToken(message.Token(otherExchangeRequestToken))
			plain := s.unprotect(reply, exchange, true)
			require.Equal(t, codes.InternalServerError, plain.Code)
			require.Empty(t, plain.Payload)
		})
	}
}

// What a handler sets for a received response is no reply to a request, so it is
// left as the handler set it, also with the token of an observation.
func TestHandlerMessageForReceivedResponseUnchanged(t *testing.T) {
	for _, token := range []string{otherExchangeObserveToken, otherExchangeUnknownToken, ""} {
		t.Run(fmt.Sprintf("token=%q", token), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.observe(0)
			received := s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, nil)
			defer s.cc.ReleaseMessage(received)
			initial := s.cc.AcquireMessage(context.Background())
			w := responsewriter.New(initial, s.cc)
			set := s.newMessage(token, message.NonConfirmable, -1, []byte("set"))
			s.cc.separatingOtherExchanges(func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) { w.SetMessage(set) })(w, received)
			defer s.cc.ReleaseMessage(set)
			require.Same(t, set, w.Message())
			require.Len(t, s.written(), 1)
			require.Zero(t, s.reported)
		})
	}
}

// While a protected request without a token waits for its answer, a message
// without a token that the handler of a plaintext request sets may be that
// answer, so it is protected for it, and its blocks are not served to
// plaintext requests.
func TestHandlerMessageWithoutTokenForProtectedExchange(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	s.unanswered = true
	exchange := s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable}, true)
	require.Empty(t, s.written())
	body := bytes.Repeat([]byte{7}, 3000)
	s.set = func() *pool.Message { return s.newMessage("", message.NonConfirmable, -1, body) }
	req := message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}
	s.receive(req, false)
	require.Len(t, s.written(), 1)
	require.Equal(t, body[:1024], s.unprotect(s.written()[0], exchange, true).Payload)
	s.set = func() *pool.Message { return s.newMessage("", message.NonConfirmable, -1, []byte("other")) }
	req.Options = message.Options{secondBlock(t)}
	s.receive(req, false)
	for _, msg := range s.written()[1:] {
		payload, err := msg.ReadBody()
		require.NoError(t, err)
		require.NotContains(t, string(payload), string(body[:10]))
	}
}

// The request may also come in blocks of its protected form (Outer Block-wise),
// so that it is known to be protected only once it is reassembled.
func TestHandlerAnswerToOuterBlockwiseRequest(t *testing.T) {
	for _, token := range []string{"", otherExchangeRequestToken, otherExchangeObserveToken, otherExchangeUnknownToken} {
		for _, hijack := range []bool{false, true} {
			t.Run(fmt.Sprintf("token=%q hijack=%t", token, hijack), func(t *testing.T) {
				s := newOtherExchangeScope(t, true, true)
				registration := s.observe(0)
				s.cc.oscoreOuterBlockwise = true
				s.hijack = hijack
				observe := -1
				if token == otherExchangeObserveToken {
					observe = 2
				}
				s.set = func() *pool.Message { return s.newMessage(token, message.NonConfirmable, observe, []byte("answer")) }
				protected, exchange, err := s.peer.ProtectRequest(message.Message{
					Code: codes.PUT, Token: message.Token(otherExchangeRequestToken), Payload: bytes.Repeat([]byte{1}, 1500),
				})
				require.NoError(t, err)
				options := protected.Options
				for num, block := range [][]byte{protected.Payload[:1024], protected.Payload[1024:]} {
					protected.Payload = block
					value, err := blockwise.EncodeBlockOption(blockwise.SZX1024, int64(num), num == 0)
					require.NoError(t, err)
					protected.Options = append(append(message.Options{}, options...), message.Option{ID: message.Block1, Value: []byte{byte(value)}})
					protected.Type = message.NonConfirmable
					s.receive(protected, false)
				}
				require.Equal(t, 2, s.handled)
				// The registration is answered and the first block is acknowledged.
				written := s.written()[2:]
				if token == otherExchangeUnknownToken {
					require.Empty(t, written)
					require.Equal(t, 1, s.reported)
					require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
					return
				}
				require.Len(t, written, 1)
				require.Zero(t, s.reported)
				if token == otherExchangeObserveToken {
					exchange = registration
				} else {
					written[0].SetToken(message.Token(otherExchangeRequestToken))
				}
				written[0].Remove(message.Block1)
				require.Equal(t, []byte("answer"), s.unprotect(written[0], exchange, true).Payload)
				if token != otherExchangeObserveToken {
					// The request is answered.
					late := s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, []byte("late"))
					defer s.cc.ReleaseMessage(late)
					require.ErrorIs(t, s.cc.WriteMessage(late), oscore.ErrOSCORERequired)
				}
			})
		}
	}
}

// A refused message leaves the FETCH observation of its token, and the blocks of
// the notification that the observer retrieves, as they are.
func TestRefusedHandlerMessageKeepsPlaintextObservation(t *testing.T) {
	for _, observe := range []int{-1, 2} {
		t.Run(fmt.Sprintf("observe=%d", observe), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.receive(message.Message{
				Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
				Options: message.Options{{ID: message.Observe}}, Payload: []byte("query"),
			}, false)
			body := bytes.Repeat([]byte{7}, 3000)
			notification := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, body)
			defer s.cc.ReleaseMessage(notification)
			require.NoError(t, s.cc.WriteMessage(notification))
			require.Len(t, s.written(), 2)
			s.set = func() *pool.Message {
				return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, observe, bytes.Repeat([]byte{8}, 3000))
			}
			s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}, true)
			require.Len(t, s.written(), 2)
			require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
			s.receive(message.Message{
				Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token("later"), Options: message.Options{secondBlock(t)},
			}, false)
			require.Len(t, s.written(), 3)
			require.Equal(t, body[1024:2048], s.unprotect(s.written()[2], oscore.Exchange{}, false).Payload)
		})
	}
}

// The notification of a protected Q-Block2 observation that the handler of a
// protected request sets is sent in Q-Block2 payloads, each protected.
func TestHandlerMessageForProtectedQObservation(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	registration := s.receive(message.Message{
		Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
		Options: message.Options{{ID: message.Observe}, {ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024) | 0x8}}},
	}, true)
	before := len(s.written())
	body := bytes.Repeat([]byte{7}, 3000)
	s.set = func() *pool.Message {
		return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, body)
	}
	s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}, true)
	require.Eventually(t, func() bool {
		s.cc.CheckExpirations(time.Now())
		return len(s.written()) == before+3
	}, 5*time.Second, time.Millisecond)
	var received []byte
	for _, msg := range s.written()[before:] {
		plain := s.unprotect(msg, registration, true)
		require.True(t, plain.Options.HasOption(message.QBlock2))
		received = append(received, plain.Payload...)
	}
	require.Equal(t, body, received)
	require.Zero(t, s.errorCount())
}

// The handler of a plaintext request may pass on a protected response, as a
// proxy does.
func TestHandlerPassesOnProtectedResponse(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	s.set = func() *pool.Message {
		msg := s.newMessage(otherExchangeRequestToken, message.Unset, -1, []byte("ciphertext"))
		msg.SetOptionBytes(message.OSCORE, nil)
		return msg
	}
	s.receive(message.Message{Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken)}, false)
	require.Len(t, s.written(), 1)
	require.True(t, s.written()[0].HasOption(message.OSCORE))
	payload, err := s.written()[0].ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("ciphertext"), payload)
}

// The blocks of an answer to a protected request are served only to protected
// requests also when the handler takes over the request and releases it.
func TestHandlerReleasesRequest(t *testing.T) {
	for _, token := range []string{"", otherExchangeRequestToken, otherExchangeUnknownToken} {
		t.Run(fmt.Sprintf("token=%q", token), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.hijack = true
			body := bytes.Repeat([]byte{7}, 3000)
			s.set = func() *pool.Message { return s.newMessage(token, message.Unset, -1, body) }
			req := message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}
			exchange := s.receive(req, true)
			if token == otherExchangeUnknownToken {
				require.Empty(t, s.written())
				require.ErrorIs(t, s.err, oscore.ErrOSCORERequired)
				return
			}
			require.Len(t, s.written(), 1)
			reply := s.written()[0]
			reply.SetToken(req.Token)
			require.Equal(t, body[:1024], s.unprotect(reply, exchange, true).Payload)
			s.set = func() *pool.Message { return s.newMessage(token, message.Unset, -1, []byte("other")) }
			req.Options = message.Options{secondBlock(t)}
			s.receive(req, false)
			for _, msg := range s.written()[1:] {
				payload, err := msg.ReadBody()
				require.NoError(t, err)
				require.NotContains(t, string(payload), string(body[:10]))
			}
			before := len(s.written())
			exchange = s.receive(req, true)
			require.Len(t, s.written(), before+1)
			require.Equal(t, body[1024:2048], s.unprotect(s.written()[before], exchange, true).Payload)
		})
	}
}

// A notification whose observation the peer registers again before it is
// protected has lost its later blocks, so it is not sent for the renewed
// registration, and the application can write it again.
func TestNotificationNotSentWhenRegisteredAgainMeanwhile(t *testing.T) {
	for _, test := range []struct {
		typ     message.Type
		observe int
	}{
		{message.NonConfirmable, 2}, {message.NonConfirmable, -1}, {message.Confirmable, 2}, {message.Confirmable, -1},
	} {
		t.Run(fmt.Sprintf("%v observe=%d", test.typ, test.observe), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.observe(0)
			body := bytes.Repeat([]byte{7}, 3000)
			var renewed oscore.Exchange
			notification := s.newMessage(otherExchangeObserveToken, test.typ, test.observe, body)
			defer s.cc.ReleaseMessage(notification)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			notification.SetContext(ctx)
			restore := s.cc.withObservationRequestInfo(notification)
			withdraw := responseadmission.Announce(notification, func() error { return s.cc.checkAnsweredRequest(notification) })
			err := s.cc.blockWise.WriteMessage(notification, s.cc.blockwiseSZX, s.cc.session.MaxMessageSize(), s.cc.peerEndpoint(), func(first *pool.Message) error {
				renewed = s.observe(0)
				return s.cc.writeMessage(first)
			})
			withdraw()
			restore()
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, err, &notSent)
			require.Len(t, s.written(), 2, "only the two registrations are answered")

			again := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 3, body)
			defer s.cc.ReleaseMessage(again)
			require.NoError(t, s.cc.WriteMessage(again))
			require.Len(t, s.written(), 3)
			require.Equal(t, body[:1024], s.unprotect(s.written()[2], renewed, true).Payload)
			rest := s.receive(message.Message{
				Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token("v"),
				Options: message.Options{secondBlock(t)}, Payload: []byte("query"),
			}, true)
			require.Equal(t, body[1024:2048], s.unprotect(s.written()[3], rest, true).Payload)
		})
	}
}

// The connection does not write a protected Q-Block payload that is not
// admitted, and writes one in plaintext as before.
func TestQBlockPayloadNotAdmitted(t *testing.T) {
	refused := errors.New("refused")
	for _, protected := range []bool{false, true} {
		for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
			if !protected && typ == message.Confirmable {
				continue // It would wait for its acknowledgement.
			}
			t.Run(fmt.Sprintf("protected=%t type=%v", protected, typ), func(t *testing.T) {
				s := newOtherExchangeScope(t, protected, true)
				before := 0
				if protected {
					s.observe(0)
					before = 1
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				payload := s.newMessage(otherExchangeObserveToken, typ, 2, []byte("payload"))
				defer s.cc.ReleaseMessage(payload)
				payload.SetContext(responseadmission.WithAdmit(ctx, func() error { return refused }))
				err := s.cc.SendQBlock(payload)
				if !protected {
					require.NoError(t, err)
					require.Len(t, s.written(), 1)
					return
				}
				var notSent *client.RequestNotSentError
				require.ErrorAs(t, err, &notSent)
				require.ErrorIs(t, err, refused)
				require.Len(t, s.written(), before)
			})
		}
	}
}

// A reply with the OSCORE option that a handler passed to
// ProcessReceivedMessageWithHandler sets is replaced as well, except for a
// plaintext request.
func TestPassedHandlerAnswerWithOSCOREOption(t *testing.T) {
	for _, protect := range []bool{false, true} {
		for _, outer := range []bool{false, true} {
			t.Run(fmt.Sprintf("protected=%t outer=%t", protect, outer), func(t *testing.T) {
				s := newOtherExchangeScope(t, true, true)
				s.cc.oscoreOuterBlockwise = outer
				req := message.Message{
					Code: codes.GET, Type: message.Confirmable, MessageID: s.cc.GetMessageID(), Token: message.Token(otherExchangeRequestToken),
				}
				var exchange oscore.Exchange
				if protect {
					var err error
					req, exchange, err = s.peer.ProtectRequest(req)
					require.NoError(t, err)
				}
				request := s.cc.AcquireMessage(context.Background())
				request.SetMessage(req)
				datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.False(t, s.cc.processIncomingOSCOREMessage(request, datagram))
				s.cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					msg := s.newMessage(otherExchangeRequestToken, message.Unset, -1, []byte("upstream"))
					msg.SetOptionBytes(message.OSCORE, nil)
					w.SetMessage(msg)
				})
				require.Len(t, s.written(), 1)
				reply := s.written()[0]
				if !protect {
					body, err := reply.ReadBody()
					require.NoError(t, err)
					require.Equal(t, []byte("upstream"), body)
					require.Zero(t, s.errorCount())
					return
				}
				plain := s.unprotect(reply, exchange, true)
				require.Equal(t, codes.InternalServerError, plain.Code)
				require.Empty(t, plain.Payload)
				require.ErrorIs(t, s.lastError(), oscore.ErrNestedOSCOREOption)
			})
		}
	}
}

// With Outer Block-wise, the reply of the configured handler to a protected
// request in one message is protected before it is written: it is sent as it is.
func TestHandlerAnswerWithOuterBlockwise(t *testing.T) {
	for _, size := range []int{10, 3000} {
		t.Run(fmt.Sprintf("size=%d", size), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			s.cc.oscoreOuterBlockwise = true
			body := bytes.Repeat([]byte{7}, size)
			s.set = func() *pool.Message { return s.newMessage(otherExchangeRequestToken, message.Unset, -1, body) }
			exchange := s.receive(message.Message{
				Code: codes.GET, Type: message.Confirmable, Token: message.Token(otherExchangeRequestToken),
			}, true)
			require.Zero(t, s.errorCount())
			require.Len(t, s.written(), 1)
			if size > 1024 {
				require.True(t, s.written()[0].HasOption(message.OSCORE))
				return // The payload is the first block of the protected reply.
			}
			plain := s.unprotect(s.written()[0], exchange, true)
			require.Equal(t, codes.Content, plain.Code)
			require.Equal(t, body, plain.Payload)
		})
	}
}

// The handler of a protected registration answers it with a separate response
// without Observe, and then returns a reply with Observe. When a plaintext
// request reused the token in between, the token is that of this request: the
// reply registers no observation, which would block its answer and later
// plaintext requests.
func TestLateRegistrationReplyAfterPlaintextRequest(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended=%t", ended), func(t *testing.T) {
			s := newOtherExchangeScope(t, true, true)
			var plaintext context.Context
			s.set = func() *pool.Message {
				registration := context.WithoutCancel(s.requestContext)
				answer := s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, []byte("answer"))
				defer s.cc.ReleaseMessage(answer)
				if ended {
					answer.SetObserve(1)
				}
				answer.SetContext(registration)
				require.NoError(t, s.cc.WriteMessage(answer))
				if ended {
					s.cc.CancelObservation(message.Token(otherExchangeRequestToken))
				}
				received := s.cc.AcquireMessage(context.Background())
				received.SetMessage(message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: s.cc.GetMessageID(), Token: message.Token(otherExchangeRequestToken)})
				datagram, err := received.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.False(t, s.cc.processIncomingOSCOREMessage(received, datagram))
				s.cc.ProcessReceivedMessageWithHandler(received, func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					plaintext = context.WithoutCancel(r.Context())
				})
				return s.newMessage(otherExchangeRequestToken, message.NonConfirmable, 2, []byte("late"))
			}
			exchange := s.receive(message.Message{
				Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken), Options: message.Options{{ID: message.Observe}},
			}, true)
			require.NotNil(t, plaintext, "the plaintext request is handled")
			require.Len(t, s.written(), 2)
			require.Equal(t, []byte("late"), s.unprotect(s.written()[1], exchange, true).Payload)
			require.Empty(t, s.cc.oscoreObservations)

			if !ended {
				answer := s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, []byte("deferred"))
				defer s.cc.ReleaseMessage(answer)
				answer.SetContext(plaintext)
				require.NoError(t, s.cc.WriteMessage(answer))
				require.Equal(t, []byte("deferred"), s.unprotect(s.written()[2], oscore.Exchange{}, false).Payload)
			}
			handled := s.handled
			s.set = func() *pool.Message {
				return s.newMessage(otherExchangeRequestToken, message.NonConfirmable, -1, []byte("plain"))
			}
			s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token(otherExchangeRequestToken)}, false)
			require.Equal(t, handled+1, s.handled, "later plaintext requests are handled")
		})
	}
}

// unseekableBody fails when its size is determined.
type unseekableBody struct{ *bytes.Reader }

func (unseekableBody) Seek(int64, int) (int64, error) { return 0, errUnseekable }

var errUnseekable = errors.New("cannot seek")

// A separate response whose blocks cannot be prepared was not sent: the request
// still waits for its answer.
func TestSeparateResponseNotPrepared(t *testing.T) {
	s := newOtherExchangeScope(t, true, true)
	s.unanswered = true
	exchange := s.receive(message.Message{Code: codes.GET, Type: message.NonConfirmable, Token: message.Token("a")}, true)
	response := s.newMessage("a", message.NonConfirmable, -1, nil)
	defer s.cc.ReleaseMessage(response)
	response.SetBody(unseekableBody{bytes.NewReader(make([]byte, 3000))})
	err := s.cc.WriteMessage(response)
	var notSent *client.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, errUnseekable)
	require.Empty(t, s.written())
	again := s.newMessage("a", message.NonConfirmable, -1, []byte("again"))
	defer s.cc.ReleaseMessage(again)
	require.NoError(t, s.cc.WriteMessage(again))
	require.Equal(t, []byte("again"), s.unprotect(s.written()[0], exchange, true).Payload)
}

// While the handler of a renewed Q-Block registration runs, a notification fails
// as not sent, with and without OSCORE. Once the registration is refused, it
// fails for good.
func TestQBlockNotificationWhileRegistrationHandled(t *testing.T) {
	for _, protect := range []bool{false, true} {
		for _, refuse := range []bool{false, true} {
			t.Run(fmt.Sprintf("protected=%t refuse=%t", protect, refuse), func(t *testing.T) {
				s := newOtherExchangeScope(t, protect, true)
				s.setAlways = true
				body := bytes.Repeat([]byte{7}, 3000)
				write := func() error {
					notification := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 2, body)
					defer s.cc.ReleaseMessage(notification)
					return s.cc.WriteMessage(notification)
				}
				register := func() {
					s.receive(message.Message{
						Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
						Options: message.Options{
							{ID: message.Observe}, {ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024) | 0x8}},
						},
						Payload: []byte("query"),
					}, protect)
				}
				s.set = func() *pool.Message {
					return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 1, []byte("initial"))
				}
				register()
				require.NoError(t, write())
				s.set = func() *pool.Message {
					var notSent *client.RequestNotSentError
					require.ErrorAs(t, write(), &notSent)
					observe := 3
					if refuse {
						observe = -1
					}
					return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, observe, []byte("renewed"))
				}
				register()
				err := write()
				if !refuse {
					require.NoError(t, err)
					return
				}
				var notSent *client.RequestNotSentError
				if protect {
					// OSCORE refuses it first: the exchange has ended.
					require.ErrorIs(t, err, oscore.ErrOSCORERequired)
					return
				}
				require.ErrorIs(t, err, blockwise.ErrQBlockObservationCanceled)
				require.NotErrorAs(t, err, &notSent)
			})
		}
	}
}

// A final Q-Block notification that does not fit in a datagram was not sent: the
// observation goes on, with and without OSCORE.
func TestQBlockFinalNotificationOverDatagramLimit(t *testing.T) {
	for _, protect := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protect), func(t *testing.T) {
			s := newOtherExchangeScope(t, protect, true)
			s.setAlways = true
			s.set = func() *pool.Message {
				return s.newMessage(otherExchangeObserveToken, message.NonConfirmable, 1, []byte("initial"))
			}
			s.receive(message.Message{
				Code: codes.FETCH, Type: message.NonConfirmable, Token: message.Token(otherExchangeObserveToken),
				Options: message.Options{
					{ID: message.Observe}, {ID: message.QBlock2, Value: []byte{byte(blockwise.SZX1024) | 0x8}},
				},
				Payload: []byte("query"),
			}, protect)
			write := func() error {
				final := s.newMessage(otherExchangeObserveToken, message.NonConfirmable, -1, bytes.Repeat([]byte{7}, 100))
				defer s.cc.ReleaseMessage(final)
				return s.cc.WriteMessage(final)
			}
			sent := len(s.written())
			limit := s.cc.qDatagramLimit
			s.cc.qDatagramLimit = 50
			err := write()
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, err, &notSent)
			require.ErrorIs(t, err, blockwise.ErrQBlockTooLarge)
			require.Len(t, s.written(), sent)
			s.cc.qDatagramLimit = limit
			require.NoError(t, write())
			require.Len(t, s.written(), sent+1)
		})
	}
}

// A response whose options exceed the datagram limit is replaced with 4.13 for a
// request with Q-Block2, also when it exceeds any datagram. The 4.13 is cached:
// a duplicate of the request gets it again.
func TestQBlockResponseOverDatagramLimitIsRepeatedToDuplicate(t *testing.T) {
	s := newOtherExchangeScope(t, false, true)
	s.setAlways = true
	s.set = func() *pool.Message {
		response := s.newMessage(otherExchangeObserveToken, message.Acknowledgement, -1, []byte("body"))
		for range 300 {
			response.AddOptionBytes(message.LocationQuery, make([]byte, 255))
		}
		return response
	}
	request := s.newMessage(otherExchangeObserveToken, message.Confirmable, -1, nil)
	defer s.cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetMessageID(77)
	request.SetOptionUint32(message.QBlock2, uint32(blockwise.SZX1024)|0x8)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	for n := 1; n <= 3; n++ {
		require.NoError(t, s.cc.Process(nil, bytes.Clone(datagram)))
		require.Eventually(t, func() bool { return len(s.written()) == n }, 5*time.Second, time.Millisecond, "response %d was not sent", n)
		written := s.written()
		require.Equal(t, codes.RequestEntityTooLarge, written[n-1].Code())
		require.Equal(t, message.Acknowledgement, written[n-1].Type())
		require.Equal(t, int32(77), written[n-1].MessageID())
	}
	require.Equal(t, 1, s.handled)
	require.Equal(t, 1, s.errorCount())
}

// A response written once the connection is closed was not sent.
func TestResponseOfClosedConnectionNotSent(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			s := newOtherExchangeScope(t, false, true)
			require.NoError(t, s.cc.Close())
			s.session.Close()
			require.Error(t, s.cc.Context().Err())
			response := s.newMessage(otherExchangeObserveToken, typ, 2, []byte("late"))
			defer s.cc.ReleaseMessage(response)
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, s.cc.WriteMessage(response), &notSent)
			require.Empty(t, s.written())
		})
	}
}
