package coap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// A Client sends a POST request and returns the response. The UDP, DTLS, TCP
// and TLS client connections (*client.Conn of each transport) and mux.Conn
// implement it.
type Client interface {
	Post(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error)
}

// messageReleaser is implemented by a Client whose responses come from a
// message pool, such as the UDP and TCP client connections, which the caller
// returns them to.
type messageReleaser interface {
	ReleaseMessage(m *pool.Message)
}

// releaseResponse returns resp to the pool of client, if it has one.
func releaseResponse(client Client, resp *pool.Message) {
	if r, ok := client.(messageReleaser); ok && resp != nil {
		r.ReleaseMessage(resp)
	}
}

// InitiatorConfig configures Initiate.
type InitiatorConfig struct {
	// Config is the EDHOC configuration of the session.
	Config *edhoc.Config

	// Processor is the processor of the client connection, to which the
	// session's OSCORE context is added.
	Processor *oscore.Processor

	// Message4 expects message_4 in the response to message_3, as sent by a
	// Responder with ResponderConfig.Message4. Both sides must agree on it.
	Message4 bool

	// Combined sends message_3 in the first OSCORE request instead of in its
	// own POST (RFC 9668, Section 3): Initiate returns after message_2 with
	// the context added, and the first request protected with it is the
	// EDHOC + OSCORE request. Established is then called before the Responder
	// has the session. It cannot be used with Message4.
	Combined bool

	// ConnID, if set, returns C_I, which is also the OSCORE Recipient ID of
	// the context. Without it, C_I is 4 random bytes. A C_I that is the
	// Recipient ID of a context of Processor is drawn again; as for
	// ResponderConfig.ConnID, it must not draw from the same IDs as other
	// key exchanges on Processor.
	ConnID func() ([]byte, error)

	// Established, if set, is called with the completed session and the
	// OSCORE context added for it, before Initiate returns. The session is
	// closed when Established returns.
	Established func(ctx context.Context, session *edhoc.Session, context *oscore.Context)

	// Debug, if set, receives printf-style diagnostics of each step of the
	// handshake: the responses to message_1 and message_3, a retry with
	// other suites, the error messages sent or not sent, and the context
	// added.
	Debug func(format string, args ...any)
}

// debugFunc is InitiatorConfig.Debug, which may be nil.
type debugFunc func(format string, args ...any)

func (d debugFunc) printf(format string, args ...any) {
	if d != nil {
		d(format, args...)
	}
}

