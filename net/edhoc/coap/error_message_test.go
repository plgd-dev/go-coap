package coap

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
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
	code, payload, err := long.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, append([]byte{cborTrue}, msg1...)), long.processor, testPeer)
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
		code, payload, err := f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, req3), f.processor, testPeer)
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

// serveFrom passes payload to the Responder as a request from the peer at
// address peer.
func (f *fixture) serveFrom(payload []byte, peer string) (codes.Code, []byte, error) {
	return f.responder.serve(request(codes.POST, message.AppCIDEDHOCCBORSeq, payload), f.processor, peer)
}

// finishWithMessage4 runs a handshake with a Responder that sends message_4
// and returns C_R, the Recipient ID of the Responder's new context.
func (f *fixture) finishWithMessage4(connID byte) []byte {
	f.t.Helper()
	req3 := f.start(connID)
	code, msg4 := f.serve(req3)
	require.Equal(f.t, codes.Changed, code)
	require.NotEmpty(f.t, msg4)
	cR, err := cbor.NewDecoder(req3).ID()
	require.NoError(f.t, err)
	require.True(f.t, f.processor.HasRecipientID(cR))
	return cR
}

// TestMessage4ErrorMessage: only a well-formed error message with an error
// code, from the peer that sent message_3 and within HandshakeTimeout, ends
// a session after message_4. It removes the context and is reported with
// C_R.
func TestMessage4ErrorMessage(t *testing.T) {
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "bad message_4"})
	t.Run("ignored", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{Message4: true})
		cR := f.finishWithMessage4(0x01)
		for name, msg := range map[string][]byte{
			"success code":   {0x00, 0xf6},
			"truncated":      {0x01},
			"trailing bytes": append(bytes.Clone(errMsg), 0x00),
		} {
			code, payload, err := f.serveFrom(append(cbor.AppendID(nil, cR), msg...), testPeer)
			require.Equal(t, codes.BadRequest, code, name)
			require.Empty(t, payload, name)
			require.Error(t, err, name)
			var m4Err *Message4Error
			require.NotErrorAs(t, err, &m4Err, name)
			require.True(t, f.processor.HasRecipientID(cR), name)
		}
		// From another address.
		_, payload, err := f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), "198.51.100.7:5683")
		require.ErrorIs(t, err, errUnknownConnID)
		require.Empty(t, payload)
		require.True(t, f.processor.HasRecipientID(cR))

		// The session still accepts the error message from its peer.
		code, payload, err := f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), testPeer)
		require.Equal(t, codes.BadRequest, code)
		require.Empty(t, payload)
		var m4Err *Message4Error
		require.ErrorAs(t, err, &m4Err)
		require.Equal(t, cR, m4Err.ConnID)
		require.Equal(t, edhoc.ErrCodeUnspecified, m4Err.Peer.Code)
		require.Equal(t, "bad message_4", m4Err.Peer.Info)
		require.False(t, f.processor.HasRecipientID(cR))
	})
	t.Run("expired", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{Message4: true})
		cR := f.finishWithMessage4(0x01)
		f.now = f.now.Add(f.responder.cfg.HandshakeTimeout)
		_, _, err := f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), testPeer)
		require.ErrorIs(t, err, errUnknownConnID)
		require.True(t, f.processor.HasRecipientID(cR))
	})
	t.Run("replaced", func(t *testing.T) {
		// The application removed the session's context and added another
		// one with the same Recipient ID: the error message ends the session
		// but keeps the context that replaced it.
		f := newFixture(t, ResponderConfig{Message4: true})
		cR := f.finishWithMessage4(0x01)
		require.NoError(t, f.processor.RemoveContext(cR, nil))
		replacement, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("a context the application added"),
			SenderID:                     []byte{0x77},
			RecipientID:                  cR,
		})
		require.NoError(t, err)
		require.NoError(t, f.processor.AddContext(replacement))
		_, _, err = f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), testPeer)
		var m4Err *Message4Error
		require.ErrorAs(t, err, &m4Err)
		require.True(t, f.processor.HasRecipientID(cR))
	})
	t.Run("evicted", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{Message4: true, MaxHandshakes: 2})
		first := f.finishWithMessage4(0x01)
		f.now = f.now.Add(time.Second)
		second := f.finishWithMessage4(0x02)
		f.now = f.now.Add(time.Second)
		third := f.finishWithMessage4(0x03)
		// The record of the session that sent message_4 the longest ago
		// was dropped at MaxHandshakes.
		_, _, err := f.serveFrom(append(cbor.AppendID(nil, first), errMsg...), testPeer)
		require.ErrorIs(t, err, errUnknownConnID)
		require.True(t, f.processor.HasRecipientID(first))
		for _, cR := range [][]byte{second, third} {
			_, _, err = f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), testPeer)
			var m4Err *Message4Error
			require.ErrorAs(t, err, &m4Err)
			require.False(t, f.processor.HasRecipientID(cR))
		}
	})
}

