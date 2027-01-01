package client

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/handlerlimit"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func TestUnrecognizedConfirmableNotification(t *testing.T) {
	for _, blockOption := range []message.OptionID{0, message.Block2, message.QBlock2} {
		t.Run(blockOption.String(), func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.BlockwiseEnable = true
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()

			req := cc.AcquireMessage(context.Background())
			req.SetType(message.Confirmable)
			req.SetMessageID(0x1234)
			req.SetToken([]byte{0xaa})
			req.SetCode(codes.Content)
			req.SetObserve(1)
			if blockOption != 0 {
				req.SetOptionUint32(blockOption, 8)
			}
			req.SetBody(bytes.NewReader([]byte("notification")))
			cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

			require.Equal(t, 1, session.writtenCount())
			wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, wire)
		})
	}
}

func TestExplicitResetPreservesMIDAndIsEmpty(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable, message.Acknowledgement, message.Reset} {
		t.Run(typ.String(), func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.Message().SetType(message.Reset)
				w.Message().SetCode(codes.Content)
				w.Message().SetToken([]byte{1})
				w.Message().SetOptionUint32(message.Observe, 1)
				w.Message().SetBody(bytes.NewReader([]byte("discard")))
			}
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			req := cc.AcquireMessage(context.Background())
			req.SetType(typ)
			req.SetMessageID(0x2345)
			req.SetToken([]byte{2})
			req.SetCode(codes.GET)
			cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)
			if typ == message.Acknowledgement || typ == message.Reset {
				require.Zero(t, session.writtenCount())
				return
			}
			require.Equal(t, 1, session.writtenCount())
			wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.Equal(t, []byte{0x70, 0x00, 0x23, 0x45}, wire)
		})
	}
}

func TestEmptyConfirmableWithResponseHandlerIsReset(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		w.Message().SetCode(codes.NotFound)
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x3456)
	req.SetCode(codes.Empty)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x34, 0x56}, wire)
}

func TestUnregisteredObserveResponseIsReset(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x4567)
	req.SetToken([]byte{0xaa})
	req.SetCode(codes.Content)
	req.SetObserve(1)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x45, 0x67}, wire)
}

func TestUnmatchedResponseHandlerDisposition(t *testing.T) {
	for _, test := range []struct {
		name     string
		claim    bool
		wantWire []byte
	}{
		{name: "claimed response gets Empty ACK", claim: true, wantWire: []byte{0x60, 0x00, 0x45, 0x68}},
		{name: "unclaimed response gets Empty RST", wantWire: []byte{0x70, 0x00, 0x45, 0x68}},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			handlerCalled := false
			cfg.UnmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
				handlerCalled = true
				return test.claim
			}
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			response := cc.AcquireMessage(context.Background())
			response.SetType(message.Confirmable)
			response.SetCode(codes.Content)
			response.SetMessageID(0x4568)
			response.SetToken([]byte{0xaa})
			cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)

			require.True(t, handlerCalled)
			require.Equal(t, 1, session.writtenCount())
			wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.Equal(t, test.wantWire, wire)
		})
	}
}

func TestMatchedResponseDoesNotGenerateAnotherResponse(t *testing.T) {
	tests := []struct {
		name        string
		typ         message.Type
		handlerCode codes.Code
		wantAck     bool
	}{
		{name: "CON response handler NotFound", typ: message.Confirmable, handlerCode: codes.NotFound, wantAck: true},
		{name: "NON response handler NotFound", typ: message.NonConfirmable, handlerCode: codes.NotFound},
		{name: "CON response no-op handler", typ: message.Confirmable, wantAck: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			token := message.Token{0xa1}
			handlerCalled := false
			cc.tokenHandlerContainer.Store(string(token), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				handlerCalled = true
				if test.handlerCode != codes.Empty {
					require.NoError(t, w.SetResponse(test.handlerCode, message.TextPlain, bytes.NewReader([]byte("handler payload"))))
					w.Message().SetObserve(7)
					w.Message().SetOptionBytes(message.ETag, []byte{0x12, 0x34})
				}
			})

			response := cc.AcquireMessage(context.Background())
			response.SetType(test.typ)
			response.SetCode(codes.Content)
			response.SetMessageID(0x4569)
			response.SetToken(token)
			cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)

			require.True(t, handlerCalled)
			if !test.wantAck {
				require.Zero(t, session.writtenCount(), "NON response must not trigger another response")
				return
			}
			require.Equal(t, 1, session.writtenCount())
			ack := session.lastWritten()
			require.Equal(t, codes.Empty, ack.Code())
			require.Equal(t, message.Acknowledgement, ack.Type())
			require.Equal(t, int32(0x4569), ack.MessageID())
			require.Empty(t, ack.Token())
			require.Empty(t, ack.Options())
			require.Nil(t, ack.Body())
			wire, err := ack.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.Equal(t, []byte{0x60, 0x00, 0x45, 0x69}, wire,
				"matched CON response must receive only an Empty ACK")
		})
	}
}