// Initiate runs an EDHOC handshake as the EDHOC Initiator with the server
// behind client, sending message_1 and message_3 to Path, and adds the
// session's OSCORE context to cfg.Processor. When the server rejects the
// selected cipher suite in its answer to message_1, Initiate starts again
// once with a suite the server supports. C_I must fit the OSCORE IDs of the
// selected suite.
//
// Every context of the processor is also an outgoing one: once it holds
// more than one, outgoing requests need an OutgoingContextSelector, which
// can pick the returned context, or the caller removes a context the new one
// replaces with RemoveContextInstance, which, unlike RemoveContext, keeps a
// context that has replaced the removed one since.
//
// When Initiate rejects message_2, the answer to message_3 or a C_R that
// cannot be an OSCORE ID, it sends an EDHOC error message with C_R to Path
// (RFC 9528, Sections 5.3.3, 5.5.3 and Appendix A.2.1), unless the server
// sent one, and waits at most 5 seconds for the answer, which it ignores.
// It cannot when message_2 fails before C_R is decrypted; the server then
// drops the handshake after its HandshakeTimeout. When message_2 fails
// after, C_R is not authenticated: the error message may go to a handshake
// other than the one that sent message_2.
//
// A message_4 from a server that is not expected to send one
// (InitiatorConfig.Message4) is still checked. An error response to
// message_3 with neither message_4 nor an error message also gets an error
// message when message_4 is expected, as the Responder may have sent
// message_4 and added its context. Without message_4 it does not: the
// session is complete for the Initiator once it has sent message_3 (RFC
// 9528, Section 5.1). Such a response, like the empty 5.00 of a Responder
// whose context could not be added, means that the Responder has ended its
// side, or never processed message_3, such as a proxy's 5.04, in which case
// its pending handshake expires after its HandshakeTimeout. A 2.04 with a
// body that is neither, with a Content-Format other than
// application/edhoc+cbor-seq, gets an error message too; a Responder that
// sends no message_4 then keeps the context it added, as the error message
// finds no handshake.
//
// C_I is checked to be free in cfg.Processor before message_1 but not
// reserved: if another context takes it as its Recipient ID before the
// handshake completes, Initiate fails to add its context. If it received
// message_4, it then sends an error message, so that the Responder removes its
// context too; without message_4 the Responder keeps it until it expires
// or is evicted.
//
// A request with message_3 that gets no response at all, with or without
// message_4, also gets an error message, as whether message_3 arrived is
// unknown. It is sent even when ctx is done, so Initiate may then return up
// to 5 seconds later. Over UDP such a request fails only once its
// retransmissions have run out, by which time the Responder may no longer
// match the error message to its session (HandshakeTimeout) and keeps its
// context.
//
// With InitiatorConfig.Combined, Initiate sends no message_3: the first
// request protected with the returned context carries it, and should be sent
// within the Responder's HandshakeTimeout. Only that request carries it:
// other requests with the context wait, on their own context, until it is
// answered, as sent before it they could reach the Responder first and be
// answered without OSCORE (RFC 9668, Section 3.2.1). They also go once the
// context of the first request ends.
// A request whose write certainly did not send it gives message_3 back, and
// the next request carries it. The first request cannot use Q-Block1 (in
// Q-Block Auto mode a request with a body uses Block1 instead), and message_3
// makes it larger than the transport sized it for, which Block1 sizing does
// not count; a request whose combined payload would exceed
// oscore.MaxUnfragmentedSize fails with oscore.ErrEDHOCCombinedPayloadTooLarge
// and leaves message_3 pending (RFC 9668, Section 3.2.2, Step 3.1).
// If the Responder answers it with an EDHOC error message (a 4.xx or 5.xx
// with Content-Format application/edhoc+cbor-seq, RFC 9668, Section 3.3.1) or
// any other unprotected 4.xx or 5.xx, the response is delivered, the
// processor removes the context, and the caller runs Initiate again. An
// unprotected 4.00, 4.01 or 4.02 without an EDHOC error message, which the
// Responder sends when the EDHOC part succeeded and only OSCORE processing of
// the request failed (RFC 8613, Section 8.2), is delivered and leaves the
// context, which the Responder most likely holds. If later requests with the
// context also get an unprotected 4.01, the Responder does not have it: the
// caller removes the context with RemoveContextInstance and runs Initiate
// again. The context is not removed once a message from the
// Responder protected with it has been verified, which shows that the
// Responder has the session. As EDHOC error messages are not authenticated
// (RFC 9528, Section 6), an on-path attacker can make the Initiator drop a
// context before that. If the first
// request gets no response at all, whether the Responder has the session is
// unknown: the caller removes the context with RemoveContextInstance and runs
// Initiate again.
func Initiate(ctx context.Context, client Client, cfg InitiatorConfig) (*oscore.Context, error) {
	if client == nil || cfg.Config == nil || cfg.Processor == nil {
		return nil, errors.New("edhoc: client, InitiatorConfig.Config and Processor are required")
	}
	if cfg.Combined && cfg.Message4 {
		return nil, errors.New("edhoc: InitiatorConfig.Combined cannot be used with Message4")
	}
	connID, err := freeInitiatorConnID(cfg)
	if err != nil {
		return nil, err
	}
	securityContext, retry, err := initiate(ctx, client, cfg, connID)
	if len(retry) > 0 {
		debugFunc(cfg.Debug).printf("edhoc initiator: C_I=%x retries with the suites of the server %v", connID, retry)
		securityContext, _, err = initiate(ctx, client, cfg, connID, retry...)
	}
	debugFunc(cfg.Debug).printf("edhoc initiator: C_I=%x done: %v", connID, err)
	return securityContext, err
}

