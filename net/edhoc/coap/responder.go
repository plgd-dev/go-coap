package coap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// cborTrue is the CBOR simple value true, which starts the payload of a
// request carrying message_1 (RFC 9528, Appendix A.2.1).
const cborTrue = 0xf5

// errUnknownConnID is a message_3 for no pending handshake: an unknown or
// expired C_R, or one whose message_3 was already received.
var errUnknownConnID = errors.New("edhoc: no handshake waits for message_3 with this C_R")

// connIDAttempts bounds how often a Responder draws a new C_R when the one
// it drew is in use.
const connIDAttempts = 8

// ResponderConfig configures a Responder.
type ResponderConfig struct {
	// Config is the EDHOC configuration of every session. It must not be
	// changed once passed to NewResponder.
	Config *edhoc.Config

	// MaxHandshakes bounds the handshakes that have sent message_2 and wait
	// for message_3 (RFC 9528, Section 9.7). At the limit, a new message_1
	// replaces the oldest of them, so anyone who sends MaxHandshakes
	// message_1 within a HandshakeTimeout pushes out the handshakes of
	// others, and each message_1 costs the Responder its Diffie-Hellman
	// computations before any limit applies. A server exposed to untrusted
	// peers should limit message_1 per peer, or check the peer's address
	// first, for example with an Echo option (RFC 9528, Section 9.7). A
	// message_3 that fails ends its handshake (RFC 9528, Section 5.4.3), so
	// anyone who sees C_R in message_2 can end the handshake with a forged
	// message_3. It must be positive.
	MaxHandshakes int

	// HandshakeTimeout is how long a handshake waits for message_3 after
	// message_2. It must be positive.
	HandshakeTimeout time.Duration

	// Message4 sends message_4 in the response to message_3. Without it the
	// response is an empty 2.04 (Changed). A Responder that sends message_4
	// rejects message_3 combined with an OSCORE request.
	Message4 bool

	// ConnID, if set, returns C_R for a new session, which is also the
	// OSCORE Recipient ID of its context. Without it, C_R is 4 random bytes.
	// A C_R that is C_I, the C_R of a pending handshake or the Recipient ID
	// of a context of the processor is drawn again. The Responder cannot see
	// the IDs that other key exchanges on the same processor have handed out
	// but not yet added, so a ConnID must not draw from the same IDs as theirs.
	ConnID func() ([]byte, error)

	// Established, if set, is called with each completed session and the
	// OSCORE context added for it, for example to record which peer
	// credential (Session.PeerCredential) the context belongs to. It is
	// called before the request that completed the session is answered or
	// handled. The session is closed when Established returns.
	Established func(ctx context.Context, session *edhoc.Session, context *oscore.Context)

	// Errors, if set, is called with each failure of a handshake the
	// Handler answers. Failures in IncomingRequestHook are returned to the
	// processor instead.
	Errors func(error)
}

// A Responder answers EDHOC handshakes as the EDHOC Responder and the CoAP
// server. It is safe for concurrent use.
type Responder struct {
	cfg ResponderConfig

	mu sync.Mutex
	// pending holds the handshakes waiting for message_3, by C_R.
	pending map[string]*pendingHandshake
	now     func() time.Time
}

type pendingHandshake struct {
	responder *edhoc.Responder
	expires   time.Time
	// inUse marks a handshake whose message_3 is being processed: its C_R
	// stays taken until release.
	inUse bool
}

// NewResponder returns a Responder.
func NewResponder(cfg ResponderConfig) (*Responder, error) {
	if cfg.Config == nil {
		return nil, errors.New("edhoc: ResponderConfig.Config is nil")
	}
	if cfg.MaxHandshakes <= 0 || cfg.HandshakeTimeout <= 0 {
		return nil, errors.New("edhoc: MaxHandshakes and HandshakeTimeout must be positive")
	}
	// Check the EDHOC configuration once, not with each message_1.
	r, err := edhoc.NewResponder(cfg.Config)
	if err != nil {
		return nil, err
	}
	r.Close()
	return &Responder{
		cfg:     cfg,
		pending: make(map[string]*pendingHandshake),
		now:     time.Now,
	}, nil
}

// Handler returns the handler of the EDHOC resource, to register at Path on
// the server's mux.Router. It adds the context of each completed session to
// processor, which must be the processor of the server's connections.
//
// A request whose payload starts with the CBOR value true carries message_1
// and is answered with message_2. Any other request carries C_R and message_3
// and is answered with message_4 or an empty payload. A failed message is
// answered with an EDHOC error message in a 4.00 (Bad Request), or 5.00
// (Internal Server Error) response.
func (r *Responder) Handler(processor *oscore.Processor) mux.Handler {
	return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
		code, payload, err := r.serve(req, processor)
		if err != nil && r.cfg.Errors != nil {
			r.cfg.Errors(err)
		}
		if len(payload) == 0 {
			err = w.SetResponse(code, 0, nil)
		} else {
			err = w.SetResponse(code, message.AppEDHOCCBORSeq, bytes.NewReader(payload))
		}
		if err != nil && r.cfg.Errors != nil {
			r.cfg.Errors(fmt.Errorf("edhoc: set the response: %w", err))
		}
	})
}

