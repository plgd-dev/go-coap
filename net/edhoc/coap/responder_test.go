package coap

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

type party struct {
	key  *ecdh.PrivateKey
	cred edhoc.Credential
}

func newParty(t *testing.T, curve ecdh.Curve, kid byte) party {
	t.Helper()
	key, err := curve.GenerateKey(rand.Reader)
	require.NoError(t, err)
	cred, err := edhoc.NewCCS("", []byte{kid}, key.PublicKey())
	require.NoError(t, err)
	return party{key: key, cred: cred}
}

func (p party) config(other party, suite edhoc.Suite) *edhoc.Config {
	return &edhoc.Config{
		Method:     edhoc.MethodStaticStatic,
		Suites:     []edhoc.Suite{suite},
		Credential: p.cred,
		Key:        p.key,
		PeerCredential: func(context.Context, *edhoc.PeerInfo) (edhoc.Credential, error) {
			return other.cred, nil
		},
	}
}

type fixture struct {
	t         *testing.T
	responder *Responder
	processor *oscore.Processor
	initiator *edhoc.Config
	now       time.Time
}

// debugLog returns a Debug function that records the diagnostics of side
// and logs them if t fails, so that a failure seen only in CI explains
// itself.
func debugLog(t *testing.T, side string) func(format string, args ...any) {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	start := time.Now()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, line := range lines {
			t.Log(line)
		}
	})
	return func(format string, args ...any) {
		line := fmt.Sprintf("%s +%v: ", side, time.Since(start).Round(time.Microsecond)) + fmt.Sprintf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}
}

func newFixture(t *testing.T, cfg ResponderConfig) *fixture {
	t.Helper()
	i, r := newParty(t, ecdh.P256(), 1), newParty(t, ecdh.P256(), 2)
	cfg.Config = r.config(i, edhoc.Suite2)
	if cfg.MaxHandshakes == 0 {
		cfg.MaxHandshakes = 4
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = time.Minute
	}
	if cfg.Debug == nil {
		cfg.Debug = debugLog(t, "responder")
	}
	responder, err := NewResponder(cfg)
	require.NoError(t, err)
	f := &fixture{t: t, responder: responder, initiator: i.config(r, edhoc.Suite2), now: time.Unix(1000, 0)}
	responder.now = func() time.Time { return f.now }
	f.processor, err = oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist:     oscore.IsWellKnownEDHOC,
		IncomingRequestHook:    responder.IncomingRequestHook,
		SessionContextLimit:    8,
		SessionContextLifetime: time.Hour,
	})
	require.NoError(t, err)
	return f
}

func request(code codes.Code, format message.MediaType, payload []byte) *mux.Message {
	m := pool.NewMessage(context.Background())
	m.SetCode(code)
	if format != 0 {
		m.SetContentFormat(format)
	}
	if payload != nil {
		m.SetBody(bytes.NewReader(payload))
	}
	return &mux.Message{Message: m, RouteParams: new(mux.RouteParams)}
}

// testPeer is the address of the peer that sends the fixture's requests.
const testPeer = "192.0.2.1:5683"

func (f *fixture) serve(payload []byte) (codes.Code, []byte) {
	code, resp, _ := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, payload), f.processor, testPeer)
	return code, resp
}

// start sends message_1 and processes message_2. It returns the payload of
// the request carrying message_3.
func (f *fixture) start(connID byte) []byte {
	f.t.Helper()
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{connID})
	require.NoError(f.t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(f.t, err)
	code, msg2 := f.serve(append([]byte{cborTrue}, msg1...))
	require.Equal(f.t, codes.Changed, code)
	_, err = initiator.ReadMessage2(context.Background(), msg2)
	require.NoError(f.t, err)
	msg3, err := initiator.WriteMessage3()
	require.NoError(f.t, err)
	session, err := initiator.Session()
	require.NoError(f.t, err)
	_, cR := session.ConnIDs()
	return append(cbor.AppendID(nil, cR), msg3...)
}

// requireEDHOCError checks a 4.00 response carrying an EDHOC error message.
func requireEDHOCError(t *testing.T, code codes.Code, payload []byte) {
	t.Helper()
	require.Equal(t, codes.BadRequest, code)
	d := cbor.NewDecoder(payload)
	errCode, err := d.Int()
	require.NoError(t, err)
	require.Equal(t, int64(edhoc.ErrCodeUnspecified), errCode)
}