// TestSentMessage4EvictsEmptyConnID: an empty C_R, which is valid, is
// evicted like any other when it is the oldest record.
func TestSentMessage4EvictsEmptyConnID(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true, MaxHandshakes: 2})
	require.Nil(t, f.responder.storeSentMessage4([]byte{}, testPeer, nil))
	f.now = f.now.Add(time.Second)
	require.Nil(t, f.responder.storeSentMessage4([]byte{0x01}, testPeer, nil))
	f.now = f.now.Add(time.Second)
	require.Nil(t, f.responder.storeSentMessage4([]byte{0x02}, testPeer, nil))
	require.Len(t, f.responder.sentMessage4, 2)
	require.NotContains(t, f.responder.sentMessage4, "")
}

// TestMessage4DuplicateMessage3: of two copies of message_3 processed at the
// same time, the one that completes the session also keeps its record, so
// that an error message for message_4 still ends it.
func TestMessage4DuplicateMessage3(t *testing.T) {
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified})
	for range 20 {
		f := newFixture(t, ResponderConfig{Message4: true})
		req3 := f.start(0x01)
		cR, err := cbor.NewDecoder(req3).ID()
		require.NoError(t, err)
		var wg sync.WaitGroup
		codesSeen := make([]codes.Code, 2)
		for i := range codesSeen {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codesSeen[i], _, _ = f.serveFrom(req3, testPeer)
			}()
		}
		wg.Wait()
		require.Contains(t, codesSeen, codes.Changed)
		require.True(t, f.processor.HasRecipientID(cR))
		_, _, err = f.serveFrom(append(cbor.AppendID(nil, cR), errMsg...), testPeer)
		var m4Err *Message4Error
		require.ErrorAs(t, err, &m4Err)
		require.False(t, f.processor.HasRecipientID(cR))
	}
}

// TestConnIDNotReusedAfterMessage4: a C_R that may still get an error
// message for its message_4 is not given to a new session, even once its
// context is gone, so that the error message cannot end the new session.
func TestConnIDNotReusedAfterMessage4(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true, ConnID: func() ([]byte, error) {
		return []byte{0x0a}, nil
	}})
	cR := f.finishWithMessage4(0x01)
	require.NoError(t, f.processor.RemoveContext(cR, nil))
	initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x02})
	require.NoError(t, err)
	msg1, err := initiator.WriteMessage1()
	require.NoError(t, err)
	code, _, err := f.serveFrom(append([]byte{cborTrue}, msg1...), testPeer)
	require.Equal(t, codes.InternalServerError, code)
	require.ErrorContains(t, err, "no free connection identifier")

	// Once the record expires, C_R stays quarantined, and then is free again.
	f.now = f.now.Add(f.responder.cfg.HandshakeTimeout)
	code, _, err = f.serveFrom(append([]byte{cborTrue}, msg1...), testPeer)
	require.Equal(t, codes.InternalServerError, code)
	require.ErrorContains(t, err, "no free connection identifier")
	f.now = f.now.Add(DefaultConnIDQuarantine)
	code, _, err = f.serveFrom(append([]byte{cborTrue}, msg1...), testPeer)
	require.NoError(t, err)
	require.Equal(t, codes.Changed, code)
}

// initiateThrough runs Initiate with a Responder that sends message_4 behind
// a client that passes the answer to message_3 through answer3. It returns
// the requests Initiate sent.
func initiateThrough(t *testing.T, f *fixture, cfg InitiatorConfig, answer3 func(codes.Code, []byte) (codes.Code, []byte)) ([][]byte, error) {
	t.Helper()
	var requests [][]byte
	client := clientFunc(func(payload []byte) (codes.Code, []byte) {
		requests = append(requests, payload)
		code, resp := f.serve(payload)
		if len(requests) == 2 {
			return answer3(code, resp)
		}
		return code, resp
	})
	cfg.Config = f.initiator
	cfg.Processor = newInitiatorProcessor(t)
	_, err := Initiate(t.Context(), client, cfg)
	return requests, err
}

