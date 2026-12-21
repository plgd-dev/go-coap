package client

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// TestOSCOREHookErrorResponseRetain: the response an IncomingRequestHook
// attaches with Retain is repeated to a retransmission of a Confirmable
// request without running the hook again, also when its first write failed,
// and a duplicate of a Non-confirmable request is ignored. A response
// without Retain is not kept, so a retransmission runs the hook again.
func TestOSCOREHookErrorResponseRetain(t *testing.T) {
	for _, test := range []struct {
		name      string
		retain    bool
		typ       message.Type
		writeErr  error
		wantCalls int32
		// wantWritten is the number of responses written, the last of them
		// to the second request.
		wantWritten int
	}{
		{name: "retain", retain: true, typ: message.Confirmable, wantCalls: 1, wantWritten: 2},
		{name: "retain after a failed write", retain: true, typ: message.Confirmable, writeErr: errors.New("cannot write"), wantCalls: 1, wantWritten: 1},
		{name: "retain non-confirmable", retain: true, typ: message.NonConfirmable, wantCalls: 1, wantWritten: 1},
		{name: "no retain", typ: message.Confirmable, wantCalls: 2, wantWritten: 2},
		{name: "no retain after a failed write", typ: message.Confirmable, writeErr: errors.New("cannot write"), wantCalls: 2, wantWritten: 1},
		{name: "no retain non-confirmable", typ: message.NonConfirmable, wantCalls: 2, wantWritten: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				IncomingRequestHook: func(*oscore.Processor, message.Message) (message.Message, error) {
					calls.Add(1)
					return message.Message{}, oscore.WithErrorResponse(errors.New("rejected"), oscore.ErrorResponse{
						Code:    codes.BadRequest,
						Payload: []byte{0x01},
						Retain:  test.retain,
					})
				},
			})
			require.NoError(t, err)
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.Errors = func(error) {}
			cc := NewConnWithOpts(session, &cfg)
			defer cc.Close()

			value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: []byte{1}, SenderIDSet: true}.MarshalBinary()
			require.NoError(t, err)
			request := message.Message{
				Code: codes.POST, Type: test.typ, MessageID: 0x2345, Token: message.Token{0x48},
				Options: message.Options{{ID: message.OSCORE, Value: value}},
				Payload: []byte{0xaa, 0xbb},
			}
			wire := pool.NewMessage(context.Background())
			wire.SetMessage(request)
			datagram, err := wire.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			process := func() {
				t.Helper()
				req := cc.AcquireMessage(context.Background())
				req.SetMessage(request)
				handled, _ := cc.processIncomingOSCORERequest(req, datagram)
				cc.ReleaseMessage(req)
				require.True(t, handled)
			}

			session.setWriteError(test.writeErr)
			process()
			session.setWriteError(nil)
			process()
			require.Equal(t, test.wantCalls, calls.Load())
			require.Equal(t, test.wantWritten, session.writtenCount())
			response := session.lastWritten()
			require.NotNil(t, response)
			require.Equal(t, codes.BadRequest, response.Code())
			if test.typ == message.Confirmable {
				require.Equal(t, message.Acknowledgement, response.Type())
				require.Equal(t, int32(0x2345), response.MessageID())
			} else {
				require.Equal(t, message.NonConfirmable, response.Type())
			}
		})
	}
}