func TestNewResponderChecksConfig(t *testing.T) {
	i, r := newParty(t, ecdh.P256(), 1), newParty(t, ecdh.P256(), 2)
	valid := r.config(i, edhoc.Suite2)
	for _, cfg := range []ResponderConfig{
		{MaxHandshakes: 1, HandshakeTimeout: time.Second},
		{Config: valid, HandshakeTimeout: time.Second},
		{Config: valid, MaxHandshakes: 1},
		{Config: valid, MaxHandshakes: -1, HandshakeTimeout: time.Second},
		{Config: &edhoc.Config{Suites: []edhoc.Suite{edhoc.Suite2}}, MaxHandshakes: 1, HandshakeTimeout: time.Second},
	} {
		_, err := NewResponder(cfg)
		require.Error(t, err)
	}
	_, err := NewResponder(ResponderConfig{Config: valid, MaxHandshakes: 1, HandshakeTimeout: time.Second})
	require.NoError(t, err)
}

func TestResponderRejectsRequest(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	code, payload, err := f.responder.serve(request(codes.GET, 0, nil), f.processor, testPeer)
	require.Equal(t, codes.MethodNotAllowed, code)
	require.Nil(t, payload)
	require.NoError(t, err)

	code, payload, err = f.responder.serve(request(codes.POST, message.AppCBOR, []byte{cborTrue}), f.processor, testPeer)
	require.Equal(t, codes.UnsupportedMediaType, code)
	require.Nil(t, payload)
	require.NoError(t, err)

	// A one-byte C_R that should have been sent as an integer, an empty
	// payload, and a C_R no handshake has.
	for _, body := range [][]byte{{0x41, 0x05, 0x40}, {}, {0x44, 1, 2, 3, 4, 0x40}} {
		code, payload, err = f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, body), f.processor, testPeer)
		require.Error(t, err)
		requireEDHOCError(t, code, payload)
	}

	// A request without Content-Format is accepted.
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x01})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, _, err = f.responder.serve(request(codes.POST, 0, append([]byte{cborTrue}, msg1...)), f.processor, testPeer)
	require.NoError(t, err)
	require.Equal(t, codes.Changed, code)
}

func TestResponderMessage3OnlyOnce(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	req3 := f.start(0x01)
	code, payload := f.serve(req3)
	require.Equal(t, codes.Changed, code)
	require.Empty(t, payload)
	code, payload = f.serve(req3)
	requireEDHOCError(t, code, payload)
}

func TestResponderFailedMessage3(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	req3 := f.start(0x01)
	req3[len(req3)-1] ^= 1
	code, payload := f.serve(req3)
	requireEDHOCError(t, code, payload)
	// The handshake is gone: the intact message_3 is rejected too.
	req3[len(req3)-1] ^= 1
	code, payload = f.serve(req3)
	requireEDHOCError(t, code, payload)
}

// TestResponderMaxHandshakes: at the limit, a new message_1 replaces the
// oldest pending handshake.
func TestResponderMaxHandshakes(t *testing.T) {
	f := newFixture(t, ResponderConfig{MaxHandshakes: 2})
	first := f.start(0x01)
	f.now = f.now.Add(time.Second)
	second := f.start(0x02)
	f.now = f.now.Add(time.Second)
	third := f.start(0x03)
	require.Len(t, f.responder.pending, 2)

	code, payload := f.serve(first)
	requireEDHOCError(t, code, payload)
	code, _ = f.serve(second)
	require.Equal(t, codes.Changed, code)
	code, _ = f.serve(third)
	require.Equal(t, codes.Changed, code)
	require.Empty(t, f.responder.pending)
}