// TestInitiateErrorMessageRules: Initiate never answers an error message
// with one, also a malformed one or one with ERR_CODE 0, and sends ERR_CODE
// 1 for a failure that is not an *edhoc.Error. An error message in the
// answer to message_3 does not start the handshake again, whatever its
// ERR_CODE.
func TestInitiateErrorMessageRules(t *testing.T) {
	wrongSuite := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeWrongSelectedSuite, Suites: []edhoc.Suite{edhoc.Suite2}})
	for _, test := range []struct {
		name      string
		code      codes.Code
		payload   []byte
		wantError bool // Initiate sends an error message
	}{
		{name: "success code", code: codes.BadRequest, payload: []byte{0x00, 0xf6}},
		{name: "truncated", code: codes.BadRequest, payload: []byte{0x01}},
		{name: "wrong selected suite", code: codes.BadRequest, payload: wrongSuite},
		{name: "no message_4", code: codes.NotFound, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{Message4: true})
			requests, err := initiateThrough(t, f, InitiatorConfig{Message4: true}, func(codes.Code, []byte) (codes.Code, []byte) {
				return test.code, test.payload
			})
			require.Error(t, err)
			if !test.wantError {
				require.Len(t, requests, 2)
				return
			}
			require.Len(t, requests, 3)
			cR, rest := splitConnID(t, requests[2])
			code, err := cbor.NewDecoder(rest).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
			// The Responder had sent message_4 and added its context: the
			// error message removes it.
			id, err := cbor.NewDecoder(cR).ID()
			require.NoError(t, err)
			require.False(t, f.processor.HasRecipientID(id))
		})
	}
}

// TestInitiateUnexpectedMessage4: a message_4 that the Initiator does not
// expect is still checked, and a corrupted one fails the handshake with an
// error message, which ends the session on the server too.
func TestInitiateUnexpectedMessage4(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		f := newFixture(t, ResponderConfig{Message4: true})
		requests, err := initiateThrough(t, f, InitiatorConfig{}, func(code codes.Code, resp []byte) (codes.Code, []byte) {
			if corrupt {
				resp = bytes.Clone(resp)
				resp[len(resp)-1] ^= 1
			}
			return code, resp
		})
		cR, _ := splitConnID(t, requests[1])
		id, idErr := cbor.NewDecoder(cR).ID()
		require.NoError(t, idErr)
		if !corrupt {
			require.NoError(t, err)
			require.Len(t, requests, 2)
			require.True(t, f.processor.HasRecipientID(id))
			continue
		}
		require.Error(t, err)
		require.Len(t, requests, 3)
		require.False(t, f.processor.HasRecipientID(id))
	}
}

// TestInitiateEmptyConnID: an empty C_R is a valid C_R, so a failed
// message_4 is still reported to the server with it.
func TestInitiateEmptyConnID(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true, ConnID: func() ([]byte, error) { return []byte{}, nil }})
	requests, err := initiateThrough(t, f, InitiatorConfig{Message4: true}, func(code codes.Code, resp []byte) (codes.Code, []byte) {
		resp = bytes.Clone(resp)
		resp[len(resp)-1] ^= 1
		return code, resp
	})
	require.Error(t, err)
	require.Len(t, requests, 3)
	cR, _ := splitConnID(t, requests[2])
	require.Equal(t, []byte{0x40}, cR)
	require.False(t, f.processor.HasRecipientID([]byte{}))
}

// TestInitiateLongInitiatorConnID: a C_I too long to be an OSCORE Recipient
// ID with the selected suite fails before message_1 is sent.
func TestInitiateLongInitiatorConnID(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	n := edhoc.Suite2.MaxOSCOREIDLength() + 1
	requests, err := initiateThrough(t, f, InitiatorConfig{ConnID: func() ([]byte, error) {
		return bytes.Repeat([]byte{0x11}, n), nil
	}}, func(code codes.Code, resp []byte) (codes.Code, []byte) { return code, resp })
	require.ErrorContains(t, err, "C_I is longer")
	require.Empty(t, requests)
}

// TestInitiateNilClient: Initiate needs a client.
func TestInitiateNilClient(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	_, err := Initiate(t.Context(), nil, InitiatorConfig{Config: f.initiator, Processor: newInitiatorProcessor(t)})
	require.Error(t, err)
}

// failingDH is a DHKey whose computation fails, such as one held by a
// hardware module that is not available.
type failingDH struct{ *ecdh.PrivateKey }

var errDHUnavailable = errors.New("key unavailable")

func (failingDH) ECDH(*ecdh.PublicKey) ([]byte, error) { return nil, errDHUnavailable }

