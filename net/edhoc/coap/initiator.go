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
}

// Initiate runs an EDHOC handshake as the EDHOC Initiator with the server
// behind client, sending message_1 and message_3 to Path, and adds the
// session's OSCORE context to cfg.Processor. When the server rejects the
// selected cipher suite, Initiate starts again once with a suite the server
// supports.
//
// Every context of the processor is also an outgoing one: once it holds
// more than one, outgoing requests need an OutgoingContextSelector, which
// can pick the returned context, or the caller removes a context the new one
// replaces with RemoveContext. When Initiate rejects message_2 or message_4,
// or a C_R that cannot be an OSCORE ID, it sends an EDHOC error message with
// C_R to Path (RFC 9528, Sections 5.3.3, 5.5.3 and Appendix A.2.1) and
// waits at most 5 seconds for the answer, which it ignores. It cannot when
// message_2 fails before C_R is decrypted;
// the server then drops the handshake after its HandshakeTimeout.
func Initiate(ctx context.Context, client Client, cfg InitiatorConfig) (*oscore.Context, error) {
	if cfg.Config == nil || cfg.Processor == nil {
		return nil, errors.New("edhoc: InitiatorConfig.Config and Processor are required")
	}
	connID, err := freeInitiatorConnID(cfg)
	if err != nil {
		return nil, err
	}
	securityContext, err := initiate(ctx, client, cfg, connID)
	var peerErr *edhoc.PeerError
	if errors.As(err, &peerErr) && peerErr.Code == edhoc.ErrCodeWrongSelectedSuite {
		securityContext, err = initiate(ctx, client, cfg, connID, peerErr.Suites...)
	}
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

func initiate(ctx context.Context, client Client, cfg InitiatorConfig, connID []byte, peerSuites ...edhoc.Suite) (*oscore.Context, error) {
	initiator, err := edhoc.NewInitiator(cfg.Config, connID, peerSuites...)
	if err != nil {
		return nil, err
	}
	defer initiator.Close()

	msg1, err := initiator.WriteMessage1()
	if err != nil {
		return nil, err
	}
	code, msg2, edhocPayload, err := post(ctx, client, append([]byte{cborTrue}, msg1...))
	if err != nil {
		return nil, fmt.Errorf("edhoc: send message_1: %w", err)
	}
	if code != codes.Changed && !edhocPayload {
		return nil, fmt.Errorf("edhoc: server answered message_1 with %v", code)
	}
	// An EDHOC error message is passed to ReadMessage2, which returns it as
	// a *PeerError.
	if _, err = initiator.ReadMessage2(ctx, msg2); err != nil {
		sendErrorMessage(ctx, client, initiator.PeerConnID(), err)
		return nil, err
	}
	if code != codes.Changed {
		return nil, fmt.Errorf("edhoc: server answered message_1 with %v", code)
	}

	msg3, err := initiator.WriteMessage3()
	if err != nil {
		return nil, err
	}
	session, err := initiator.Session()
	if err != nil {
		return nil, err
	}
	_, peerConnID := session.ConnIDs()
	// C_R becomes the Sender ID of the OSCORE context.
	if err = checkOSCOREIDLength(session.Suite(), peerConnID, "C_R"); err != nil {
		session.Close()
		sendErrorMessage(ctx, client, peerConnID, err)
		return nil, err
	}
	code, msg4, edhocPayload, err := post(ctx, client, append(cbor.AppendID(nil, peerConnID), msg3...))
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("edhoc: send message_3: %w", err)
	}
	if !edhocPayload {
		msg4 = nil
	}
	if err := readResponse3(initiator, code, msg4, cfg.Message4); err != nil {
		session.Close()
		sendErrorMessage(ctx, client, peerConnID, err)
		return nil, err
	}
	return addSessionContext(ctx, cfg.Processor, session, cfg.Established)
}

// readResponse3 checks the response to message_3: message_4 if message4 is
// set, otherwise an empty 2.04 (Changed), or an EDHOC error message.
func readResponse3(initiator *edhoc.Initiator, code codes.Code, payload []byte, message4 bool) error {
	if code == codes.Changed && !message4 {
		return nil
	}
	if len(payload) == 0 {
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
// to Path, if err calls for one and C_R is known, and ignores the answer.
// Only an *edhoc.Error calls for one: an error message received from the
// server does not (RFC 9528, Section 6).
func sendErrorMessage(ctx context.Context, client Client, peerConnID []byte, err error) {
	msg := edhoc.ErrorMessage(err)
	if peerConnID == nil || msg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, errorMessageTimeout)
	defer cancel()
	_, _ = client.Post(ctx, Path, message.AppCIDEDHOCCBORSeq, bytes.NewReader(append(cbor.AppendID(nil, peerConnID), msg...)))
}

// post sends payload to Path and returns the response code and payload, and
// whether the payload is EDHOC data: not empty and with Content-Format
// application/edhoc+cbor-seq.
func post(ctx context.Context, client Client, payload []byte) (codes.Code, []byte, bool, error) {
	resp, err := client.Post(ctx, Path, message.AppCIDEDHOCCBORSeq, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, false, err
	}
	body, err := resp.ReadBody()
	if err != nil {
		return 0, nil, false, err
	}
	format, err := resp.ContentFormat()
	return resp.Code(), body, err == nil && format == message.AppEDHOCCBORSeq && len(body) > 0, nil
}