func TestResponderHandshakeTimeout(t *testing.T) {
	f := newFixture(t, ResponderConfig{HandshakeTimeout: time.Minute})
	expired := f.start(0x01)
	f.now = f.now.Add(30 * time.Second)
	live := f.start(0x02)
	f.now = f.now.Add(30 * time.Second)
	code, payload := f.serve(expired)
	requireEDHOCError(t, code, payload)
	code, _ = f.serve(live)
	require.Equal(t, codes.Changed, code)

	// Expired handshakes are dropped when another is stored or taken.
	f.start(0x03)
	f.now = f.now.Add(time.Minute)
	f.start(0x04)
	require.Len(t, f.responder.pending, 1)
	f.now = f.now.Add(time.Minute)
	code, payload = f.serve([]byte{0x44, 1, 2, 3, 4, 0x40})
	requireEDHOCError(t, code, payload)
	require.Empty(t, f.responder.pending)
}

// TestResponderConnID: a drawn C_R equal to C_I or to a pending handshake's
// is drawn again, and the Responder gives up after connIDAttempts draws.
func TestResponderConnID(t *testing.T) {
	var ids [][]byte
	f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) {
		id := ids[0]
		if len(ids) > 1 {
			ids = ids[1:]
		}
		return id, nil
	}})
	ids = [][]byte{{0x0a}}
	req3 := f.start(0x01)
	require.Equal(t, []byte{0x0a}, req3[:1])

	// C_I is 0x0b, and 0x0a is pending.
	ids = [][]byte{{0x0b}, {0x0a}, {0x0c}}
	req3 = f.start(0x0b)
	require.Equal(t, []byte{0x0c}, req3[:1])

	// 0x0d is the Recipient ID of a context of the processor.
	held, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:     []byte{0x01}, RecipientID: []byte{0x0d},
		UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	require.NoError(t, f.processor.AddContext(held))
	ids = [][]byte{{0x0d}, {0x0e}}
	req3 = f.start(0x01)
	require.Equal(t, []byte{0x0e}, req3[:1])

	// The C_R of an expired handshake is free again.
	f.now = f.now.Add(time.Hour)
	ids = [][]byte{{0x0a}}
	req3 = f.start(0x01)
	require.Equal(t, []byte{0x0a}, req3[:1])

	ids = [][]byte{{0x0a}}
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x01})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, payload, err := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, append([]byte{cborTrue}, msg1...)), f.processor, testPeer)
	require.Error(t, err)
	require.Equal(t, codes.InternalServerError, code)
	require.NotEmpty(t, payload)
}

func TestIncomingRequestHook(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	oscoreOption := func(kid []byte) message.Option {
		value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: kid, SenderIDSet: true}.MarshalBinary()
		require.NoError(t, err)
		return message.Option{ID: message.OSCORE, Value: value}
	}

	plain := message.Message{Code: codes.POST, Options: message.Options{oscoreOption([]byte{1})}, Payload: []byte{1, 2}}
	got, err := f.responder.IncomingRequestHook(f.processor, plain)
	require.NoError(t, err)
	require.Equal(t, plain, got)

	req3 := f.start(0x01)
	d := cbor.NewDecoder(req3)
	cR, err := d.ID()
	require.NoError(t, err)
	msg3 := d.Rest()
	combined := func(kid, payload []byte) message.Message {
		return message.Message{
			Code:    codes.POST,
			Options: message.Options{oscoreOption(kid), {ID: message.EDHOC}},
			Payload: payload,
		}
	}

	// message_3 without OSCORE ciphertext, and a KID no handshake has.
	_, err = f.responder.IncomingRequestHook(f.processor, combined(cR, msg3))
	require.Error(t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, combined([]byte{0x7f}, append(msg3, 0xaa)))
	require.ErrorIs(t, err, errUnknownConnID)
	response, ok := oscore.ErrorResponseFrom(err)
	require.True(t, ok)
	require.Equal(t, message.AppEDHOCCBORSeq, response.ContentFormat)
	requireEDHOCError(t, response.Code, response.Payload)
	require.False(t, response.Retain, "a KID no handshake has changes nothing")

	got, err = f.responder.IncomingRequestHook(f.processor, combined(cR, append(msg3, 0xaa, 0xbb)))
	require.NoError(t, err)
	require.False(t, got.Options.HasOption(message.EDHOC))
	require.True(t, got.Options.HasOption(message.OSCORE))
	require.Equal(t, []byte{0xaa, 0xbb}, got.Payload)
}