func TestConfirmableObserveNotificationAfterForgetIsReset(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = false
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	token := message.Token{0xab}
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetType(message.NonConfirmable)
	request.SetCode(codes.GET)
	request.SetToken(token)
	request.SetObserve(0)
	observationResult := make(chan error, 1)
	go func() {
		_, err := cc.observationHandler.NewObservation(request, func(*pool.Message) {})
		observationResult <- err
	}()

	deadline := time.Now().Add(time.Second)
	for {
		if _, ok := cc.observationHandler.GetObservationByToken(token); ok {
			break
		}
		if time.Now().After(deadline) {
			require.FailNow(t, "observation was not registered")
		}
		time.Sleep(time.Millisecond)
	}

	initial := cc.AcquireMessage(context.Background())
	initial.SetCode(codes.Content)
	initial.SetToken(token)
	initial.SetObserve(0)
	require.True(t, cc.observationHandler.HandleNotification(initial))
	cc.ReleaseMessage(initial)
	require.NoError(t, <-observationResult)
	require.True(t, cc.observationHandler.ForgetObservation(token))

	notification := cc.AcquireMessage(context.Background())
	notification.SetType(message.Confirmable)
	notification.SetMessageID(0x4568)
	notification.SetToken(token)
	notification.SetCode(codes.Content)
	notification.SetObserve(1)
	cc.ProcessReceivedMessageWithHandler(notification, cc.handleReq)

	require.Equal(t, 2, session.writtenCount(), "observation request and reset response should be written")
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x45, 0x68}, wire)
}

func TestRequestClassHandlerCodeAcknowledgesConfirmableRequest(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		w.Message().SetCode(codes.GET)
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x5678)
	req.SetToken([]byte{0xbb})
	req.SetCode(codes.GET)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x60, 0x00, 0x56, 0x78}, wire)
}

func TestEmptyAcknowledgementCacheOwnsResponse(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	const mid = int32(0x5679)
	require.NoError(t, cc.writeEmptyAcknowledgement(responseContext{reqMessageID: mid, reqID: mid, cacheResponse: true}))
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetMessageID(mid)
	request.SetType(message.Confirmable)
	request.SetCode(codes.GET)
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	writer := responsewriter.New(response, cc)
	ok, err := cc.checkResponseCache(cc.receivedMessageID(request), request, writer)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, codes.Empty, response.Code())
	require.Equal(t, message.Acknowledgement, response.Type())
	require.Equal(t, mid, response.MessageID())
	require.Empty(t, response.Token())
	require.Empty(t, response.Options())
	require.Nil(t, response.Body())
	require.Equal(t, 1, session.writtenCount())
}

func TestMatchedBlockwiseContinuationResponseTypes(t *testing.T) {
	for _, test := range []struct {
		name        string
		requestType message.Type
		wantAck     bool
	}{
		{name: "CON", requestType: message.Confirmable, wantAck: true},
		{name: "NON", requestType: message.NonConfirmable},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			const incomingMID = int32(0x6789)
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.GET)
			response.SetToken([]byte{0xaa})
			writer := responsewriter.New(response, cc)

			err := cc.processResponse(responseContext{
				reqType:         test.requestType,
				reqIsRequest:    false,
				reqMessageID:    incomingMID,
				responseHandled: true,
				cacheResponse:   true,
			}, writer)
			require.NoError(t, err)
			require.Equal(t, codes.GET, response.Code())
			require.Equal(t, message.Confirmable, response.Type())
			require.NotEqual(t, incomingMID, response.MessageID(), "continuation needs its own MID")
			if test.wantAck {
				require.Equal(t, 1, session.writtenCount())
				ack := session.lastWritten()
				require.Equal(t, codes.Empty, ack.Code())
				require.Equal(t, message.Acknowledgement, ack.Type())
				require.Equal(t, incomingMID, ack.MessageID())
				require.Empty(t, ack.Token())
			} else {
				require.Zero(t, session.writtenCount())
			}
		})
	}
}

