package coap

import (
	"bytes"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// TestStoreAllInUse: when all MaxHandshakes handshakes are processing their
// message_3, a new message_1 fails instead of growing the pending set.
func TestStoreAllInUse(t *testing.T) {
	f := newFixture(t, ResponderConfig{MaxHandshakes: 2})
	for _, id := range []byte{0x01, 0x02} {
		req3 := f.start(id)
		cR, err := cbor.NewDecoder(req3).ID()
		require.NoError(t, err)
		require.NotNil(t, f.responder.take(cR))
	}
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x03})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, payload, err := f.serveFrom(append([]byte{cborTrue}, msg1...), testPeer)
	require.ErrorIs(t, err, errTooManyHandshakes)
	require.Equal(t, codes.InternalServerError, code)
	require.NotEmpty(t, payload)
	require.Len(t, f.responder.pending, 2)
}

// TestResponderRequestLimits: a request larger than MaxMessageSize is
// refused before any parsing.
func TestResponderRequestLimits(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	big := append([]byte{cborTrue}, make([]byte, MaxMessageSize)...)
	code, _, err := f.serveFrom(big, testPeer)
	require.Error(t, err)
	require.Equal(t, codes.RequestEntityTooLarge, code)
	require.Empty(t, f.responder.pending)
}

// TestHandlerNeedsProcessor: Handler(nil) fails at once, not on the first
// message_1.
func TestHandlerNeedsProcessor(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	require.Panics(t, func() { f.responder.Handler(nil) })
}

// TestIncomingRequestHookKIDContext: a combined request with a kid context
// cannot match a context from EDHOC, so it is rejected before message_3 is
// processed.
func TestIncomingRequestHookKIDContext(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	req3 := f.start(0x01)
	d := cbor.NewDecoder(req3)
	kid, err := d.ID()
	require.NoError(t, err)
	value, err := oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: kid, SenderIDSet: true, IDContext: []byte{0x01}, IDContextSet: true,
	}.MarshalBinary()
	require.NoError(t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
		Code:    codes.POST,
		Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
		Payload: append(bytes.Clone(d.Rest()), 0xaa),
	})
	require.ErrorContains(t, err, "kid context")
	require.False(t, f.processor.HasRecipientID(kid))
	require.Len(t, f.responder.pending, 1)
}

// TestResponderConcurrent runs handshakes against one Responder at once,
// with and without message_4 and its error message, for the race detector.
func TestResponderConcurrent(t *testing.T) {
	const n = 8
	f := newFixture(t, ResponderConfig{Message4: true, MaxHandshakes: 2 * n})
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified})
	var wg sync.WaitGroup
	results := make([]error, n)
	for i := range n {
		wg.Go(func() {
			var requests [][]byte
			client := clientFunc(func(payload []byte) (codes.Code, []byte) {
				requests = append(requests, payload)
				code, resp, _ := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, payload), f.processor, testPeer)
				return code, resp
			})
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				PlaintextAllowlist: oscore.IsWellKnownEDHOC, SessionContextLimit: 1, SessionContextLifetime: f.responder.cfg.HandshakeTimeout,
			})
			if err != nil {
				results[i] = err
				return
			}
			if _, err = Initiate(t.Context(), client, InitiatorConfig{Config: f.initiator, Processor: processor, Message4: true}); err != nil {
				results[i] = err
				return
			}
			if i%2 == 1 {
				cR, _ := cbor.NewDecoder(requests[1]).ID()
				_, _, results[i] = f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, append(cbor.AppendID(nil, cR), errMsg...)), f.processor, testPeer)
			}
		})
	}
	wg.Wait()
	for i, err := range results {
		if i%2 == 1 {
			var m4Err *Message4Error
			require.ErrorAs(t, err, &m4Err, i)
			continue
		}
		require.NoError(t, err, i)
	}
	require.Empty(t, f.responder.pending)
	require.Len(t, f.responder.sentMessage4, n/2)
}