// TestSessionContextAlgorithms checks the OSCORE context the adapter adds
// against one built from the session's parameters with the AEAD and HKDF
// hash of the suite spelled out (RFC 9528, Section 10.2): each opens what
// the other protects.
func TestSessionContextAlgorithms(t *testing.T) {
	for _, test := range []struct {
		suite edhoc.Suite
		curve ecdh.Curve
		aead  oscore.AEADAlgorithm
		hash  crypto.Hash
	}{
		{edhoc.Suite2, ecdh.P256(), oscore.AEADAlgorithmAESCCM16_64_128, crypto.SHA256},
		{edhoc.Suite3, ecdh.P256(), oscore.AEADAlgorithmAESCCM16_64_128, crypto.SHA256},
		{edhoc.Suite4, ecdh.X25519(), oscore.AEADAlgorithmChaCha20Poly1305, crypto.SHA256},
		{edhoc.Suite6, ecdh.X25519(), oscore.AEADAlgorithmA128GCM, crypto.SHA256},
		{edhoc.Suite24, ecdh.P384(), oscore.AEADAlgorithmA256GCM, crypto.SHA384},
	} {
		t.Run(test.suite.String(), func(t *testing.T) {
			i, r := newParty(t, test.curve, 1), newParty(t, test.curve, 2)
			initiator, err := edhoc.NewInitiator(i.config(r, test.suite), []byte{0x01})
			require.NoError(t, err)
			responder, err := edhoc.NewResponder(r.config(i, test.suite))
			require.NoError(t, err)
			ctx := context.Background()
			msg1, err := initiator.WriteMessage1()
			require.NoError(t, err)
			_, err = responder.ReadMessage1(ctx, msg1)
			require.NoError(t, err)
			msg2, err := responder.WriteMessage2([]byte{0x02})
			require.NoError(t, err)
			_, err = initiator.ReadMessage2(ctx, msg2)
			require.NoError(t, err)
			msg3, err := initiator.WriteMessage3()
			require.NoError(t, err)
			_, err = responder.ReadMessage3(ctx, msg3)
			require.NoError(t, err)
			si, err := initiator.Session()
			require.NoError(t, err)
			sr, err := responder.Session()
			require.NoError(t, err)

			params, err := sr.OSCORE()
			require.NoError(t, err)
			reference, err := oscore.NewContext(oscore.ContextConfig{
				Algorithm: test.aead, HKDFHash: test.hash,
				MasterSecret: params.MasterSecret, MasterSalt: params.MasterSalt,
				SenderID: params.SenderID, RecipientID: params.RecipientID,
				UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
			})
			require.NoError(t, err)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{SessionContextLimit: 1, SessionContextLifetime: time.Hour})
			require.NoError(t, err)
			added, err := addSessionContext(ctx, processor, si, nil, nil)
			require.NoError(t, err)
			_, err = si.Exporter(0, nil, 16)
			require.ErrorIs(t, err, edhoc.ErrWrongState, "the session is closed")

			protected, exchange, err := added.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}, Payload: []byte("ping")})
			require.NoError(t, err)
			plain, serverExchange, err := reference.UnprotectRequest(protected)
			require.NoError(t, err)
			require.Equal(t, []byte("ping"), plain.Payload)
			response, err := reference.ProtectResponse(message.Message{Code: codes.Content, Token: message.Token{1}, Payload: []byte("pong")}, serverExchange)
			require.NoError(t, err)
			plain, err = added.UnprotectResponse(response, exchange)
			require.NoError(t, err)
			require.Equal(t, []byte("pong"), plain.Payload)
		})
	}
}

// TestInitiatorConnID: a drawn C_I that is the Recipient ID of a context of
// the processor is drawn again.
func TestInitiatorConnID(t *testing.T) {
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist: oscore.IsWellKnownEDHOC, SessionContextLimit: 1, SessionContextLifetime: time.Hour,
	})
	require.NoError(t, err)
	held, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:     []byte{0x01}, RecipientID: []byte{0x0d},
		UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	require.NoError(t, processor.AddContext(held))
	ids := [][]byte{{0x0d}, {0x0e}}
	cfg := InitiatorConfig{Processor: processor, ConnID: func() ([]byte, error) {
		id := ids[0]
		if len(ids) > 1 {
			ids = ids[1:]
		}
		return id, nil
	}}
	connID, err := freeInitiatorConnID(cfg)
	require.NoError(t, err)
	require.Equal(t, []byte{0x0e}, connID)
	ids = [][]byte{{0x0d}}
	_, err = freeInitiatorConnID(cfg)
	require.Error(t, err)
}