// serve processes an EDHOC request and returns the response code and
// payload, and the error that failed the handshake, if any.
func (r *Responder) serve(req *mux.Message, processor *oscore.Processor) (codes.Code, []byte, error) {
	if req.Code() != codes.POST {
		return codes.MethodNotAllowed, nil, nil
	}
	if format, err := req.ContentFormat(); err == nil && format != message.AppCIDEDHOCCBORSeq {
		return codes.UnsupportedMediaType, nil, nil
	}
	body, err := req.ReadBody()
	if err != nil {
		return codes.BadRequest, errorMessage(nil, ""), fmt.Errorf("edhoc: read the request: %w", err)
	}
	if len(body) > 0 && body[0] == cborTrue {
		return r.message1(req.Context(), processor, body[1:])
	}
	d := cbor.NewDecoder(body)
	connID, err := d.ID()
	if err != nil {
		return codes.BadRequest, errorMessage(nil, "malformed C_R"), fmt.Errorf("edhoc: malformed C_R: %w", err)
	}
	return r.message3(req.Context(), processor, connID, d.Rest())
}

// message1 processes message_1 and returns message_2.
func (r *Responder) message1(ctx context.Context, processor *oscore.Processor, msg []byte) (codes.Code, []byte, error) {
	handshake, err := edhoc.NewResponder(r.cfg.Config)
	if err != nil {
		return codes.InternalServerError, errorMessage(nil, ""), err
	}
	info, err := handshake.ReadMessage1(ctx, msg)
	if err != nil {
		return codes.BadRequest, errorMessage(err, ""), err
	}
	connID, err := r.freeConnID(processor, info.PeerConnID)
	if err != nil {
		handshake.Close()
		return codes.InternalServerError, errorMessage(nil, ""), err
	}
	msg2, err := handshake.WriteMessage2(connID)
	if err != nil {
		return codes.InternalServerError, errorMessage(err, ""), err
	}
	if !r.store(connID, handshake) {
		handshake.Close()
		return codes.InternalServerError, errorMessage(nil, ""), errors.New("edhoc: C_R taken by a concurrent handshake")
	}
	return codes.Changed, msg2, nil
}

// freeConnID returns a C_R that differs from C_I, from the C_R of every
// pending handshake and from the Recipient ID of every context of processor.
func (r *Responder) freeConnID(processor *oscore.Processor, peerConnID []byte) ([]byte, error) {
	generate := r.cfg.ConnID
	if generate == nil {
		generate = newConnID
	}
	for range connIDAttempts {
		connID, err := generate()
		if err != nil {
			return nil, err
		}
		if bytes.Equal(connID, peerConnID) || processor.HasRecipientID(connID) {
			continue
		}
		r.mu.Lock()
		r.dropExpiredLocked(r.now())
		_, used := r.pending[string(connID)]
		r.mu.Unlock()
		if !used {
			return connID, nil
		}
	}
	return nil, errors.New("edhoc: no free connection identifier")
}

// store adds a handshake waiting for message_3, replacing the oldest at
// MaxHandshakes. It reports false if connID was taken in the meantime.
func (r *Responder) store(connID []byte, handshake *edhoc.Responder) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.dropExpiredLocked(now)
	if _, used := r.pending[string(connID)]; used {
		return false
	}
	if len(r.pending) >= r.cfg.MaxHandshakes {
		var oldestID string
		var oldest *pendingHandshake
		for id, p := range r.pending {
			if !p.inUse && (oldest == nil || p.expires.Before(oldest.expires)) {
				oldestID, oldest = id, p
			}
		}
		if oldest != nil {
			oldest.responder.Close()
			delete(r.pending, oldestID)
		}
	}
	r.pending[string(connID)] = &pendingHandshake{responder: handshake, expires: now.Add(r.cfg.HandshakeTimeout)}
	return true
}

// dropExpiredLocked erases and removes the handshakes past their timeout,
// other than those in use.
func (r *Responder) dropExpiredLocked(now time.Time) {
	for id, p := range r.pending {
		if !p.inUse && !now.Before(p.expires) {
			p.responder.Close()
			delete(r.pending, id)
		}
	}
}

// take marks the pending handshake with C_R connID in use and returns it, or
// nil if there is none, it has expired or it is in use. It also drops the
// other expired ones. The caller calls release once the session's context is
// added or the handshake has failed.
func (r *Responder) take(connID []byte) *edhoc.Responder {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropExpiredLocked(r.now())
	p, ok := r.pending[string(connID)]
	if !ok || p.inUse {
		return nil
	}
	p.inUse = true
	return p.responder
}

