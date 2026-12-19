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
	// for message_3 (RFC 9528, Section 9.7), other than those whose message_3
	// is being processed. At the limit, a new message_1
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
	// rejects message_3 combined with an OSCORE request. Both sides must
	// agree on it (InitiatorConfig.Message4).
	//
	// With Message4, the session's OSCORE context is added before message_4
	// is sent. An error message for its C_R within HandshakeTimeout, which
	// the Initiator sends when message_4 fails (RFC 9528, Section 5.5.3),
	// removes the context again. As with a forged message_3, anyone who sees
	// C_R can send one.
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
	// processor instead. It must not block, as the request waits for it.
	Errors func(error)
}

// A Responder answers EDHOC handshakes as the EDHOC Responder and the CoAP
// server. It is safe for concurrent use.
type Responder struct {
	cfg ResponderConfig

	mu sync.Mutex
	// pending holds the handshakes waiting for message_3, by C_R.
	pending map[string]*pendingHandshake
	// sentMessage4 holds when the sessions that sent message_4 stop
	// accepting an error message for it, by C_R.
	sentMessage4 map[string]time.Time
	now          func() time.Time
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
		cfg:          cfg,
		pending:      make(map[string]*pendingHandshake),
		sentMessage4: make(map[string]time.Time),
		now:          time.Now,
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
// (Internal Server Error) response. A received EDHOC error message ends the
// handshake and is answered with an empty 4.00, as an error message is never
// answered with one (RFC 9528, Section 6). When the OSCORE context of a
// session completed without message_4 cannot be added, the Initiator already
// has the session, so the 5.00 carries no error message either.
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
		handshake.Close()
		return codes.BadRequest, errorMessage(err, ""), err
	}
	// C_I becomes the Sender ID of the OSCORE context, so a C_I that cannot
	// be one fails the handshake now, not after message_3.
	if err = checkOSCOREIDLength(info.Suite, info.PeerConnID, "C_I"); err != nil {
		handshake.Close()
		return codes.BadRequest, errorMessage(err, ""), err
	}
	connID, err := r.freeConnID(processor, info.Suite, info.PeerConnID)
	if err != nil {
		handshake.Close()
		return codes.InternalServerError, errorMessage(nil, ""), err
	}
	msg2, err := handshake.WriteMessage2(connID)
	if err != nil {
		handshake.Close()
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
// It fails if ResponderConfig.ConnID returns a C_R too long to be an OSCORE
// ID with suite.
func (r *Responder) freeConnID(processor *oscore.Processor, suite edhoc.Suite, peerConnID []byte) ([]byte, error) {
	generate := r.cfg.ConnID
	if generate == nil {
		generate = newConnID
	}
	for range connIDAttempts {
		connID, err := generate()
		if err != nil {
			return nil, err
		}
		if err = checkOSCOREIDLength(suite, connID, "C_R"); err != nil {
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
// other than those in use, and forgets the sessions that sent message_4
// longer than HandshakeTimeout ago.
func (r *Responder) dropExpiredLocked(now time.Time) {
	for id, expires := range r.sentMessage4 {
		if !now.Before(expires) {
			delete(r.sentMessage4, id)
		}
	}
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

// noHandshake answers a message for C_R connID that has no pending
// handshake. An error message after message_4 removes the session's context:
// message_4 failed, so the session ends on this side too (RFC 9528, Section
// 5.5.3). No error message answers an error message.
func (r *Responder) noHandshake(processor *oscore.Processor, connID []byte, received bool) (codes.Code, []byte, error) {
	if !received {
		return codes.BadRequest, errorMessage(nil, "unknown C_R"), errUnknownConnID
	}
	if !r.takeSentMessage4(connID) {
		return codes.BadRequest, nil, errUnknownConnID
	}
	if err := processor.RemoveContext(connID, nil); err != nil && !errors.Is(err, oscore.ErrNoSecurityContext) {
		return codes.BadRequest, nil, err
	}
	return codes.BadRequest, nil, errMessage4Failed
}

// message3 processes message_3 of the handshake with C_R connID, adds the
// session's OSCORE context and returns message_4, or nil.
func (r *Responder) message3(ctx context.Context, processor *oscore.Processor, connID, msg []byte) (codes.Code, []byte, error) {
	// An error message in place of message_3, or for message_4, ends the
	// handshake and is not answered with one (RFC 9528, Section 6).
	received := isErrorMessage(msg)
	handshake := r.take(connID)
	if handshake == nil {
		return r.noHandshake(processor, connID, received)
	}
	defer r.release(connID)
	code, msg4, err := r.complete(ctx, processor, handshake, msg, r.cfg.Message4)
	if err == nil && r.cfg.Message4 {
		r.storeSentMessage4(connID)
	}
	if err != nil {
		if received {
			return codes.BadRequest, nil, err
		}
		var notAdded *contextNotAddedError
		if errors.As(err, &notAdded) && !r.cfg.Message4 {
			// Without message_4 the EDHOC session is complete for the
			// Initiator once it has sent message_3 (RFC 9528, Section
			// 5.1); only the OSCORE context failed, so no error message
			// follows.
			return code, nil, err
		}
		return code, errorMessage(err, ""), err
	}
	return codes.Changed, msg4, nil
}

// errMessage4Failed is an error message received for message_4.
var errMessage4Failed = errors.New("edhoc: the Initiator rejected message_4")

// storeSentMessage4 records that the session with C_R connID sent message_4.
// At MaxHandshakes records the oldest is dropped.
func (r *Responder) storeSentMessage4(connID []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.dropExpiredLocked(now)
	if len(r.sentMessage4) >= r.cfg.MaxHandshakes {
		var oldestID string
		var oldest time.Time
		for id, expires := range r.sentMessage4 {
			if oldestID == "" || expires.Before(oldest) {
				oldestID, oldest = id, expires
			}
		}
		delete(r.sentMessage4, oldestID)
	}
	r.sentMessage4[string(connID)] = now.Add(r.cfg.HandshakeTimeout)
}

// takeSentMessage4 reports whether the session with C_R connID sent
// message_4 within HandshakeTimeout, and forgets it.
func (r *Responder) takeSentMessage4(connID []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropExpiredLocked(r.now())
	if _, ok := r.sentMessage4[string(connID)]; !ok {
		return false
	}
	delete(r.sentMessage4, string(connID))
	return true
}

// contextNotAddedError is a session whose OSCORE context could not be added.
type contextNotAddedError struct{ err error }

func (e *contextNotAddedError) Error() string {
	return "edhoc: add the OSCORE context: " + e.err.Error()
}

func (e *contextNotAddedError) Unwrap() error { return e.err }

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
		return codes.InternalServerError, nil, &contextNotAddedError{err: err}
	}
	return codes.Changed, msg4, nil
}

// IncomingRequestHook is an oscore.IncomingRequestHook for message_3
// combined with an OSCORE request (RFC 9668). It finds the handshake by the
// request's KID, which is C_R, processes message_3 from the start of the
// payload, adds the session's OSCORE context to processor and returns the
// request without message_3 and the EDHOC option. Requests without the
// EDHOC option are returned unchanged. PeerCredential is called with a
// context that ends after HandshakeTimeout. A request whose OSCORE option
// has no KID is rejected.
//
// The hook runs where the transport processes OSCORE: for UDP, on the
// server's loop that reads every peer's datagrams. Config.PeerCredential and
// Established must then return quickly, as the server reads nothing else
// while they run.
func (r *Responder) IncomingRequestHook(processor *oscore.Processor, request message.Message) (message.Message, error) {
	if !request.Options.HasOption(message.EDHOC) {
		return request, nil
	}
	value, _ := request.Options.GetBytes(message.OSCORE)
	option, err := oscore.UnmarshalOption(value)
	if err != nil {
		return message.Message{}, err
	}
	if !option.SenderIDSet {
		return message.Message{}, errors.New("edhoc: combined request without a KID")
	}
	if r.cfg.Message4 {
		// The session cannot complete without message_4, so it ends here
		// (RFC 9668, Section 3.3.1).
		if r.take(option.SenderID) != nil {
			r.release(option.SenderID)
		}
		return message.Message{}, errors.New("edhoc: combined request to a Responder that sends message_4")
	}
	d := cbor.NewDecoder(request.Payload)
	msg3, err := d.Raw()
	if err != nil || d.Done() {
		return message.Message{}, errors.New("edhoc: malformed combined request payload")
	}
	handshake := r.take(option.SenderID)
	if handshake == nil {
		return message.Message{}, errUnknownConnID
	}
	defer r.release(option.SenderID)
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.HandshakeTimeout)
	defer cancel()
	code, _, err := r.complete(ctx, processor, handshake, msg3, false)
	if err != nil {
		if code == codes.InternalServerError {
			return message.Message{}, fmt.Errorf("%w: %w", oscore.ErrInternalProcessing, err)
		}
		return message.Message{}, err
	}
	request.Options = request.Options.Remove(message.EDHOC)
	request.Payload = d.Rest()
	return request, nil
}