// TestResponderConnIDReservedInUse: the C_R of a handshake whose message_3
// is being processed is not drawn again, even past its timeout, until it is
// released.
func TestResponderConnIDReservedInUse(t *testing.T) {
	var ids [][]byte
	f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) {
		id := ids[0]
		if len(ids) > 1 {
			ids = ids[1:]
		}
		return id, nil
	}})
	ids = [][]byte{{0x0a}}
	f.start(0x01)
	require.NotNil(t, f.responder.take([]byte{0x0a}, testPeer))
	require.Nil(t, f.responder.take([]byte{0x0a}, testPeer), "a handshake in use is not taken twice")
	f.now = f.now.Add(time.Hour)
	ids = [][]byte{{0x0a}, {0x0b}}
	req3 := f.start(0x01)
	require.Equal(t, []byte{0x0b}, req3[:1])
	f.responder.release([]byte{0x0a})
	require.NotContains(t, f.responder.pending, string([]byte{0x0a}))
}

// TestHookErrorCode: a failed combined request is answered with ERR_CODE 1
// whatever code its error has (RFC 9668, Section 3.3.1), and an error
// message from the peer with no error message.
func TestHookErrorCode(t *testing.T) {
	for _, err := range []error{
		errors.New("failed"),
		&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "bad"},
		&edhoc.Error{Code: edhoc.ErrCodeUnknownCredential},
		&edhoc.Error{Code: 100},
	} {
		response, ok := oscore.ErrorResponseFrom(hookError(err))
		require.True(t, ok, "%v", err)
		requireEDHOCError(t, response.Code, response.Payload)
	}
	peerErr, err := edhoc.ParseErrorMessage(edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified}))
	require.NoError(t, err)
	got := hookError(peerErr)
	require.ErrorIs(t, got, peerErr)
	_, ok := oscore.ErrorResponseFrom(got)
	require.False(t, ok)
}

// TestIncomingRequestHookErrorMessage: an EDHOC error message in place of
// message_3 ends the handshake and gets no error message in return (RFC 9528,
// Section 6), also with ERR_CODE 0 or when it is malformed.
func TestIncomingRequestHookErrorMessage(t *testing.T) {
	for _, payload := range [][]byte{
		append(edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "x"}), 0xaa),
		{0x00, 0xf6},
		{0x01, 0xf6},
	} {
		f := newFixture(t, ResponderConfig{})
		cR, err := cbor.NewDecoder(f.start(0x01)).ID()
		require.NoError(t, err)
		value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: cR, SenderIDSet: true}.MarshalBinary()
		require.NoError(t, err)
		_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
			Code:    codes.POST,
			Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
			Payload: payload,
		})
		require.ErrorIs(t, err, errCombinedErrorMessage, "%x", payload)
		require.ErrorIs(t, err, oscore.ErrCombinedRequestFailed, "the handshake ends, so a copy must not end another: %x", payload)
		_, ok := oscore.ErrorResponseFrom(err)
		require.False(t, ok, "an error message is not answered with one: %x", payload)
		require.Empty(t, f.responder.pending, "the handshake ends")
	}
	// Also without a KID, with a kid context, or without the OSCORE part,
	// but then the request, which the handshake would never see, ends none.
	f := newFixture(t, ResponderConfig{})
	cR, err := cbor.NewDecoder(f.start(0x01)).ID()
	require.NoError(t, err)
	for _, test := range []struct {
		option  oscore.OptionValue
		payload []byte
	}{
		{option: oscore.OptionValue{PartialIV: []byte{1}}, payload: []byte{0x01, 0xf6}},
		{option: oscore.OptionValue{PartialIV: []byte{1}, SenderID: cR, SenderIDSet: true, IDContext: []byte{2}, IDContextSet: true}, payload: []byte{0x01, 0xf6}},
		{option: oscore.OptionValue{PartialIV: []byte{1}, SenderID: cR, SenderIDSet: true}, payload: []byte{0x01}},
	} {
		value, err := test.option.MarshalBinary()
		require.NoError(t, err)
		_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
			Code:    codes.POST,
			Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
			Payload: test.payload,
		})
		require.ErrorIs(t, err, errCombinedErrorMessage)
		require.NotErrorIs(t, err, oscore.ErrCombinedRequestFailed, "no handshake ends")
		_, ok := oscore.ErrorResponseFrom(err)
		require.False(t, ok)
		require.Len(t, f.responder.pending, 1, "the handshake stays pending: %+v %x", test.option, test.payload)
	}
}