// TestInitiateSendsErrorMessageWhenMessage3Fails: when message_3 cannot be
// written after message_2 was read, such as when the Initiator's key fails,
// Initiate sends an error message with C_R, so that the Responder releases
// the handshake at once instead of keeping it until HandshakeTimeout.
func TestInitiateSendsErrorMessageWhenMessage3Fails(t *testing.T) {
	for _, test := range []struct {
		name   string
		connID func() ([]byte, error) // the Responder's C_R; nil: random
	}{
		{name: "random C_R"},
		{name: "empty C_R", connID: func() ([]byte, error) { return []byte{}, nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{ConnID: test.connID})
			cfg := *f.initiator
			cfg.Key = failingDH{PrivateKey: f.initiator.Key.(*ecdh.PrivateKey)}
			var requests [][]byte
			client := clientFunc(func(payload []byte) (codes.Code, []byte) {
				requests = append(requests, payload)
				return f.serve(payload)
			})
			_, err := Initiate(t.Context(), client, InitiatorConfig{Config: &cfg, Processor: newInitiatorProcessor(t)})
			require.ErrorIs(t, err, errDHUnavailable)
			require.Len(t, requests, 2)
			cR, rest := splitConnID(t, requests[1])
			if test.connID != nil {
				require.Equal(t, cbor.AppendID(nil, []byte{}), cR)
			}
			code, err := cbor.NewDecoder(rest).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
			require.Empty(t, f.responder.pending)
		})
	}
}

// TestInitiateSendsErrorMessageWhenMessage3Lost: when the request with
// message_3 fails after the Responder has processed it, the Initiator sends
// an error message even though its context is done. With message_4 it
// removes the context the Responder added; without message_4 the session
// is complete (RFC 9528, Section 5.1) and the context stays.
func TestInitiateSendsErrorMessageWhenMessage3Lost(t *testing.T) {
	for _, message4 := range []bool{false, true} {
		t.Run(fmt.Sprintf("message4 %v", message4), func(t *testing.T) {
			f := newFixture(t, ResponderConfig{Message4: message4})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var requests [][]byte
			errLost := errors.New("response to message_3 lost")
			client := clientErrFunc(func(payload []byte) (codes.Code, []byte, error) {
				requests = append(requests, payload)
				code, resp := f.serve(payload)
				if len(requests) == 2 {
					cancel()
					return 0, nil, errLost
				}
				return code, resp, nil
			})
			_, err := Initiate(ctx, client, InitiatorConfig{Config: f.initiator, Processor: newInitiatorProcessor(t), Message4: message4})
			require.ErrorIs(t, err, errLost)
			cR, _ := splitConnID(t, requests[1])
			id, err := cbor.NewDecoder(cR).ID()
			require.NoError(t, err)
			require.Len(t, requests, 3)
			errCR, rest := splitConnID(t, requests[2])
			require.Equal(t, cR, errCR)
			code, err := cbor.NewDecoder(rest).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
			require.Equal(t, !message4, f.processor.HasRecipientID(id))
		})
	}
}

// clientErrFunc is a Client whose Post can fail.
type clientErrFunc func(payload []byte) (codes.Code, []byte, error)

func (c clientErrFunc) Post(ctx context.Context, _ string, _ message.MediaType, payload io.ReadSeeker, _ ...message.Option) (*pool.Message, error) {
	body, err := io.ReadAll(payload)
	if err != nil {
		return nil, err
	}
	code, resp, err := c(body)
	if err != nil {
		return nil, err
	}
	m := pool.NewMessage(ctx)
	m.SetCode(code)
	if len(resp) > 0 {
		m.SetContentFormat(message.AppEDHOCCBORSeq)
		m.SetBody(bytes.NewReader(resp))
	}
	return m, nil
}

