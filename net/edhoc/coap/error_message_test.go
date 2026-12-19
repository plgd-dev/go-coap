package coap

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// splitConnID splits the payload of a request carrying message_3 into the
// encoded C_R and message_3.
func splitConnID(t *testing.T, req3 []byte) ([]byte, []byte) {
	t.Helper()
	d := cbor.NewDecoder(req3)
	cR, err := d.ID()
	require.NoError(t, err)
	return cbor.AppendID(nil, cR), d.Rest()
}

// TestResponderDoesNotAnswerErrorMessage: an EDHOC error message in place of
// message_1 or message_3 ends the handshake and gets no error message back
// (RFC 9528, Section 6), also when it is malformed or has ERR_CODE 0, and
// also when its C_R has no handshake.
func TestResponderDoesNotAnswerErrorMessage(t *testing.T) {
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "no"})
	t.Run("message_1", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{})
		code, payload := f.serve(append([]byte{cborTrue}, errMsg...))
		require.Equal(t, codes.BadRequest, code)
		require.Empty(t, payload)
		require.Empty(t, f.responder.pending)
	})

	for name, msg := range map[string][]byte{
		"ERR_CODE 1": errMsg,
		"ERR_CODE 0": {0x00, 0xf6},
		"malformed":  {0x01},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{})
			req3 := f.start(0x01)
			cR, _ := splitConnID(t, req3)
			code, payload := f.serve(append(cR, msg...))
			require.Equal(t, codes.BadRequest, code)
			require.Empty(t, payload)
			// The handshake is over: message_3 is rejected now.
			code, payload = f.serve(req3)
			requireEDHOCError(t, code, payload)
			// An error message for no handshake is not answered either.
			code, payload = f.serve(append(cR, msg...))
			require.Equal(t, codes.BadRequest, code)
			require.Empty(t, payload)
		})
	}
}

// TestResponderConnIDLength: a C_I or C_R too long to be an OSCORE ID fails
// the handshake at message_1, not after message_3.
func TestResponderConnIDLength(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	maxLen := edhoc.Suite2.MaxOSCOREIDLength()
	for _, n := range []int{maxLen, maxLen + 1} {
		initiator, err := edhoc.NewInitiator(f.initiator, bytes.Repeat([]byte{0x11}, n))
		require.NoError(t, err)
		msg1, err := initiator.WriteMessage1()
		require.NoError(t, err)
		code, payload := f.serve(append([]byte{cborTrue}, msg1...))
		if n == maxLen {
			require.Equal(t, codes.Changed, code)
			continue
		}
		requireEDHOCError(t, code, payload)
	}
	require.Len(t, f.responder.pending, 1)

	long := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) {
		return bytes.Repeat([]byte{0x22}, maxLen+1), nil
	}})
	initiator, err := edhoc.NewInitiator(long.initiator, []byte{0x01})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, payload, err := long.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, append([]byte{cborTrue}, msg1...)), long.processor)
	require.Error(t, err)
	require.Equal(t, codes.InternalServerError, code)
	require.NotEmpty(t, payload)
	require.Empty(t, long.responder.pending)
}

// occupyRecipientID adds a context with Recipient ID id to processor, so
// that a session context with it cannot be added.
func occupyRecipientID(t *testing.T, processor *oscore.Processor, id []byte) {
	t.Helper()
	held, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:     []byte{0x7f}, RecipientID: id,
		UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	require.NoError(t, processor.AddContext(held))
}

// TestResponderContextNotAdded: without message_4 the Initiator has the
// session once it sent message_3, so a context that cannot be added is
// answered with an empty 5.00; with message_4 the Initiator gets an error
// message instead of message_4.
func TestResponderContextNotAdded(t *testing.T) {
	for _, message4 := range []bool{false, true} {
		f := newFixture(t, ResponderConfig{Message4: message4, ConnID: func() ([]byte, error) {
			return []byte{0x0a}, nil
		}})
		req3 := f.start(0x01)
		occupyRecipientID(t, f.processor, []byte{0x0a})
		code, payload, err := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, req3), f.processor)
		require.Error(t, err)
		require.Equal(t, codes.InternalServerError, code)
		if message4 {
			// An error message with ERR_CODE 1 in place of message_4.
			errCode, err := cbor.NewDecoder(payload).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), errCode)
		} else {
			require.Empty(t, payload)
		}
	}
}

// TestIncomingRequestHookMessage4: a combined request to a Responder that
// sends message_4 ends the pending handshake (RFC 9668, Section 3.3.1).
func TestIncomingRequestHookMessage4(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true})
	req3 := f.start(0x01)
	d := cbor.NewDecoder(req3)
	kid, err := d.ID()
	require.NoError(t, err)
	value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: kid, SenderIDSet: true}.MarshalBinary()
	require.NoError(t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
		Code:    codes.POST,
		Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
		Payload: append(d.Rest(), 0xaa),
	})
	require.Error(t, err)
	require.Empty(t, f.responder.pending)
}

