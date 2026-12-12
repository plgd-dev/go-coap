package client

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"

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
}

const invalidAckResetMID = int32(0x4321)

func newInvalidAckResetConn(t *testing.T) *invalidAckResetConn {
	t.Helper()
	tc := &invalidAckResetConn{session: newRecordingSession()}
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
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
	msg := pool.NewMessage(context.Background())
	msg.SetType(typ)
	msg.SetCode(code)
	msg.SetMessageID(invalidAckResetMID)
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
}

type namedDatagram struct {
	name string
	wire []byte
}

// malformedEmptyAckOrReset returns ACKs and RSTs with code 0.00 that carry
// bytes after their Message ID, so they are not Empty messages (RFC 7252
// §4.1).
func malformedEmptyAckOrReset(t *testing.T) []namedDatagram {
	t.Helper()
	out := make([]namedDatagram, 0, 6)
	for _, typ := range []message.Type{message.Acknowledgement, message.Reset} {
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
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%v-%d", tt.typ, tt.code), func(t *testing.T) {
			tc := newInvalidAckResetConn(t)
			tc.process(t, tt.typ, tt.code)
			tc.requireIgnored(t)
		})
	}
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

func TestIsInvalidAcknowledgementOrReset(t *testing.T) {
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
			}
			require.Equal(t, want, isInvalidAcknowledgementOrReset(msg), "type %v code %d", typ, code)
		}
	}
}