// freeInitiatorConnID returns a C_I that is not the Recipient ID of a
// context of cfg.Processor.
func freeInitiatorConnID(cfg InitiatorConfig) ([]byte, error) {
	generate := cfg.ConnID
	if generate == nil {
		generate = newConnID
	}
	for range connIDAttempts {
		connID, err := generate()
		if err != nil {
			return nil, err
		}
		if !cfg.Processor.HasRecipientID(connID) {
			return connID, nil
		}
	}
	return nil, errors.New("edhoc: no free connection identifier")
}

// initiate runs one handshake. When the server rejects the selected suite in
// its answer to message_1, it returns the suites the server supports.
func initiate(
	ctx context.Context,
	client Client,
	cfg InitiatorConfig,
	connID []byte,
	peerSuites ...edhoc.Suite,
) (*oscore.Context, []edhoc.Suite, error) {
	initiator, err := edhoc.NewInitiator(cfg.Config, connID, peerSuites...)
	if err != nil {
		return nil, nil, err
	}
	defer initiator.Close()
	// C_I becomes the Recipient ID of the OSCORE context.
	if err = checkOSCOREIDLength(initiator.Suite(), connID, "C_I"); err != nil {
		return nil, nil, err
	}

	debug := debugFunc(cfg.Debug)
	debug.printf("edhoc initiator: message_1 with C_I=%x suite=%v", connID, initiator.Suite())
	retry, err := exchangeMessage1(ctx, client, initiator, len(peerSuites) == 0, debug)
	if err != nil {
		return nil, retry, err
	}

	// C_R becomes the Sender ID of the OSCORE context; checked before
	// message_3 costs a signature or MAC.
	if err = checkOSCOREIDLength(initiator.Suite(), initiator.PeerConnID(), "C_R"); err != nil {
		sendErrorMessage(ctx, client, initiator.PeerConnID(), err, nil)
		return nil, nil, err
	}
	msg3, err := initiator.WriteMessage3()
	if err != nil {
		// C_R is known from message_2: an error message ends the
		// handshake on the Responder too, which then releases it at once
		// (RFC 9528, Section 6).
		sendErrorMessage(ctx, client, initiator.PeerConnID(), err, nil)
		return nil, nil, err
	}
	session, err := initiator.Session()
	if err != nil {
		return nil, nil, err
	}
	_, peerConnID := session.ConnIDs()
	if cfg.Combined {
		securityContext, combinedErr := addCombinedContext(ctx, client, cfg, session, msg3, peerConnID, debug)
		return securityContext, nil, combinedErr
	}
	code, msg4, edhocPayload, err := post(ctx, client, append(cbor.AppendID(nil, peerConnID), msg3...))
	debug.printf("edhoc initiator: message_3 with C_R=%x answered %v with %d bytes, EDHOC=%v, error message=%v: %v",
		peerConnID, code, len(msg4), edhocPayload, isErrorMessage(msg4), err)
	if err != nil {
		session.Close()
		err = fmt.Errorf("edhoc: send message_3: %w", err)
		// Whether message_3 arrived is unknown. If it did not, an error
		// message releases the Responder's handshake at once. If it did
		// and the Responder sent message_4 that was lost, it ends that
		// session too (RFC 9528, Section 5.5.3); without message_4 the
		// session is complete and the error message finds no handshake.
		// It is sent even once ctx is done, within the error message
		// timeout.
		sent := sendErrorMessage(context.WithoutCancel(ctx), client, peerConnID, err, nil)
		debug.printf("edhoc initiator: message_3 with C_R=%x not answered, error message sent=%v", peerConnID, sent)
		return nil, nil, err
	}
	// The body as received, so that an error message sent without
	// Content-Format is not answered with one either.
	received := msg4
	if !edhocPayload {
		if len(msg4) > 0 && code == codes.Changed {
			// A 2.04 with a body that is not EDHOC confirms nothing: it is
			// neither the empty response nor message_4.
			session.Close()
			sendErrorMessage(ctx, client, peerConnID, errors.New("edhoc: response to message_3 is not EDHOC"), received)
			return nil, nil, fmt.Errorf("edhoc: server answered message_3 with %v and a body that is not EDHOC", code)
		}
		msg4 = nil
	}
	if err = readResponse3(initiator, code, msg4, cfg.Message4); err != nil {
		session.Close()
		// Without message_4 the session is complete for the Initiator once
		// it has sent message_3 (RFC 9528, Section 5.1), so an error response
		// without EDHOC data, such as the 5.00 of a server that processed
		// message_3 but could not add its OSCORE context, is not answered
		// with an error message. With message_4 it is, as the server may
		// have sent message_4 and added its context. A 2.04 without EDHOC
		// data has either succeeded or returned above.
		sent := (cfg.Message4 || len(msg4) > 0) && sendErrorMessage(ctx, client, peerConnID, err, received)
		debug.printf("edhoc initiator: response to message_3 with C_R=%x rejected, error message sent=%v: %v",
			peerConnID, sent, err)
		return nil, nil, err
	}
	securityContext, err := addInitiatorContext(ctx, client, cfg, session, peerConnID, len(msg4) > 0, debug)
	return securityContext, nil, err
}

