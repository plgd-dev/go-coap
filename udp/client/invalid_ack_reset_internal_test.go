package client

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

type invalidAckResetConn struct {
	cc             *Conn
	session        *recordingSession
	handlerCalls   atomic.Int32
	monitorCalls   atomic.Int32
	midHandlerCall atomic.Int32
	errorCalls     atomic.Int32
}

const invalidAckResetMID = int32(0x4321)

func newInvalidAckResetConn(t *testing.T) *invalidAckResetConn {
	t.Helper()
	tc := &invalidAckResetConn{session: newRecordingSession()}
	cfg := DefaultConfig
	cfg.Errors = func(error) { tc.errorCalls.Add(1) }
	cfg.BlockwiseEnable = false
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		tc.handlerCalls.Add(1)
	}
	tc.cc = NewConnWithOpts(tc.session, &cfg)
	tc.cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
		tc.monitorCalls.Add(1)
		return false, nil
	}
	t.Cleanup(func() {
		_ = tc.cc.Close()
		_ = tc.session.Close()
	})
	// Pending Confirmable message awaiting its Acknowledgement or Reset.
	tc.cc.midHandlerContainer.Store(invalidAckResetMID, &midElement{
		handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			tc.midHandlerCall.Add(1)
		},
	})
	return tc
}

func (tc *invalidAckResetConn) process(t *testing.T, typ message.Type, code codes.Code) {
	t.Helper()
	var token []byte
	if code != codes.Empty {
		token = []byte("pending")
	}
	tc.processWire(t, marshalAckOrReset(t, typ, code, token, nil, nil))
}

func (tc *invalidAckResetConn) processWire(t *testing.T, wire []byte) {
	t.Helper()
	require.NoError(t, tc.cc.Process(nil, wire))
}

func marshalAckOrReset(t *testing.T, typ message.Type, code codes.Code, token []byte, opts message.Options, payload []byte) []byte {
	t.Helper()
	return marshalWithMID(t, typ, code, invalidAckResetMID, token, opts, payload)
}

func marshalWithMID(t *testing.T, typ message.Type, code codes.Code, mid int32, token []byte, opts message.Options, payload []byte) []byte {
	t.Helper()
	msg := pool.NewMessage(context.Background())
	msg.SetType(typ)
	msg.SetCode(code)
	msg.SetMessageID(mid)
	msg.SetToken(token)
	msg.ResetOptionsTo(opts)
	if payload != nil {
		msg.SetBody(bytes.NewReader(payload))
	}
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return wire
}

// requireIgnored asserts that the processed message had no effect.
func (tc *invalidAckResetConn) requireIgnored(t *testing.T) {
	t.Helper()
	_, pending := tc.cc.midHandlerContainer.Load(invalidAckResetMID)
	require.True(t, pending, "the pending Confirmable message must stay pending")
	require.Zero(t, tc.midHandlerCall.Load(), "the MID handler must not run")
	require.Zero(t, tc.monitorCalls.Load(), "the request monitor must not see the message")
	require.Zero(t, tc.handlerCalls.Load(), "the handler must not see the message")
	require.Zero(t, tc.session.writtenCount(), "nothing must be sent in reply")
	require.Zero(t, tc.errorCalls.Load(), "a silently ignored message must not be reported")
}

type namedDatagram struct {
	name string
	wire []byte
}

// malformedEmptyAckOrReset returns ACKs, RSTs and NONs with code 0.00 that
// carry bytes after their Message ID, so they are not Empty messages (RFC 7252
// §4.1).
func malformedEmptyAckOrReset(t *testing.T) []namedDatagram {
	t.Helper()
	out := make([]namedDatagram, 0, 9)
	for _, typ := range []message.Type{message.Acknowledgement, message.Reset, message.NonConfirmable} {
		out = append(out,
			namedDatagram{fmt.Sprintf("%v-token", typ), marshalAckOrReset(t, typ, codes.Empty, []byte("pending"), nil, nil)},
			namedDatagram{fmt.Sprintf("%v-option", typ), marshalAckOrReset(t, typ, codes.Empty, nil, message.Options{{ID: message.ContentFormat, Value: []byte{0}}}, nil)},
			namedDatagram{fmt.Sprintf("%v-payload", typ), marshalAckOrReset(t, typ, codes.Empty, nil, nil, []byte("x"))},
		)
	}
	return out
}