// TestIncomingRequestHookRetain: the response to a combined request is kept
// for its retransmissions (oscore.ErrorResponse.Retain) only when the request
// ended a handshake, as a retransmission would then find none.
func TestIncomingRequestHookRetain(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true})
	cR, err := cbor.NewDecoder(f.start(0x01)).ID()
	require.NoError(t, err)
	hook := func(kid []byte) oscore.ErrorResponse {
		t.Helper()
		value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: kid, SenderIDSet: true}.MarshalBinary()
		require.NoError(t, err)
		_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
			Code:    codes.POST,
			Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
			Payload: []byte{0x41, 0x00, 0xaa},
		})
		require.ErrorIs(t, err, errMessage4Combined)
		response, ok := oscore.ErrorResponseFrom(err)
		require.True(t, ok)
		return response
	}
	require.False(t, hook([]byte{0x7f}).Retain, "no handshake ends")
	require.Len(t, f.responder.pending, 1)
	require.True(t, hook(cR).Retain, "the handshake ends")
	require.Empty(t, f.responder.pending)
	require.False(t, hook(cR).Retain, "a retransmission finds no handshake")
}

// abortCombined sends a combined request with an error message in place of
// message_3 for C_R cR, which ends its handshake, and reports whether it
// ended one.
func (f *fixture) abortCombined(cR []byte) bool {
	f.t.Helper()
	value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: cR, SenderIDSet: true}.MarshalBinary()
	require.NoError(f.t, err)
	_, err = f.responder.IncomingRequestHook(f.processor, message.Message{
		Code:    codes.POST,
		Options: message.Options{{ID: message.OSCORE, Value: value}, {ID: message.EDHOC}},
		Payload: []byte{0x01, 0xf6},
	})
	require.ErrorIs(f.t, err, errCombinedErrorMessage)
	return errors.Is(err, oscore.ErrCombinedRequestFailed)
}

// message1 sends a new message_1 and returns the answer.
func (f *fixture) message1(connID byte) (codes.Code, error) {
	f.t.Helper()
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{connID})
	require.NoError(f.t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(f.t, err)
	code, _, err := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, append([]byte{cborTrue}, msg1...)), f.processor, testPeer)
	return code, err
}