// TestErrorMessageWhileMessage3Processed: with message_4, an error message
// from the peer that sent message_3, while message_3 is still processed,
// ends the session once it is complete: its context is removed and a
// *Message4Error is returned. One from another address does not.
func TestErrorMessageWhileMessage3Processed(t *testing.T) {
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "message_3 not answered"})
	for _, test := range []struct {
		name  string
		peer  string
		ended bool
	}{
		{name: "same peer", peer: testPeer, ended: true},
		{name: "other peer", peer: "192.0.2.2:5683"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{Message4: true})
			var blocking atomic.Bool
			entered, proceed := make(chan struct{}), make(chan struct{})
			peerCredential := f.responder.cfg.Config.PeerCredential
			f.responder.cfg.Config.PeerCredential = func(ctx context.Context, p *edhoc.PeerInfo) (edhoc.Credential, error) {
				if blocking.Load() {
					close(entered)
					<-proceed
				}
				return peerCredential(ctx, p)
			}
			req3 := f.start(0x01)
			blocking.Store(true)
			type result struct {
				code codes.Code
				err  error
			}
			done := make(chan result, 1)
			go func() {
				code, _, err := f.serveFrom(req3, testPeer)
				done <- result{code, err}
			}()
			<-entered
			cR, _ := splitConnID(t, req3)
			code, resp, err := f.serveFrom(append(bytes.Clone(cR), errMsg...), test.peer)
			require.Equal(t, codes.BadRequest, code)
			require.Empty(t, resp)
			close(proceed)
			res := <-done
			id, idErr := cbor.NewDecoder(cR).ID()
			require.NoError(t, idErr)
			if !test.ended {
				require.ErrorIs(t, err, errUnknownConnID)
				require.NoError(t, res.err)
				require.Equal(t, codes.Changed, res.code)
				require.True(t, f.processor.HasRecipientID(id))
				return
			}
			require.NoError(t, err)
			var message4Err *Message4Error
			require.ErrorAs(t, res.err, &message4Err)
			require.Equal(t, codes.BadRequest, res.code)
			require.False(t, f.processor.HasRecipientID(id))
			require.Empty(t, f.responder.sentMessage4)
		})
	}
}

// TestErrorMessageAfterMessage4Recorded: an error message that arrives once
// the session has recorded message_4, while its handshake is not released
// yet, finds the record and ends the session at once.
func TestErrorMessageAfterMessage4Recorded(t *testing.T) {
	errMsg := edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: "message_4 lost"})
	f := newFixture(t, ResponderConfig{Message4: true})
	req3 := f.start(0x01)
	cR, _ := splitConnID(t, req3)
	id, err := cbor.NewDecoder(cR).ID()
	require.NoError(t, err)
	require.NotNil(t, f.responder.take(id, testPeer))
	added, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:                     []byte{0x01},
		RecipientID:                  bytes.Clone(id),
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
	})
	require.NoError(t, err)
	require.NoError(t, f.processor.AddContext(added))
	require.Nil(t, f.responder.storeSentMessage4(id, testPeer, added))

	code, resp, err := f.serveFrom(append(bytes.Clone(cR), errMsg...), testPeer)
	require.Equal(t, codes.BadRequest, code)
	require.Empty(t, resp)
	var message4Err *Message4Error
	require.ErrorAs(t, err, &message4Err)
	require.False(t, f.processor.HasRecipientID(id))
	f.responder.release(id)
	require.Empty(t, f.responder.sentMessage4)
}

// TestInitiateSendsErrorMessageWhenContextNotAdded: when another context
// takes C_I before the Initiator adds its own, an Initiator that received
// message_4 sends an error message, which removes the Responder's context.
// Without message_4 the Responder keeps it.
func TestInitiateSendsErrorMessageWhenContextNotAdded(t *testing.T) {
	cI := []byte{0x37}
	for _, message4 := range []bool{false, true} {
		t.Run(fmt.Sprintf("message4 %v", message4), func(t *testing.T) {
			f := newFixture(t, ResponderConfig{Message4: message4})
			processor := newInitiatorProcessor(t)
			var requests [][]byte
			client := clientFunc(func(payload []byte) (codes.Code, []byte) {
				requests = append(requests, payload)
				if len(requests) == 2 {
					occupant, err := oscore.NewContext(oscore.ContextConfig{
						MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						SenderID:                     []byte{0x01},
						RecipientID:                  cI,
						UnsafeVolatileSenderSequence: true,
						AcceptReplayStateLoss:        true,
					})
					require.NoError(t, err)
					require.NoError(t, processor.AddContext(occupant))
				}
				return f.serve(payload)
			})
			_, err := Initiate(t.Context(), client, InitiatorConfig{
				Config:    f.initiator,
				Processor: processor,
				Message4:  message4,
				ConnID:    func() ([]byte, error) { return bytes.Clone(cI), nil },
			})
			require.Error(t, err)
			cR, _ := splitConnID(t, requests[1])
			id, err := cbor.NewDecoder(cR).ID()
			require.NoError(t, err)
			if !message4 {
				require.Len(t, requests, 2)
				require.True(t, f.processor.HasRecipientID(id))
				return
			}
			require.Len(t, requests, 3)
			errCR, rest := splitConnID(t, requests[2])
			require.Equal(t, cR, errCR)
			code, err := cbor.NewDecoder(rest).Int()
			require.NoError(t, err)
			require.Equal(t, int64(edhoc.ErrCodeUnspecified), code)
			require.False(t, f.processor.HasRecipientID(id))
		})
	}
}