// RFC 7252 §4.2: an Acknowledgement carrying a code with a reserved class and a
// Reset that is not Empty are rejected by silently ignoring them.
func TestInvalidAcknowledgementOrResetIsSilentlyIgnored(t *testing.T) {
	cases := []struct {
		typ  message.Type
		code codes.Code
	}{
		{message.Acknowledgement, 32},
		{message.Acknowledgement, 63},
		{message.Acknowledgement, 192},
		{message.Acknowledgement, 223},
		{message.Acknowledgement, 224},
		{message.Acknowledgement, 255},
		{message.Reset, codes.Content},
		{message.Reset, codes.GET},
		// RFC 7252 §4.3: a Non-confirmable message must not be Empty.
		{message.NonConfirmable, codes.Empty},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%v-%d", tt.typ, tt.code), func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			tc.process(t, tt.typ, tt.code)
			tc.requireIgnored(t)
		})
	}
}

// A Q-Block option does not change how an invalid ACK or RST is handled.
func TestInvalidAcknowledgementOrResetWithQBlockIsSilentlyIgnored(t *testing.T) {
	qBlock := message.Options{{ID: message.QBlock2, Value: []byte{0x08}}}
	cases := []struct {
		typ  message.Type
		code codes.Code
	}{
		{message.Acknowledgement, 32},
		{message.Acknowledgement, 224},
		{message.Reset, codes.Content},
		{message.Reset, codes.GET},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%v-%d", tt.typ, tt.code), func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			tc.processWire(t, marshalAckOrReset(t, tt.typ, tt.code, []byte("pending"), qBlock, []byte("x")))
			tc.requireIgnored(t)
		})
	}
}

// RFC 7252 §4.1 and §4.2: a Confirmable message with code 0.00 that is not
// Empty is a message format error, rejected with a Reset. Process reports it
// as a MalformedMessageError, on which the session sends the Empty RST; the
// request monitor and handlers never see it.
func TestMalformedEmptyConfirmableIsReportedAsMalformed(t *testing.T) {
	for name, wire := range map[string][]byte{
		"token":   marshalWithMID(t, message.Confirmable, codes.Empty, 0x1111, []byte("tok"), nil, nil),
		"option":  marshalWithMID(t, message.Confirmable, codes.Empty, 0x1111, nil, message.Options{{ID: message.ContentFormat, Value: []byte{0}}}, nil),
		"payload": marshalWithMID(t, message.Confirmable, codes.Empty, 0x1111, nil, nil, []byte("x")),
	} {
		t.Run(name, func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			err := tc.cc.Process(nil, wire)
			var malformedErr *MalformedMessageError
			require.ErrorAs(t, err, &malformedErr)
			require.True(t, malformedErr.HasHeader)
			require.False(t, malformedErr.InvalidVersion)
			require.Equal(t, message.Confirmable, malformedErr.Type)
			require.Equal(t, int32(0x1111), malformedErr.MessageID)
			require.Zero(t, tc.monitorCalls.Load())
			require.Zero(t, tc.handlerCalls.Load())
			require.Zero(t, tc.session.writtenCount())
		})
	}
}

// A CoAP ping, an Empty CON, is still answered with an Empty RST.
func TestEmptyConfirmableIsStillAPing(t *testing.T) {
	tc := newInvalidAckResetConn(t)
	require.NoError(t, tc.cc.Process(nil, marshalWithMID(t, message.Confirmable, codes.Empty, 0x2222, nil, nil, nil)))
	require.Eventually(t, func() bool { return tc.session.writtenCount() == 1 }, time.Second, 5*time.Millisecond)
	rst := tc.session.lastWritten()
	require.Equal(t, message.Reset, rst.Type())
	require.Equal(t, codes.Empty, rst.Code())
	require.Equal(t, int32(0x2222), rst.MessageID())
}

// RFC 7252 §4.2: an ACK carrying a request with a Block2 option is silently
// ignored by default. It does not confirm the pending Confirmable message,
// reaches neither the request monitor nor a handler, and gets no reply. Only
// with Config.LegacyACKBlock2Continuation is such an ACK processed, and then
// only when it acknowledges a pending Block2 block (tested with that option).
func TestAcknowledgementCarryingBlock2RequestIsIgnoredByDefault(t *testing.T) {
	tc := newInvalidAckResetConn(t)
	block2 := message.Options{{ID: message.Block2, Value: []byte{0x10}}}
	tc.processWire(t, marshalAckOrReset(t, message.Acknowledgement, codes.GET, []byte("pending"), block2, nil))
	require.Zero(t, tc.monitorCalls.Load(), "the request monitor must not see the message")
	require.Zero(t, tc.handlerCalls.Load(), "the handler must not run")
	require.Zero(t, tc.midHandlerCall.Load(), "the pending message must not be confirmed")
	require.Zero(t, tc.session.writtenCount(), "nothing must be sent in reply")
}

