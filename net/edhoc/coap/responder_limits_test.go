package coap

import (
	"bytes"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/suites"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// TestStoreAllInUse: when all MaxHandshakes handshakes are processing their
// message_3, a new message_1 fails instead of growing the pending set.
func TestStoreAllInUse(t *testing.T) {
	drawn := 0
	f := newFixture(t, ResponderConfig{MaxHandshakes: 2, ConnID: func() ([]byte, error) {
		drawn++
		return []byte{byte(0x10 + drawn)}, nil
	}})
	for _, id := range []byte{0x01, 0x02} {
		req3 := f.start(id)
		cR, err := cbor.NewDecoder(req3).ID()
		require.NoError(t, err)
		require.NotNil(t, f.responder.take(cR, testPeer))
	}
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x03})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, payload, err := f.serveFrom(append([]byte{cborTrue}, msg1...), testPeer)
	require.ErrorIs(t, err, errTooManyHandshakes)
	// Refused before message_2 is computed.
	require.Equal(t, 2, drawn)
	require.Equal(t, codes.ServiceUnavailable, code)
	require.Empty(t, payload, "back-off, not an EDHOC error message")
	require.Len(t, f.responder.pending, 2)
	// store checks again, for a handshake that was refused no earlier.
	responder, err := edhoc.NewResponder(f.responder.cfg.Config)
	require.NoError(t, err)
	defer responder.Close()
	require.ErrorIs(t, f.responder.store([]byte{0x7e}, responder), errTooManyHandshakes)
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
	// At exactly MaxMessageSize the request is parsed, and fails as
	// message_1.
	code, _, err = f.serveFrom(big[:MaxMessageSize], testPeer)
	require.Error(t, err)
	require.Equal(t, codes.BadRequest, code)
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

// TestEverySuiteHasOSCOREAlgorithms: every suite net/edhoc implements maps
// to an application AEAD and hash that net/oscore supports, so a session
// never fails only when its OSCORE context is derived.
func TestEverySuiteHasOSCOREAlgorithms(t *testing.T) {
	found := 0
	for id := -256; id <= 256; id++ {
		suite, ok := suites.ByID(id)
		if !ok {
			continue
		}
		found++
		hash, ok := hkdfHashes[suite.AppHash]
		require.True(t, ok, "suite %d", id)
		n := edhoc.Suite(id).MaxOSCOREIDLength()
		require.Positive(t, n, "suite %d", id)
		_, err := oscore.NewContext(oscore.ContextConfig{
			Algorithm:                    oscore.AEADAlgorithm(suite.AppAEAD),
			HKDFHash:                     hash,
			MasterSecret:                 make([]byte, suite.AppKeySize),
			SenderID:                     bytes.Repeat([]byte{1}, n),
			RecipientID:                  bytes.Repeat([]byte{2}, n),
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
		})
		require.NoError(t, err, "suite %d", id)
	}
	require.Positive(t, found)
}

// TestIncomingRequestHookInternalError: a combined request whose session
// context cannot be added fails as an internal error of the processor, so
// it is answered with 5.00, not as a request the client got wrong.
func TestIncomingRequestHookInternalError(t *testing.T) {
	f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) { return []byte{0x0a}, nil }})
	req3 := f.start(0x01)
	occupyRecipientID(t, f.processor, []byte{0x0a})
	d := cbor.NewDecoder(req3)
	kid, err := d.ID()
	require.NoError(t, err)
	value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: kid, SenderIDSet: true}.MarshalBinary()
	require.NoError(t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
		Code:    codes.POST,
		Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
		Payload: append(bytes.Clone(d.Rest()), 0xaa),
	})
	require.ErrorIs(t, err, oscore.ErrInternalProcessing)
	var notAdded *contextNotAddedError
	require.ErrorAs(t, err, &notAdded)
	// message_3 was processed, so the session is complete for the
	// Initiator: no EDHOC error message follows (RFC 9528, Section 5.1).
	response, ok := oscore.ErrorResponseFrom(err)
	require.True(t, ok)
	require.Equal(t, codes.InternalServerError, response.Code)
	require.Empty(t, response.Payload)
	require.True(t, response.Retain, "a retransmission would find no handshake")
	require.Empty(t, f.responder.pending)
}

type addrConn struct {
	mux.Conn
	addr net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.addr }

type connWriter struct {
	mux.ResponseWriter
	conn mux.Conn
	code codes.Code
	opts []message.Option
}

func (w connWriter) Conn() mux.Conn { return w.conn }

func (w *connWriter) SetResponse(code codes.Code, _ message.MediaType, _ io.ReadSeeker, opts ...message.Option) error {
	w.code = code
	w.opts = opts
	return nil
}

// TestRemoteAddr: the Handler keys a session that sent message_4 by the
// address of the request's connection.
func TestRemoteAddr(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	require.Equal(t, "192.0.2.1:5683", remoteAddr(&connWriter{conn: addrConn{addr: addr}}))
	require.Empty(t, remoteAddr(&connWriter{conn: addrConn{}}))
	require.Empty(t, remoteAddr(&connWriter{}))
}

// TestHandlerRecordsPeerAddress: the Handler records the address of the
// connection that sent message_3 for the error message for message_4.
func TestHandlerRecordsPeerAddress(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true})
	req3 := f.start(0x01)
	cR, err := cbor.NewDecoder(req3).ID()
	require.NoError(t, err)
	w := &connWriter{conn: addrConn{addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 61616}}}
	f.responder.Handler(f.processor).ServeCOAP(w, request(codes.POST, message.AppCIDEDHOCCBORSeq, req3))
	require.Equal(t, codes.Changed, w.code)
	require.Equal(t, "198.51.100.7:61616", f.responder.sentMessage4[string(cR)].peer)
}

// TestHandlerBusy: a message_1 while all handshakes are processing message_3
// gets 5.03 with a Max-Age, so the client can try again.
func TestHandlerBusy(t *testing.T) {
	f := newFixture(t, ResponderConfig{MaxHandshakes: 1})
	req3 := f.start(0x01)
	cR, err := cbor.NewDecoder(req3).ID()
	require.NoError(t, err)
	require.NotNil(t, f.responder.take(cR, testPeer))
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x02})
	require.NoError(t, err)
	defer initiator.Close()
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	w := &connWriter{conn: addrConn{addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 61616}}}
	f.responder.Handler(f.processor).ServeCOAP(w, request(codes.POST, message.AppCIDEDHOCCBORSeq, append([]byte{cborTrue}, msg1...)))
	require.Equal(t, codes.ServiceUnavailable, w.code)
	require.Equal(t, []message.Option{{ID: message.MaxAge, Value: []byte{busyRetryAfter}}}, w.opts)
}