// release closes and removes the handshake take returned.
func (r *Responder) release(connID []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.pending[string(connID)]; ok && p.inUse {
		p.responder.Close()
		delete(r.pending, string(connID))
	}
}

// message3 processes message_3 of the handshake with C_R connID, adds the
// session's OSCORE context and returns message_4, or nil.
func (r *Responder) message3(ctx context.Context, processor *oscore.Processor, connID, msg []byte) (codes.Code, []byte, error) {
	handshake := r.take(connID)
	if handshake == nil {
		return codes.BadRequest, errorMessage(nil, "unknown C_R"), errUnknownConnID
	}
	defer r.release(connID)
	code, msg4, err := r.complete(ctx, processor, handshake, msg, r.cfg.Message4)
	if err != nil {
		return code, errorMessage(err, ""), err
	}
	return codes.Changed, msg4, nil
}

// complete processes message_3, writes message_4 if message4 is set and adds
// the session's OSCORE context. On error it returns the response code.
func (r *Responder) complete(
	ctx context.Context,
	processor *oscore.Processor,
	handshake *edhoc.Responder,
	msg []byte,
	message4 bool,
) (codes.Code, []byte, error) {
	if _, err := handshake.ReadMessage3(ctx, msg); err != nil {
		return codes.BadRequest, nil, err
	}
	var msg4 []byte
	if message4 {
		var err error
		if msg4, err = handshake.WriteMessage4(); err != nil {
			return codes.InternalServerError, nil, err
		}
	}
	session, err := handshake.Session()
	if err != nil {
		return codes.InternalServerError, nil, err
	}
	if _, err := addSessionContext(ctx, processor, session, r.cfg.Established); err != nil {
		return codes.InternalServerError, nil, fmt.Errorf("add the OSCORE context: %w", err)
	}
	return codes.Changed, msg4, nil
}

// IncomingRequestHook is an oscore.IncomingRequestHook for message_3
// combined with an OSCORE request (RFC 9668). It finds the handshake by the
// request's KID, which is C_R, processes message_3 from the start of the
// payload, adds the session's OSCORE context to processor and returns the
// request without message_3 and the EDHOC option. Requests without the
// EDHOC option are returned unchanged. PeerCredential is called with a
// background context.
//
// The hook runs where the transport processes OSCORE: for UDP, on the
// server's loop that reads every peer's datagrams. Config.PeerCredential and
// Established must then return quickly, as the server reads nothing else
// while they run.
//
// When the EDHOC part fails, the returned error carries an EDHOC error
// message (oscore.WithErrorResponse), which the transport sends in a 4.00
// (Bad Request), or 5.00 (Internal Server Error) response (RFC 9668, Section
// 3.3.1); internal failures also wrap oscore.ErrInternalProcessing.
func (r *Responder) IncomingRequestHook(processor *oscore.Processor, request message.Message) (message.Message, error) {
	if !request.Options.HasOption(message.EDHOC) {
		return request, nil
	}
	if r.cfg.Message4 {
		return message.Message{}, hookError(codes.BadRequest, errMessage4Combined)
	}
	value, _ := request.Options.GetBytes(message.OSCORE)
	option, err := oscore.UnmarshalOption(value)
	if err != nil {
		return message.Message{}, hookError(codes.BadRequest, err)
	}
	d := cbor.NewDecoder(request.Payload)
	msg3, err := d.Raw()
	if err != nil || d.Done() {
		return message.Message{}, hookError(codes.BadRequest, errors.New("edhoc: malformed combined request payload"))
	}
	handshake := r.take(option.SenderID)
	if handshake == nil {
		return message.Message{}, hookError(codes.BadRequest, errUnknownConnID)
	}
	defer r.release(option.SenderID)
	code, _, err := r.complete(context.Background(), processor, handshake, msg3, false)
	if err != nil {
		return message.Message{}, hookError(code, err)
	}
	request.Options = request.Options.Remove(message.EDHOC)
	request.Payload = d.Rest()
	return request, nil
}

// errMessage4Combined is a combined request to a Responder that sends
// message_4.
var errMessage4Combined = errors.New("edhoc: combined request to a Responder that sends message_4")

// hookError returns err carrying the EDHOC error message response with
// code, wrapping oscore.ErrInternalProcessing for a 5.00 code.
func hookError(code codes.Code, err error) error {
	payload := errorMessage(err, "")
	if code == codes.InternalServerError {
		err = fmt.Errorf("%w: %w", oscore.ErrInternalProcessing, err)
	}
	return oscore.WithErrorResponse(err, oscore.ErrorResponse{
		Code:          code,
		ContentFormat: message.AppEDHOCCBORSeq,
		Payload:       payload,
	})
}