func TestMatchedBlockwiseContinuationIsWritten(t *testing.T) {
	for _, test := range []struct {
		name        string
		requestType message.Type
		wantWrites  int
	}{
		{name: "CON", requestType: message.Confirmable, wantWrites: 2},
		{name: "NON", requestType: message.NonConfirmable, wantWrites: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cc := NewConnWithOpts(session, &cfg)
			t.Cleanup(func() {
				require.NoError(t, cc.Close())
				session.mu.Lock()
				writtenMessages := append([]*pool.Message(nil), session.written...)
				session.mu.Unlock()
				for _, written := range writtenMessages {
					written.Reset()
				}
			})

			token := message.Token{0xaa}
			cc.tokenHandlerContainer.Store(string(token), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.Message().SetCode(codes.GET)
				w.Message().SetOptionUint32(message.Block2, 1)
			})

			req := cc.AcquireMessage(context.Background())
			req.SetType(test.requestType)
			req.SetMessageID(0x6789)
			req.SetToken(token)
			req.SetCode(codes.Content)
			cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

			require.Eventually(t, func() bool {
				return session.writtenCount() == test.wantWrites
			}, time.Second, time.Millisecond)

			if test.requestType == message.Confirmable {
				ack := session.firstWritten()
				require.Equal(t, []byte{0x60, 0x00, 0x67, 0x89}, mustMarshal(t, ack))
			}
			continuation := session.lastWritten()
			require.Equal(t, codes.GET, continuation.Code())
			require.Equal(t, message.Confirmable, continuation.Type())
			require.NotEqual(t, int32(0x6789), continuation.MessageID())
			require.Equal(t, token, continuation.Token())
			block2, err := continuation.GetOptionUint32(message.Block2)
			require.NoError(t, err)
			require.Equal(t, uint32(1), block2)

			_, ok := cc.midHandlerContainer.Load(continuation.MessageID())
			require.True(t, ok, "the sent continuation must be registered for ACK cleanup")
			ack := cc.AcquireMessage(context.Background())
			ack.SetType(message.Acknowledgement)
			ack.SetCode(codes.Empty)
			ack.SetMessageID(continuation.MessageID())
			require.False(t, cc.handleSpecialMessages(ack))
			cc.ReleaseMessage(ack)
			_, ok = cc.midHandlerContainer.Load(continuation.MessageID())
			require.False(t, ok)
		})
	}
}

func mustMarshal(t *testing.T, msg *pool.Message) []byte {
	t.Helper()
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return wire
}

func TestClaimedConfirmableResponseStillAcknowledged(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	token := message.Token{0xaa}
	called := false
	cc.tokenHandlerContainer.Store(string(token), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		called = true
		require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, bytes.NewReader([]byte("handler payload"))))
		w.Message().SetObserve(7)
		w.Message().SetOptionBytes(message.ETag, []byte{0x12, 0x34})
	})
	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x1234)
	req.SetToken(token)
	req.SetCode(codes.Content)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)
	require.True(t, called)
	require.Equal(t, 1, session.writtenCount())
	ack := session.lastWritten()
	require.Equal(t, codes.Empty, ack.Code())
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, int32(0x1234), ack.MessageID())
	require.Empty(t, ack.Token())
	require.Empty(t, ack.Options())
	require.Nil(t, ack.Body())
	wire, err := ack.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x60, 0x00, 0x12, 0x34}, wire)
}

func TestCustomHandlerDoesNotClaimUnrecognizedObserveResponse(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	called := false
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		called = true
		require.Equal(t, codes.Content, r.Code())
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x1234)
	req.SetToken([]byte{0xaa})
	req.SetCode(codes.Content)
	req.SetObserve(1)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)
	require.False(t, called, "unmatched responses must not reach the application handler")
	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, wire)
}