// With ProcessNonBlocking and a full received message queue, an ignored ACK or
// RST is still dropped silently: it is not reported as a dropped message, and
// the pending Confirmable message keeps waiting for a valid ACK.
func TestProcessNonBlockingIgnoresInvalidAckOrResetWhenQueueIsFull(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	handlerStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.ReceivedMessageQueueSize = 1
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			handlerStarted <- struct{}{}
			<-release
		}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()
	defer close(release)
	var midHandlerCalls atomic.Int32
	cc.midHandlerContainer.Store(invalidAckResetMID, &midElement{
		handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			midHandlerCalls.Add(1)
		},
	})
	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalWithMID(t, message.NonConfirmable, codes.GET, 1, []byte{0x10}, nil, nil),
		marshalWithMID(t, message.NonConfirmable, codes.GET, 2, []byte{0x11}, nil, nil))

	datagrams := append(malformedEmptyAckOrReset(t),
		namedDatagram{"reserved-class ACK", marshalAckOrReset(t, message.Acknowledgement, 224, []byte("pending"), nil, nil)},
		namedDatagram{"non-empty RST", marshalAckOrReset(t, message.Reset, codes.Content, []byte("pending"), nil, nil)},
	)
	for _, d := range datagrams {
		require.NoError(t, cc.ProcessNonBlocking(nil, d.wire), d.name)
	}
	_, pending := cc.midHandlerContainer.Load(invalidAckResetMID)
	require.True(t, pending, "the pending Confirmable message must stay pending")
	require.Zero(t, midHandlerCalls.Load())
}

// RFC 7252 §4.1 and §4.2: an ACK or RST with code 0.00 that carries a token,
// options or a payload is a message format error and is silently ignored.
func TestMalformedEmptyAcknowledgementOrResetIsSilentlyIgnored(t *testing.T) {
	for _, tt := range malformedEmptyAckOrReset(t) {
		t.Run(tt.name, func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			tc.processWire(t, tt.wire)
			tc.requireIgnored(t)
		})
	}
}

func TestValidAcknowledgementOrResetCompletesPendingConfirmable(t *testing.T) {
	cases := []struct {
		typ  message.Type
		code codes.Code
	}{
		{message.Acknowledgement, codes.Empty},
		{message.Reset, codes.Empty},
		{message.Acknowledgement, codes.Content},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%v-%v", tt.typ, tt.code), func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			tc.process(t, tt.typ, tt.code)

			_, pending := tc.cc.midHandlerContainer.Load(invalidAckResetMID)
			require.False(t, pending, "the pending Confirmable message must be completed")
			require.Equal(t, int32(1), tc.midHandlerCall.Load())
		})
	}
}

func TestIsSilentlyIgnoredMessage(t *testing.T) {
	for code := 0; code <= 255; code++ {
		c := codes.Code(code)
		reservedClass := c >= 32 && c < 64 || c >= 192
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable, message.Acknowledgement, message.Reset} {
			msg := pool.NewMessage(context.Background())
			msg.SetType(typ)
			msg.SetCode(c)
			var want bool
			switch typ {
			case message.Acknowledgement:
				want = reservedClass
			case message.Reset:
				want = c != codes.Empty
			case message.NonConfirmable:
				want = c == codes.Empty || reservedClass
			}
			require.Equal(t, want, isSilentlyIgnoredMessage(msg), "type %v code %d", typ, code)
			require.Equal(t, typ == message.Confirmable && reservedClass, isReservedClassConfirmable(msg), "type %v code %d", typ, code)
			require.False(t, isMalformedEmptyConfirmable(msg), "type %v code %d", typ, code)
		}
	}
	// Code 0.00 with anything after the Message ID is not Empty.
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable, message.Acknowledgement, message.Reset} {
		for name, set := range map[string]func(*pool.Message){
			"token":   func(m *pool.Message) { m.SetToken([]byte{1}) },
			"option":  func(m *pool.Message) { m.SetOptionUint32(message.ContentFormat, 0) },
			"payload": func(m *pool.Message) { m.SetBody(bytes.NewReader([]byte{1})) },
			"token, option and payload": func(m *pool.Message) {
				m.SetToken([]byte{1})
				m.SetOptionUint32(message.ContentFormat, 0)
				m.SetBody(bytes.NewReader([]byte{1}))
			},
		} {
			msg := pool.NewMessage(context.Background())
			msg.SetType(typ)
			msg.SetCode(codes.Empty)
			set(msg)
			require.Equal(t, typ != message.Confirmable, isSilentlyIgnoredMessage(msg), "type %v %s", typ, name)
			require.Equal(t, typ == message.Confirmable, isMalformedEmptyConfirmable(msg), "type %v %s", typ, name)
		}
	}
}