// TestIncomingRequestHookWithoutKID: a combined request without a KID is
// rejected and leaves the pending handshake alone.
func TestIncomingRequestHookWithoutKID(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true})
	req3 := f.start(0x01)
	d := cbor.NewDecoder(req3)
	_, err := d.ID()
	require.NoError(t, err)
	value, err := oscore.OptionValue{PartialIV: []byte{1}}.MarshalBinary()
	require.NoError(t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
		Code:    codes.POST,
		Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
		Payload: append(d.Rest(), 0xaa),
	})
	require.ErrorContains(t, err, "without a KID")
	require.Len(t, f.responder.pending, 1)
}

// clientFunc is a Client that passes each request payload to a function.
type clientFunc func(payload []byte) (codes.Code, []byte)

func (c clientFunc) Post(ctx context.Context, _ string, _ message.MediaType, payload io.ReadSeeker, _ ...message.Option) (*pool.Message, error) {
	body, err := io.ReadAll(payload)
	if err != nil {
		return nil, err
	}
	code, resp := c(body)
	m := pool.NewMessage(ctx)
	m.SetCode(code)
	if len(resp) > 0 {
		m.SetContentFormat(message.AppEDHOCCBORSeq)
		m.SetBody(bytes.NewReader(resp))
	}
	return m, nil
}

func newInitiatorProcessor(t *testing.T) *oscore.Processor {
	t.Helper()
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist: oscore.IsWellKnownEDHOC, SessionContextLimit: 4, SessionContextLifetime: time.Hour,
	})
	require.NoError(t, err)
	return processor
}

// TestInitiateSendsErrorMessage: when message_2 or message_4 fails, Initiate
// sends an error message with C_R (RFC 9528, Sections 5.3.3 and 5.5.3), and
// the Responder drops the handshake without answering it with one.
func TestInitiateSendsErrorMessage(t *testing.T) {
	for _, test := range []struct {
		name     string
		message4 bool
		corrupt  int // the response to corrupt: 1 for message_2, 2 for message_4
	}{
		{name: "message_2", corrupt: 1},
		{name: "message_4", message4: true, corrupt: 2},
		{name: "message_4 not corrupted", message4: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{Message4: test.message4})
			var requests, responses [][]byte
			client := clientFunc(func(payload []byte) (codes.Code, []byte) {
				requests = append(requests, payload)
				code, resp := f.serve(payload)
				responses = append(responses, resp)
				if len(requests) == test.corrupt {
					resp = bytes.Clone(resp)
					resp[len(resp)-1] ^= 1
				}
				return code, resp
			})
			_, err := Initiate(t.Context(), client, InitiatorConfig{
				Config: f.initiator, Processor: newInitiatorProcessor(t), Message4: test.message4,
			})
			if test.corrupt == 0 {
				// Without an error message the Responder keeps its context.
				require.NoError(t, err)
				cR, _ := splitConnID(t, requests[1])
				id, idErr := cbor.NewDecoder(cR).ID()
				require.NoError(t, idErr)
				require.True(t, f.processor.HasRecipientID(id))
				return
			}
			require.Error(t, err)
			var peerErr *edhoc.PeerError
			require.NotErrorAs(t, err, &peerErr)
			require.Len(t, requests, test.corrupt+1)
			cR, rest := splitConnID(t, requests[test.corrupt])
			require.NotEmpty(t, cR)
			code, err := cbor.NewDecoder(rest).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
			require.Empty(t, responses[test.corrupt], "the error message is not answered with one")
			require.Empty(t, f.responder.pending)
			// After message_4 the Responder has added its context: the error
			// message removes it.
			id, err := cbor.NewDecoder(cR).ID()
			require.NoError(t, err)
			require.False(t, f.processor.HasRecipientID(id))
		})
	}
}

// TestInitiateRejectsLongConnID: a C_R too long to be an OSCORE Sender ID is
// answered with an error message in place of message_3.
func TestInitiateRejectsLongConnID(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	longCR := bytes.Repeat([]byte{0x22}, edhoc.Suite2.MaxOSCOREIDLength()+1)
	var requests [][]byte
	client := clientFunc(func(payload []byte) (codes.Code, []byte) {
		requests = append(requests, payload)
		if len(requests) > 1 {
			return codes.BadRequest, nil
		}
		// A responder without the length check.
		responder, err := edhoc.NewResponder(f.responder.cfg.Config)
		require.NoError(t, err)
		_, err = responder.ReadMessage1(context.Background(), payload[1:])
		require.NoError(t, err)
		msg2, err := responder.WriteMessage2(longCR)
		require.NoError(t, err)
		return codes.Changed, msg2
	})
	_, err := Initiate(t.Context(), client, InitiatorConfig{Config: f.initiator, Processor: newInitiatorProcessor(t)})
	require.Error(t, err)
	require.Len(t, requests, 2)
	cR, rest := splitConnID(t, requests[1])
	require.Equal(t, cbor.AppendID(nil, longCR), cR)
	code, err := cbor.NewDecoder(rest).Int()
	require.NoError(t, err)
	require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
}