func TestUnmatchedEmptyResetIsNotDispatched(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	called := false
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { called = true }
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	reset := cc.AcquireMessage(context.Background())
	reset.SetType(message.Reset)
	reset.SetCode(codes.Empty)
	reset.SetMessageID(0x1234)
	handled := cc.handleSpecialMessages(reset)
	require.True(t, handled)
	require.False(t, called)
	require.Zero(t, session.writtenCount())
}

func TestUnmatchedResponseDebugTrace(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	var diagnostics []string
	cfg.Debug = func(format string, args ...any) {
		diagnostics = append(diagnostics, fmt.Sprintf(format, args...))
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetMessageID(0x4568)
	req.SetToken([]byte{0xaa})
	req.SetCode(codes.Content)
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	require.Equal(t, 1, session.writtenCount())
	trace := strings.Join(diagnostics, "\n")
	require.Contains(t, trace, "udp receive: dispatch:")
	require.Contains(t, trace, "observation: unknown token")
	require.Contains(t, trace, "udp response: reject unmatched:")
}

func TestMatchedMIDResponseCarriesMatchResultToRequestHandler(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	const mid = int32(0x789a)
	handlerCalled := false
	element := &midElement{
		handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			handlerCalled = true
		},
	}
	request := cc.AcquireMessage(context.Background())
	request.SetToken([]byte("request"))
	element.private.msg = request
	cc.midHandlerContainer.Store(mid, element)
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetType(message.Acknowledgement)
	response.SetCode(codes.Content)
	response.SetMessageID(mid)
	response.SetToken([]byte("request"))
	handled := cc.handleSpecialMessages(response)
	require.False(t, handled)
	require.True(t, handlerCalled)
	require.True(t, response.MatchedByMessageID())
	response.Reset()
	require.False(t, response.MatchedByMessageID(), "reused messages must not retain MID match state")
}

func TestMatchedMIDResponseMustCarryTokenOfRequest(t *testing.T) {
	for _, tt := range []struct {
		name         string
		requestToken []byte
		token        []byte
		code         codes.Code
		matched      bool
	}{
		{name: "token of the request", requestToken: []byte("observe"), token: []byte("observe"), code: codes.Content, matched: true},
		{name: "empty acknowledgement", requestToken: []byte("observe"), code: codes.Empty, matched: true},
		{name: "another token", requestToken: []byte("observe"), token: []byte("other"), code: codes.Content},
		{name: "response without the token of the request", requestToken: []byte("observe"), code: codes.Content},
		{name: "request and response without token", code: codes.Content, matched: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			const mid = int32(0x789a)
			request := cc.AcquireMessage(context.Background())
			request.SetToken(tt.requestToken)
			element := &midElement{handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {}}
			element.private.msg = request
			cc.midHandlerContainer.Store(mid, element)
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetType(message.Acknowledgement)
			response.SetMessageID(mid)
			response.SetToken(tt.token)
			response.SetCode(tt.code)
			cc.handleSpecialMessages(response)
			require.Equal(t, tt.matched, response.MatchedByMessageID())
		})
	}
}

// The UnmatchedResponseHandler is not called while too many handlers of the
// connection run, as those that waited for the peer do.
func TestUnmatchedResponseHandlerIsBounded(t *testing.T) {
	const queueSize = 2
	const limit = 256 + queueSize
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.ReceivedMessageQueueSize = queueSize
	refused := make(chan error, 1)
	cfg.Errors = func(err error) { refused <- err }
	running, release := make(chan struct{}), make(chan struct{})
	cfg.UnmatchedResponseHandler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) bool {
		w.Conn().receivedMessageReader.TryToReplaceLoop()
		running <- struct{}{}
		<-release
		return true
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	defer close(release)
	receive := func(mid int) {
		require.NoError(t, cc.Process(nil, []byte{0x51, byte(codes.Content), byte(mid >> 8), byte(mid), 0xaa}))
	}
	for mid := range limit {
		receive(mid)
		select {
		case <-running:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the handler was not called", "response %d", mid)
		}
	}
	receive(limit)
	select {
	case err := <-refused:
		require.ErrorIs(t, err, handlerlimit.ErrTooManyHandlers)
	case <-running:
		require.FailNow(t, "the handler was called beyond the limit")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the response was not refused")
	}
}