// addInitiatorContext adds the OSCORE context of the completed session with
// C_R peerConnID to cfg.Processor. If that fails once message_4 was
// received, the Responder, which has added its context, is sent an error
// message, as when message_4 fails (RFC 9528, Section 5.5.3); without
// message_4 it keeps its context, as the session is complete for it.
func addInitiatorContext(
	ctx context.Context, client Client, cfg InitiatorConfig, session *edhoc.Session, peerConnID []byte, message4 bool, debug debugFunc,
) (*oscore.Context, error) {
	securityContext, err := addSessionContext(ctx, cfg.Processor, session, nil, cfg.Established)
	debug.printf("edhoc initiator: context for C_R=%x added: %v", peerConnID, err)
	if err != nil && message4 {
		sent := sendErrorMessage(context.WithoutCancel(ctx), client, peerConnID, err, nil)
		debug.printf("edhoc initiator: context for C_R=%x not added, error message sent=%v", peerConnID, sent)
	}
	return securityContext, err
}

// addCombinedContext adds the OSCORE context of the session with C_R
// peerConnID to cfg.Processor, with message_3 pending for the first request
// protected with it (RFC 9668, Section 3.2.1). If that fails, the Responder,
// which still holds the handshake, is sent an error message, which releases
// it at once.
func addCombinedContext(
	ctx context.Context, client Client, cfg InitiatorConfig, session *edhoc.Session, msg3, peerConnID []byte, debug debugFunc,
) (*oscore.Context, error) {
	securityContext, err := addSessionContext(ctx, cfg.Processor, session, msg3, cfg.Established)
	debug.printf("edhoc initiator: context for C_R=%x added with message_3 pending: %v", peerConnID, err)
	if err != nil {
		// The error message also releases the Responder when ctx has ended.
		sendErrorMessage(context.WithoutCancel(ctx), client, peerConnID, err, nil)
	}
	return securityContext, err
}