// TestConnIDQuarantine: the C_R of a handshake that ended is not handed out
// again within ConnIDQuarantine, so that a delayed copy of the request that
// ended it cannot end a later handshake.
func TestConnIDQuarantine(t *testing.T) {
	cR := []byte{0x0a}

	t.Run("default", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) { return cR, nil }})
		f.start(0x01)
		require.True(t, f.abortCombined(cR))
		code, err := f.message1(0x02)
		require.Equal(t, codes.InternalServerError, code)
		require.ErrorContains(t, err, "no free connection identifier")
		// A delayed copy of the abort finds no handshake to end.
		require.False(t, f.abortCombined(cR))

		f.now = f.now.Add(DefaultConnIDQuarantine - time.Second)
		code, _ = f.message1(0x02)
		require.Equal(t, codes.InternalServerError, code)
		f.now = f.now.Add(time.Second)
		code, err = f.message1(0x02)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, code)
	})

	t.Run("configured", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) { return cR, nil }, ConnIDQuarantine: 10 * time.Second})
		f.start(0x01)
		require.True(t, f.abortCombined(cR))
		code, _ := f.message1(0x02)
		require.Equal(t, codes.InternalServerError, code)
		f.now = f.now.Add(10 * time.Second)
		code, err := f.message1(0x02)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, code)
	})

	t.Run("disabled", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) { return cR, nil }, ConnIDQuarantine: -1})
		f.start(0x01)
		require.True(t, f.abortCombined(cR))
		code, err := f.message1(0x02)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, code)
	})

	t.Run("expired handshake", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{ConnID: func() ([]byte, error) { return cR, nil }})
		f.start(0x01)
		// The quarantine starts when the handshake expired, not when the
		// Responder noticed it.
		f.now = f.now.Add(f.responder.cfg.HandshakeTimeout + DefaultConnIDQuarantine - time.Second)
		code, _ := f.message1(0x02)
		require.Equal(t, codes.InternalServerError, code)
		f.now = f.now.Add(time.Second)
		code, err := f.message1(0x02)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, code)
	})

	t.Run("bounded", func(t *testing.T) {
		var next byte
		f := newFixture(t, ResponderConfig{MaxHandshakes: 1, ConnID: func() ([]byte, error) {
			return []byte{next}, nil
		}})
		for id := range byte(quarantinedPerHandshake + 1) {
			next = id
			f.start(0x40 + id)
			require.True(t, f.abortCombined([]byte{id}))
			f.now = f.now.Add(time.Second)
		}
		require.Len(t, f.responder.quarantined, quarantinedPerHandshake)
		// The C_R whose quarantine ends first was dropped early.
		next = 0
		code, err := f.message1(0x50)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, code)
		next = 1
		code, _ = f.message1(0x51)
		require.Equal(t, codes.InternalServerError, code)
	})
}

// TestConnIDQuarantineOrder: quarantined C_R are released by when their
// quarantine ends, not by when they were quarantined, and the bound holds
// for a MaxHandshakes whose product with quarantinedPerHandshake overflows.
func TestConnIDQuarantineOrder(t *testing.T) {
	now := time.Unix(1000, 0)
	newResponder := func(maxHandshakes int) *Responder {
		return &Responder{
			cfg:         ResponderConfig{MaxHandshakes: maxHandshakes, ConnIDQuarantine: 10 * time.Second},
			quarantined: make(map[string]time.Time),
		}
	}

	t.Run("expiry", func(t *testing.T) {
		r := newResponder(1)
		r.quarantineLocked("late", now.Add(5*time.Second), now)
		r.quarantineLocked("early", now, now)
		r.quarantineLocked("middle", now.Add(2*time.Second), now)
		r.dropExpiredLocked(now.Add(12 * time.Second))
		require.Equal(t, map[string]time.Time{"late": now.Add(15 * time.Second)}, r.quarantined)
		r.dropExpiredLocked(now.Add(15 * time.Second))
		require.Empty(t, r.quarantined)
		require.Zero(t, r.quarantineEnds.Len())
	})

	t.Run("early release", func(t *testing.T) {
		r := newResponder(1)
		for i := range quarantinedPerHandshake {
			r.quarantineLocked(fmt.Sprint(i), now.Add(time.Duration(quarantinedPerHandshake-i)*time.Second), now)
		}
		r.quarantineLocked("new", now.Add(time.Second), now)
		require.Len(t, r.quarantined, quarantinedPerHandshake)
		// The last one quarantined ends first.
		require.NotContains(t, r.quarantined, fmt.Sprint(quarantinedPerHandshake-1))
		require.Contains(t, r.quarantined, "new")
		// A C_R whose quarantine ends before that of every kept one is the
		// one not kept.
		r.quarantineLocked("earliest", now, now)
		require.Len(t, r.quarantined, quarantinedPerHandshake)
		require.NotContains(t, r.quarantined, "earliest")
		require.Contains(t, r.quarantined, "new")
	})

	t.Run("not shortened", func(t *testing.T) {
		r := newResponder(1)
		r.quarantineLocked("a", now.Add(5*time.Second), now)
		r.quarantineLocked("a", now, now)
		require.Equal(t, map[string]time.Time{"a": now.Add(15 * time.Second)}, r.quarantined)
		require.Equal(t, 1, r.quarantineEnds.Len())
	})

	t.Run("large MaxHandshakes", func(t *testing.T) {
		r := newResponder(math.MaxInt)
		r.quarantineLocked("a", now, now)
		r.quarantineLocked("b", now, now)
		require.Len(t, r.quarantined, 2)
	})
}