// exchangeMessage1 sends message_1 and reads message_2. When the server
// rejects the selected suite and canRetry is set, it returns the suites the
// server supports.
func exchangeMessage1(ctx context.Context, client Client, initiator *edhoc.Initiator, canRetry bool, debug debugFunc) ([]edhoc.Suite, error) {
	msg1, err := initiator.WriteMessage1()
	if err != nil {
		return nil, err
	}
	code, msg2, edhocPayload, err := post(ctx, client, append([]byte{cborTrue}, msg1...))
	debug.printf("edhoc initiator: message_1 answered %v with %d bytes, EDHOC=%v, error message=%v: %v",
		code, len(msg2), edhocPayload, isErrorMessage(msg2), err)
	if err != nil {
		return nil, fmt.Errorf("edhoc: send message_1: %w", err)
	}
	if code != codes.Changed && !edhocPayload {
		return nil, fmt.Errorf("edhoc: server answered message_1 with %v", code)
	}
	// An EDHOC error message is passed to ReadMessage2, which returns it as
	// a *PeerError.
	if _, err = initiator.ReadMessage2(ctx, msg2); err != nil {
		peerConnID := initiator.PeerConnID()
		sent := sendErrorMessage(ctx, client, peerConnID, err, msg2)
		debug.printf("edhoc initiator: message_2 rejected, C_R=%x known=%v, error message sent=%v: %v",
			peerConnID, peerConnID != nil, sent, err)
		var peerErr *edhoc.PeerError
		if canRetry && errors.As(err, &peerErr) && peerErr.Code == edhoc.ErrCodeWrongSelectedSuite {
			return peerErr.Suites, err
		}
		return nil, err
	}
	if code != codes.Changed {
		return nil, fmt.Errorf("edhoc: server answered message_1 with %v", code)
	}
	return nil, nil
}

// readResponse3 checks the response to message_3: message_4 if message4 is
// set, otherwise an empty 2.04 (Changed), or an EDHOC error message. A
// message_4 that is not expected is checked too.
func readResponse3(initiator *edhoc.Initiator, code codes.Code, payload []byte, message4 bool) error {
	if len(payload) == 0 {
		if code == codes.Changed && !message4 {
			return nil
		}
		return fmt.Errorf("edhoc: server answered message_3 with %v", code)
	}
	// ReadMessage4 also returns an EDHOC error message as a *PeerError.
	if _, err := initiator.ReadMessage4(payload); err != nil {
		return err
	}
	if code != codes.Changed {
		return fmt.Errorf("edhoc: server answered message_3 with %v", code)
	}
	return nil
}

// errorMessageTimeout bounds how long Initiate waits for the answer to an
// error message it sends, such as the retransmissions of a confirmable
// request to a server that does not answer.
const errorMessageTimeout = 5 * time.Second

// sendErrorMessage sends the EDHOC error message for err with C_R peerConnID
// to Path, if C_R is known, and ignores the answer. An error that is not an
// *edhoc.Error gets ERR_CODE 1. received is the message that failed: an
// error message from the server, also a malformed one or one with ERR_CODE
// 0, is never answered with one (RFC 9528, Section 6). It reports whether
// the error message was sent and answered.
func sendErrorMessage(ctx context.Context, client Client, peerConnID []byte, err error, received []byte) bool {
	if peerConnID == nil || isErrorMessage(received) {
		return false
	}
	msg := errorMessage(err, "")
	if msg == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, errorMessageTimeout)
	defer cancel()
	resp, err := client.Post(ctx, Path, message.AppCIDEDHOCCBORSeq, bytes.NewReader(append(cbor.AppendID(nil, peerConnID), msg...)))
	if err != nil {
		return false
	}
	releaseResponse(client, resp)
	return true
}

// post sends payload to Path and returns the response code and payload, and
// whether the payload is EDHOC data: not empty and with Content-Format
// application/edhoc+cbor-seq, or in a 2.04 (Changed) without Content-Format,
// as some Responders leave the option out.
func post(ctx context.Context, client Client, payload []byte) (codes.Code, []byte, bool, error) {
	resp, err := client.Post(ctx, Path, message.AppCIDEDHOCCBORSeq, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, false, err
	}
	defer releaseResponse(client, resp)
	body, err := resp.ReadBody()
	if err != nil {
		return 0, nil, false, err
	}
	format, err := resp.ContentFormat()
	edhocData := len(body) > 0 && (err == nil && format == message.AppEDHOCCBORSeq ||
		errors.Is(err, message.ErrOptionNotFound) && resp.Code() == codes.Changed)
	return resp.Code(), body, edhocData, nil
}
