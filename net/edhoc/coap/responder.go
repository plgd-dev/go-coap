package coap

import (
	"bytes"
	"container/heap"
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

// DefaultConnIDQuarantine is how long a C_R stays unused after its handshake
// or session ended, unless ResponderConfig.ConnIDQuarantine says otherwise:
// EXCHANGE_LIFETIME of CoAP over UDP (RFC 7252, Section 4.8.2), within which
// a delayed copy of a request for the ended handshake may still arrive.
const DefaultConnIDQuarantine = 247 * time.Second

// quarantinedPerHandshake is how many quarantined C_R the Responder keeps per
// MaxHandshakes.
const quarantinedPerHandshake = 4

// MaxMessageSize is the largest request body the Handler accepts. EDHOC
// messages are a few hundred bytes, or a few KiB with a certificate chain in
// ID_CRED; larger requests are answered with 4.13 (Request Entity Too
// Large) before any parsing. It does not bound the memory of a body the
// transport reassembles from blocks before the Handler runs: that is the
// transport's blockwise limit.
const MaxMessageSize = 16 * 1024

// busyRetryAfter is the Max-Age, in seconds, of the 5.03 (Service
// Unavailable) response to a message_1 while MaxHandshakes handshakes are
// processing message_3.
const busyRetryAfter = 1

// errTooManyHandshakes is a message_1 while MaxHandshakes handshakes are
// processing their message_3, so none can be replaced.
var errTooManyHandshakes = errors.New("edhoc: MaxHandshakes handshakes are processing message_3")

// errConnIDTaken is a C_R that a concurrent handshake took in the meantime.
var errConnIDTaken = errors.New("edhoc: C_R taken by a concurrent handshake")

// ResponderConfig configures a Responder.
type ResponderConfig struct {
	// Config is the EDHOC configuration of every session. It must not be
	// changed once passed to NewResponder.
	Config *edhoc.Config

	// MaxHandshakes bounds the handshakes that have sent message_2 and wait
	// for message_3 or are processing it (RFC 9528, Section 9.7). At the
	// limit, a new message_1 replaces the oldest of those that wait, or gets
	// 5.03 (Service Unavailable) with Max-Age when all of them are processing
	// message_3, so anyone who sends MaxHandshakes
	// message_1 within a HandshakeTimeout pushes out the handshakes of
	// others, and each message_1 costs the Responder its Diffie-Hellman
	// computations before any limit applies: a message_1 that is still
	// being processed is not counted. A server exposed to untrusted
	// peers should limit message_1 per peer, or check the peer's address
	// first, for example with an Echo option (RFC 9528, Section 9.7). A
	// message_3 that fails ends its handshake (RFC 9528, Section 5.4.3),
	// and a handshake is found by C_R alone, not by the peer's address, so
	// anyone who knows or guesses C_R, which message_2 sends encrypted, can
	// end the handshake with a forged message_3. A ConnID with short or
	// predictable IDs makes that easier. It must be positive.
	MaxHandshakes int

	// HandshakeTimeout is how long a handshake waits for message_3 after
	// message_2. It must be positive.
	HandshakeTimeout time.Duration

	// Message4 sends message_4 in the response to message_3. Without it the
	// response is an empty 2.04 (Changed). A Responder that sends message_4
	// rejects message_3 combined with an OSCORE request. Both sides must
	// agree on it (InitiatorConfig.Message4).
	//
	// With Message4, the session's OSCORE context is added, and Established
	// called, before message_4 is sent. An error message for its C_R within
	// HandshakeTimeout, which the Initiator sends when message_4 fails (RFC
	// 9528, Section 5.5.3), removes the context again and passes a
	// *Message4Error to Errors, so that the application can drop what it
	// recorded in Established. So does one that arrives while message_3 is
	// still being processed, such as after the Initiator's request timed out,
	// once the session is complete. Only an error message from the address
	// that sent message_3 does so, but as with a forged message_3, anyone who
	// sees C_R and can send from that address can send one. An Initiator whose
	// address changes within HandshakeTimeout, after a NAT rebinding or with a
	// DTLS Connection ID, cannot end the session this way; its context then
	// stays until it expires or is evicted. Ending the session removes only
	// its own context: a context that was evicted at SessionContextLimit when
	// this one was added is not restored. An error message is matched by C_R
	// and address alone, so a C_R handed out again after its session ended
	// would let a late error message for the earlier session end the later
	// one; ConnIDQuarantine keeps it from being handed out for a while.
	//
	// At most MaxHandshakes sessions wait for such an error message; a new
	// one drops the session that sent message_4 the longest ago, whose
	// context then also stays. Refusing a new session instead would let
	// completed sessions cap how many handshakes complete per
	// HandshakeTimeout.
	Message4 bool

	// ConnID, if set, returns C_R for a new session, which is also the
	// OSCORE Recipient ID of its context. Without it, C_R is 4 random bytes.
	// A short or predictable C_R lets others guess it and end the handshake
	// (MaxHandshakes).
	// A C_R that is C_I, the C_R of a pending handshake or the Recipient ID
	// of a context of the processor is drawn again. The Responder cannot see
	// the IDs that other key exchanges on the same processor have handed out
	// but not yet added, so a ConnID must not draw from the same IDs as theirs.
	// So is a C_R whose handshake or session ended within ConnIDQuarantine.
	// Removing a context starts no quarantine, so a ConnID must not return
	// the ID of a removed or expired context again until
	// BlockwiseTransferTimeout after its last exchange ended (see
	// ConnIDQuarantine).
	ConnID func() ([]byte, error)

	// ConnIDQuarantine is how long the C_R of a handshake or session that
	// ended, by completing, failing, expiring, being evicted or by an
	// error message, is not handed out again, so that a delayed copy of a
	// request for it, such as a combined request or an error message in
	// place of message_3, cannot end a later handshake with the same C_R.
	// Zero means DefaultConnIDQuarantine, and a negative value none.
	// At most 4 × MaxHandshakes C_R are kept; beyond that the one whose
	// quarantine ends first is dropped early, so under a load that ends
	// more handshakes within ConnIDQuarantine the quarantine is shorter.
	// A ConnID with fewer IDs than that can run out of them: while every
	// C_R it draws is quarantined, a message_1 gets 5.00 (Internal Server
	// Error). With the default ConnID, a
	// random 4-byte C_R, a C_R is unlikely to be drawn again anyway; the
	// quarantine matters for a ConnID with few or predictable IDs.
	// Block-wise transfer state is keyed by the Recipient ID and ID Context,
	// so a session that reuses a C_R can take over an unfinished Block-wise
	// transfer of the session that had it before. The quarantine does not
	// prevent that: for a completed session it starts when the handshake
	// ends, or when the wait for an error message for message_4 ends, and
	// after that only the session's live OSCORE context keeps its C_R from
	// being drawn again. Removing that context (RemoveContext, expiry or
	// eviction) starts no quarantine, so its C_R can be handed out at once.
	// A ConnID must not return an ID again until BlockwiseTransferTimeout,
	// or with Q-Block the longer qblock.Config.NonPartialTimeout of a
	// retained partial body (247 s by default), after the context that had
	// it was removed or expired and its last exchange ended: removal does
	// not end an exchange already using it.
	ConnIDQuarantine time.Duration

	// Established, if set, is called with each completed session and the
	// OSCORE context added for it, for example to record which peer
	// credential (Session.PeerCredential) the context belongs to. It is
	// called before the request that completed the session is answered or
	// handled. The session is closed when Established returns.
	Established func(ctx context.Context, session *edhoc.Session, context *oscore.Context)

	// Errors, if set, is called with each failure of a handshake the
	// Handler answers, and with a *Message4Error when the Initiator rejects
	// message_4. Failures in IncomingRequestHook are returned to the
	// processor instead. It is called from the goroutines that serve
	// requests, so possibly concurrently, and must not block, as the request
	// waits for it.
	Errors func(error)

	// Debug, if set, receives printf-style diagnostics: each request the
	// Handler or IncomingRequestHook processes and how it was answered,
	// and the handshakes and sessions stored, evicted or removed. Like
	// Errors, it may be called concurrently and must not block. It may be
	// called while the Responder holds its lock, so it must not call the
	// Responder.
	Debug func(format string, args ...any)
}

// A Responder answers EDHOC handshakes as the EDHOC Responder and the CoAP
// server. It is safe for concurrent use.
type Responder struct {
	cfg ResponderConfig

	mu sync.Mutex
	// pending holds the handshakes waiting for message_3, by C_R.
	pending map[string]*pendingHandshake
	// sentMessage4 holds the sessions that sent message_4 and accept an
	// error message for it, by C_R.
	sentMessage4 map[string]sentMessage4
	// quarantined holds the C_R of handshakes and sessions that ended, with
	// when each may be handed out again (ResponderConfig.ConnIDQuarantine).
	quarantined map[string]time.Time
	// quarantineEnds orders quarantined by when each quarantine ends, so
	// that expiry and early release need no scan of quarantined. An entry
	// whose time no longer matches quarantined is stale and skipped.
	quarantineEnds quarantineHeap
	now            func() time.Time
}

// quarantineEnd is when the quarantine of the C_R id ends.
type quarantineEnd struct {
	id    string
	until time.Time
}

// quarantineHeap is a min-heap of quarantineEnd by until (container/heap).
type quarantineHeap []quarantineEnd

func (h quarantineHeap) Len() int           { return len(h) }
func (h quarantineHeap) Less(i, j int) bool { return h[i].until.Before(h[j].until) }
func (h quarantineHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *quarantineHeap) Push(x any) {
	if end, ok := x.(quarantineEnd); ok {
		*h = append(*h, end)
	}
}

func (h *quarantineHeap) Pop() any {
	old := *h
	n := len(old)
	end := old[n-1]
	*h = old[:n-1]
	return end
}

// sentMessage4 is a session that sent message_4.
type sentMessage4 struct {
	// expires is when the session stops accepting an error message for
	// message_4.
	expires time.Time
	// peer is the address that sent message_3, the only one whose error
	// message is accepted.
	peer string
	// context is the OSCORE context the session added, the only one an
	// error message for message_4 removes.
	context *oscore.Context
}

type pendingHandshake struct {
	responder *edhoc.Responder
	expires   time.Time
	// inUse marks a handshake whose message_3 is being processed: its C_R
	// stays taken until release.
	inUse bool
	// peer is the address that sent the message_3 being processed.
	peer string
	// peerErr is an error message from peer that arrived while message_3
	// was being processed: with message_4, the session it completes ends
	// at once (see storeSentMessage4). If message_3 fails, the handshake
	// ends anyway and it is dropped.
	peerErr *edhoc.PeerError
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
		sentMessage4: make(map[string]sentMessage4),
		quarantined:  make(map[string]time.Time),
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
// (Internal Server Error) response, a message_1 while all MaxHandshakes
// handshakes are busy with 5.03 (Service Unavailable) with Max-Age and no
// payload, and a request larger than MaxMessageSize with 4.13 (Request Entity
// Too Large). Config.GetConfig and Config.PeerCredential are called with a
// context that ends after HandshakeTimeout; a message that they finish later
// fails with 5.00, and neither a handshake nor a context is kept for it. A
// received EDHOC error message ends the handshake and is answered with an
// empty 4.00, as an error message is never answered with one (RFC 9528,
// Section 6). When the OSCORE context of a session completed without
// message_4 cannot be added, the Initiator already has the session, so the
// 5.00 carries no error message either.
func (r *Responder) Handler(processor *oscore.Processor) mux.Handler {
	if processor == nil {
		panic("edhoc: Responder.Handler needs a processor")
	}
	return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
		peer := remoteAddr(w)
		code, payload, err := r.serve(req, processor, peer)
		r.debugf("edhoc responder: request from %q token=%x answered %v with %d bytes, error message=%v: %v",
			peer, req.Token(), code, len(payload), isErrorMessage(payload), err)
		if err != nil && r.cfg.Errors != nil {
			r.cfg.Errors(err)
		}
		var opts []message.Option
		if code == codes.ServiceUnavailable {
			// All handshakes are busy: the client may try again once one
			// ended (RFC 7252, Section 5.9.3.4).
			opts = append(opts, message.Option{ID: message.MaxAge, Value: []byte{busyRetryAfter}})
		}
		if len(payload) == 0 {
			err = w.SetResponse(code, 0, nil, opts...)
		} else {
			err = w.SetResponse(code, message.AppEDHOCCBORSeq, bytes.NewReader(payload), opts...)
		}
		if err != nil && r.cfg.Errors != nil {
			r.cfg.Errors(fmt.Errorf("edhoc: set the response: %w", err))
		}
	})
}

func (r *Responder) debugf(format string, args ...any) {
	if r.cfg.Debug != nil {
		r.cfg.Debug(format, args...)
	}
}

// remoteAddr returns the address of the peer that sent the request, or ""
// if it is not known.
func remoteAddr(w mux.ResponseWriter) string {
	conn := w.Conn()
	if conn == nil {
		return ""
	}
	if addr := conn.RemoteAddr(); addr != nil {
		return addr.String()
	}
	return ""
}

// serve processes an EDHOC request from the peer at address peer and
// returns the response code and payload, and the error that failed the
// handshake, if any.
func (r *Responder) serve(req *mux.Message, processor *oscore.Processor, peer string) (codes.Code, []byte, error) {
	if req.Code() != codes.POST {
		return codes.MethodNotAllowed, nil, nil
	}
	if format, err := req.ContentFormat(); err == nil && format != message.AppCIDEDHOCCBORSeq {
		return codes.UnsupportedMediaType, nil, nil
	}
	if size, err := req.BodySize(); err == nil && size > MaxMessageSize {
		return codes.RequestEntityTooLarge, nil, fmt.Errorf("edhoc: request of %d bytes is larger than MaxMessageSize", size)
	}
	body, err := req.ReadBody()
	if err != nil {
		return codes.BadRequest, errorMessage(nil, ""), fmt.Errorf("edhoc: read the request: %w", err)
	}
	if len(body) > MaxMessageSize {
		return codes.RequestEntityTooLarge, nil, fmt.Errorf("edhoc: request of %d bytes is larger than MaxMessageSize", len(body))
	}
	ctx, cancel := context.WithTimeout(req.Context(), r.cfg.HandshakeTimeout)
	defer cancel()
	if len(body) > 0 && body[0] == cborTrue {
		return r.message1(ctx, processor, body[1:])
	}
	d := cbor.NewDecoder(body)
	connID, err := d.ID()
	if err != nil {
		return codes.BadRequest, errorMessage(nil, "malformed C_R"), fmt.Errorf("edhoc: malformed C_R: %w", err)
	}
	return r.message3(ctx, processor, connID, d.Rest(), peer)
}

// message1 processes message_1 and returns message_2.
func (r *Responder) message1(ctx context.Context, processor *oscore.Processor, msg []byte) (codes.Code, []byte, error) {
	// Refuse before the Diffie-Hellman computations when no handshake can
	// be stored; store checks again.
	if r.full() {
		// Transport back-off, not an EDHOC error: an error message would end
		// the Initiator's session (RFC 9528, Appendix A.2.3).
		return codes.ServiceUnavailable, nil, errTooManyHandshakes
	}
	handshake, err := edhoc.NewResponder(r.cfg.Config)
	if err != nil {
		return codes.InternalServerError, errorMessage(nil, ""), err
	}
	info, err := handshake.ReadMessage1(ctx, msg)
	if err != nil {
		handshake.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			// GetConfig failed after HandshakeTimeout, such as by returning
			// ctx.Err(): a timeout, not a bad message_1.
			return codes.InternalServerError, errorMessage(nil, ""), fmt.Errorf("edhoc: message_1: %w", errors.Join(ctxErr, err))
		}
		return codes.BadRequest, errorMessage(err, ""), err
	}
	r.debugf("edhoc responder: message_1 method=%v suite=%v C_I=%x", info.Method, info.Suite, info.PeerConnID)
	if err = ctx.Err(); err != nil {
		// GetConfig returned after HandshakeTimeout.
		handshake.Close()
		return codes.InternalServerError, errorMessage(nil, ""), fmt.Errorf("edhoc: message_1: %w", err)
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
	// A message_2 written after HandshakeTimeout, by a slow signer, is not
	// stored either: the Initiator has given up on it.
	if err = ctx.Err(); err != nil {
		handshake.Close()
		return codes.InternalServerError, errorMessage(nil, ""), fmt.Errorf("edhoc: message_1: %w", err)
	}
	r.debugf("edhoc responder: message_2 written with C_R=%x for C_I=%x", connID, info.PeerConnID)
	if err = r.store(connID, handshake); err != nil {
		handshake.Close()
		if errors.Is(err, errTooManyHandshakes) {
			return codes.ServiceUnavailable, nil, err
		}
		return codes.InternalServerError, errorMessage(nil, ""), err
	}
	return codes.Changed, msg2, nil
}

// freeConnID returns a C_R that differs from C_I, from the C_R of every
// pending handshake, of every session that may still get an error message
// for its message_4, and from the Recipient ID of every context of
// processor.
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
		used := r.usedLocked(connID)
		r.mu.Unlock()
		if !used {
			return connID, nil
		}
	}
	return nil, errors.New("edhoc: no free connection identifier")
}

// usedLocked reports whether connID is the C_R of a pending handshake, of
// a session that may still get an error message for its message_4, or of a
// handshake or session that ended within ConnIDQuarantine. An error message
// or a combined request for those must not reach a new one with the same C_R.
func (r *Responder) usedLocked(connID []byte) bool {
	_, pending := r.pending[string(connID)]
	_, sent := r.sentMessage4[string(connID)]
	_, quarantined := r.quarantined[string(connID)]
	return pending || sent || quarantined
}

// quarantineLocked keeps connID, the C_R of a handshake or session that
// ended at ended, from being handed out again until ConnIDQuarantine after
// that. At quarantinedPerHandshake × MaxHandshakes C_R it drops the one
// whose quarantine ends first.
func (r *Responder) quarantineLocked(connID string, ended, now time.Time) {
	quarantine := r.cfg.ConnIDQuarantine
	if quarantine == 0 {
		quarantine = DefaultConnIDQuarantine
	}
	until := ended.Add(quarantine)
	if quarantine < 0 || !now.Before(until) {
		return
	}
	// A running quarantine is never shortened.
	if prev, ok := r.quarantined[connID]; ok && !until.After(prev) {
		return
	}
	// len/quarantinedPerHandshake >= MaxHandshakes is len >= the product,
	// which a large MaxHandshakes could overflow.
	if _, ok := r.quarantined[connID]; !ok && len(r.quarantined)/quarantinedPerHandshake >= r.cfg.MaxHandshakes {
		// Of the kept C_R and connID, the one whose quarantine ends first
		// is not kept.
		firstID, ok := r.popQuarantineLocked(func(first time.Time) bool { return !until.Before(first) })
		if !ok {
			r.debugf("edhoc responder: C_R=%x not quarantined, its quarantine ends first", connID)
			return
		}
		r.debugf("edhoc responder: C_R=%x released early for C_R=%x", firstID, connID)
	}
	r.quarantined[connID] = until
	heap.Push(&r.quarantineEnds, quarantineEnd{id: connID, until: until})
}

// popQuarantineLocked releases the quarantined C_R whose quarantine ends
// first, if ends reports true for when it ends, and returns it. It drops
// the stale entries of quarantineEnds it passes.
func (r *Responder) popQuarantineLocked(ends func(until time.Time) bool) (string, bool) {
	for r.quarantineEnds.Len() > 0 {
		first := r.quarantineEnds[0]
		if until, ok := r.quarantined[first.id]; !ok || !until.Equal(first.until) {
			heap.Pop(&r.quarantineEnds)
			continue
		}
		if !ends(first.until) {
			return "", false
		}
		heap.Pop(&r.quarantineEnds)
		delete(r.quarantined, first.id)
		return first.id, true
	}
	return "", false
}

// full reports whether MaxHandshakes handshakes are processing message_3,
// so that no new one can be stored.
func (r *Responder) full() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropExpiredLocked(r.now())
	if len(r.pending) < r.cfg.MaxHandshakes {
		return false
	}
	for _, p := range r.pending {
		if !p.inUse {
			return false
		}
	}
	return true
}

// store adds a handshake waiting for message_3, replacing the oldest at
// MaxHandshakes. It fails if connID was taken in the meantime, or if all
// MaxHandshakes handshakes are processing their message_3.
func (r *Responder) store(connID []byte, handshake *edhoc.Responder) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.dropExpiredLocked(now)
	if r.usedLocked(connID) {
		return errConnIDTaken
	}
	if len(r.pending) >= r.cfg.MaxHandshakes {
		var oldestID string
		var oldest *pendingHandshake
		for id, p := range r.pending {
			if !p.inUse && (oldest == nil || p.expires.Before(oldest.expires)) {
				oldestID, oldest = id, p
			}
		}
		if oldest == nil {
			r.debugf("edhoc responder: all %d handshakes busy, C_R=%x refused", r.cfg.MaxHandshakes, connID)
			return errTooManyHandshakes
		}
		r.debugf("edhoc responder: handshake with C_R=%x evicted for C_R=%x", oldestID, connID)
		oldest.responder.Close()
		delete(r.pending, oldestID)
		r.quarantineLocked(oldestID, now, now)
	}
	r.pending[string(connID)] = &pendingHandshake{responder: handshake, expires: now.Add(r.cfg.HandshakeTimeout)}
	return nil
}

// dropExpiredLocked erases and removes the handshakes past their timeout,
// other than those in use, forgets the sessions that sent message_4
// longer than HandshakeTimeout ago, quarantining their C_R, and ends the
// quarantines that are over.
func (r *Responder) dropExpiredLocked(now time.Time) {
	for {
		if _, ok := r.popQuarantineLocked(func(until time.Time) bool { return !now.Before(until) }); !ok {
			break
		}
	}
	for id, sent := range r.sentMessage4 {
		if !now.Before(sent.expires) {
			delete(r.sentMessage4, id)
			r.quarantineLocked(id, sent.expires, now)
		}
	}
	for id, p := range r.pending {
		if !p.inUse && !now.Before(p.expires) {
			r.debugf("edhoc responder: handshake with C_R=%x expired", id)
			p.responder.Close()
			delete(r.pending, id)
			r.quarantineLocked(id, p.expires, now)
		}
	}
}

// take marks the pending handshake with C_R connID in use by message_3 from
// the peer at address peer, and returns it, or nil if there is none, it has
// expired or it is in use. It also drops the other expired ones. The caller
// calls release once the session's context is added or the handshake has
// failed.
func (r *Responder) take(connID []byte, peer string) *edhoc.Responder {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropExpiredLocked(r.now())
	p, ok := r.pending[string(connID)]
	if !ok || p.inUse {
		return nil
	}
	p.inUse = true
	p.peer = peer
	return p.responder
}

// release closes and removes the handshake take returned, and quarantines
// its C_R.
func (r *Responder) release(connID []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.pending[string(connID)]; ok && p.inUse {
		p.responder.Close()
		delete(r.pending, string(connID))
		now := r.now()
		r.quarantineLocked(string(connID), now, now)
	}
}

// noHandshake answers msg, from the peer at address peer, for C_R connID
// that has no pending handshake. An error message from the peer that sent
// message_3, after message_4, removes the session's context: message_4
// failed, so the session ends on this side too (RFC 9528, Section 5.5.3).
// Only a well-formed error message with an error code does: ERR_CODE 0 is
// not one (RFC 9528, Section 6). No error message answers an error message.
func (r *Responder) noHandshake(processor *oscore.Processor, connID, msg []byte, peer string) (codes.Code, []byte, error) {
	if !isErrorMessage(msg) {
		return codes.BadRequest, errorMessage(nil, "unknown C_R"), errUnknownConnID
	}
	peerErr, err := edhoc.ParseErrorMessage(msg)
	if err != nil {
		return codes.BadRequest, nil, err
	}
	if peerErr.Code == 0 {
		return codes.BadRequest, nil, errors.New("edhoc: error message with ERR_CODE 0, which is not an error")
	}
	added, outcome := r.takeErrorMessage(connID, peer, peerErr)
	switch outcome {
	case errorMessageNoted:
		// message3 ends the session once it is complete; the error is
		// reported there.
		return codes.BadRequest, nil, nil
	case errorMessageUnmatched:
		return codes.BadRequest, nil, errUnknownConnID
	}
	// Only the context the session added is removed, not one that the
	// application has added with the same Recipient ID since.
	if err := processor.RemoveContextInstance(added); err != nil && !errors.Is(err, oscore.ErrNoSecurityContext) {
		return codes.BadRequest, nil, err
	}
	return codes.BadRequest, nil, &Message4Error{ConnID: bytes.Clone(connID), Peer: peerErr}
}

// message3 processes message_3 of the handshake with C_R connID, adds the
// session's OSCORE context and returns message_4, or nil.
func (r *Responder) message3(ctx context.Context, processor *oscore.Processor, connID, msg []byte, peer string) (codes.Code, []byte, error) {
	// An error message in place of message_3, or for message_4, ends the
	// handshake and is not answered with one (RFC 9528, Section 6).
	received := isErrorMessage(msg)
	handshake := r.take(connID, peer)
	if handshake == nil {
		r.debugf("edhoc responder: no handshake for C_R=%x from %q, error message=%v", connID, peer, received)
		return r.noHandshake(processor, connID, msg, peer)
	}
	defer r.release(connID)
	code, msg4, added, err := r.complete(ctx, processor, handshake, msg, r.cfg.Message4)
	r.debugf("edhoc responder: message_3 for C_R=%x from %q, error message=%v: %v", connID, peer, received, err)
	if err == nil && r.cfg.Message4 {
		if peerErr := r.storeSentMessage4(connID, peer, added); peerErr != nil {
			// The Initiator gave up on message_3 while it was processed
			// and sent an error message: message_4 is not read.
			message4Err := &Message4Error{ConnID: bytes.Clone(connID), Peer: peerErr}
			if removeErr := processor.RemoveContextInstance(added); removeErr != nil && !errors.Is(removeErr, oscore.ErrNoSecurityContext) {
				return codes.InternalServerError, nil, errors.Join(message4Err, fmt.Errorf("edhoc: remove the session's context: %w", removeErr))
			}
			return codes.BadRequest, nil, message4Err
		}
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
		if ctx.Err() != nil {
			// After HandshakeTimeout the error is the Responder's, not
			// one in message_3, whatever the callback returned.
			return code, errorMessage(nil, ""), err
		}
		return code, errorMessage(err, ""), err
	}
	return codes.Changed, msg4, nil
}

// A Message4Error is passed to ResponderConfig.Errors when the Initiator
// answers message_4 with an error message (RFC 9528, Section 5.5.3): the
// session has ended, and the Responder has removed the OSCORE context it
// added for it. It unwraps to the *edhoc.PeerError, so errors.As finds that
// too; check for a *Message4Error first to tell a session that was
// established and then ended from a handshake that failed.
type Message4Error struct {
	// ConnID is C_R, the Recipient ID of the removed context.
	ConnID []byte
	// Peer is the error message the Initiator sent.
	Peer *edhoc.PeerError
}

func (e *Message4Error) Error() string {
	return "edhoc: the Initiator rejected message_4: " + e.Peer.Error()
}

func (e *Message4Error) Unwrap() error { return e.Peer }

// storeSentMessage4 records that the session with C_R connID, which added
// context, sends message_4 to the peer at address peer. At MaxHandshakes
// records the oldest is dropped. If an error message for the session has
// arrived while its message_3 was processed (takeErrorMessage), it
// records nothing and returns that error message instead. Both are decided
// under one lock, so that an error message is either noted on the
// handshake or finds the record.
func (r *Responder) storeSentMessage4(connID []byte, peer string, context *oscore.Context) *edhoc.PeerError {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.pending[string(connID)]; ok && p.peerErr != nil {
		return p.peerErr
	}
	now := r.now()
	r.dropExpiredLocked(now)
	if len(r.sentMessage4) >= r.cfg.MaxHandshakes {
		var oldestID string
		var oldest time.Time
		found := false
		for id, sent := range r.sentMessage4 {
			if !found || sent.expires.Before(oldest) {
				oldestID, oldest, found = id, sent.expires, true
			}
		}
		r.debugf("edhoc responder: session with C_R=%x no longer waits for an error message, for C_R=%x", oldestID, connID)
		delete(r.sentMessage4, oldestID)
		r.quarantineLocked(oldestID, now, now)
	}
	r.sentMessage4[string(connID)] = sentMessage4{expires: now.Add(r.cfg.HandshakeTimeout), peer: peer, context: context}
	return nil
}

// errorMessageOutcome is what an error message for C_R that has no
// pending handshake to take ends.
type errorMessageOutcome int

const (
	// errorMessageUnmatched: neither a session that sent message_4 nor a
	// handshake processing message_3 from the same peer.
	errorMessageUnmatched errorMessageOutcome = iota
	// errorMessageEndsSession: the session sent message_4 to the peer; it
	// is forgotten and its context is to be removed.
	errorMessageEndsSession
	// errorMessageNoted: the handshake is processing message_3 from the
	// peer; the session ends once it is complete (see storeSentMessage4).
	errorMessageNoted
)

// takeErrorMessage matches peerErr, an error message from the peer at
// address peer for C_R connID, under one lock: to a session that sent
// message_4 to the peer within HandshakeTimeout, which it forgets and whose
// context it returns, or else, with message_4, to the handshake whose
// message_3 from the peer is being processed, on which it notes peerErr.
// Together with storeSentMessage4, which also decides under the lock, an
// error message is never lost between the two.
func (r *Responder) takeErrorMessage(connID []byte, peer string, peerErr *edhoc.PeerError) (*oscore.Context, errorMessageOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropExpiredLocked(r.now())
	sent, ok := r.sentMessage4[string(connID)]
	if ok && sent.peer == peer {
		delete(r.sentMessage4, string(connID))
		now := r.now()
		r.quarantineLocked(string(connID), now, now)
		return sent.context, errorMessageEndsSession
	}
	if p, found := r.pending[string(connID)]; r.cfg.Message4 && found && p.inUse && p.peer == peer {
		r.debugf("edhoc responder: error message for C_R=%x from %q while its message_3 is processed", connID, peer)
		p.peerErr = peerErr
		return nil, errorMessageNoted
	}
	r.debugf("edhoc responder: error message for message_4 with C_R=%x from %q ignored: recorded=%v peer=%q", connID, peer, ok, sent.peer)
	return nil, errorMessageUnmatched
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
) (codes.Code, []byte, *oscore.Context, error) {
	if _, err := handshake.ReadMessage3(ctx, msg); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// PeerCredential failed after HandshakeTimeout, such as by
			// returning ctx.Err(): a timeout, not a bad message_3.
			return codes.InternalServerError, nil, nil, fmt.Errorf("edhoc: message_3: %w", errors.Join(ctxErr, err))
		}
		return codes.BadRequest, nil, nil, err
	}
	// A PeerCredential that returned after HandshakeTimeout completes no
	// session.
	if err := ctx.Err(); err != nil {
		return codes.InternalServerError, nil, nil, fmt.Errorf("edhoc: message_3: %w", err)
	}
	var msg4 []byte
	if message4 {
		var err error
		if msg4, err = handshake.WriteMessage4(); err != nil {
			return codes.InternalServerError, nil, nil, err
		}
	}
	session, err := handshake.Session()
	if err != nil {
		return codes.InternalServerError, nil, nil, err
	}
	added, err := addSessionContext(ctx, processor, session, nil, r.cfg.Established)
	if err != nil {
		return codes.InternalServerError, nil, nil, &contextNotAddedError{err: err}
	}
	return codes.Changed, msg4, added, nil
}

// IncomingRequestHook is an oscore.IncomingRequestHook for message_3
// combined with an OSCORE request (RFC 9668). It finds the handshake by the
// request's KID, which is C_R, processes message_3 from the start of the
// payload, adds the session's OSCORE context to processor and returns the
// request without message_3 and the EDHOC option. Requests without the
// EDHOC option are returned unchanged. PeerCredential is called with a
// context that ends after HandshakeTimeout. A request whose OSCORE option
// has no KID, or has a kid context, which a context from EDHOC does not have,
// is rejected.
//
// The hook runs where the transport processes OSCORE: for UDP, on the
// server's loop that reads every peer's datagrams. Config.PeerCredential and
// Established must then return quickly, as the server reads nothing else
// while they run. It also runs before a RequestMonitor sees the request:
// a monitor that refuses the request cannot undo the session, its context
// or Established, so a server that admits sessions in a monitor must decide
// in Config.GetConfig or Config.PeerCredential instead, or not install the
// hook. With UDP Outer Blockwise, the monitor sees each protected outer
// block before reassembly, and not the reassembled request, which reaches
// the hook without the monitor.
//
// When the EDHOC part fails, the returned error carries an EDHOC error
// message (oscore.WithErrorResponse), which the transport sends in a 4.00
// (Bad Request), or 5.00 (Internal Server Error) response (RFC 9668, Section
// 3.3.1); internal failures also wrap oscore.ErrInternalProcessing. When
// message_3 was processed and only the OSCORE context could not be added, the
// session is complete for the Initiator (RFC 9528, Section 5.1): the error
// wraps oscore.ErrInternalProcessing and carries a 5.00 response without an
// error message.
func (r *Responder) IncomingRequestHook(processor *oscore.Processor, request message.Message) (message.Message, error) {
	if !request.Options.HasOption(message.EDHOC) {
		return request, nil
	}
	value, err := request.Options.GetBytes(message.OSCORE)
	if err != nil {
		return message.Message{}, hookError(fmt.Errorf("edhoc: combined request without an OSCORE option: %w", err))
	}
	option, err := oscore.UnmarshalOption(value)
	if err != nil {
		return message.Message{}, hookError(err)
	}
	if isErrorMessage(request.Payload) {
		return message.Message{}, r.endOnErrorMessage(option, request.Payload)
	}
	if !option.SenderIDSet {
		return message.Message{}, hookError(errors.New("edhoc: combined request without a KID"))
	}
	if option.IDContextSet {
		return message.Message{}, hookError(errors.New("edhoc: combined request with a kid context"))
	}
	if r.cfg.Message4 {
		// The session cannot complete without message_4, so it ends here
		// (RFC 9668, Section 3.3.1).
		if r.take(option.SenderID, "") == nil {
			return message.Message{}, hookError(errMessage4Combined)
		}
		r.release(option.SenderID)
		return message.Message{}, endedHookError(codes.BadRequest, errMessage4Combined)
	}
	d := cbor.NewDecoder(request.Payload)
	msg3, err := d.Raw()
	if err != nil || d.Done() {
		return message.Message{}, hookError(errMalformedCombinedPayload)
	}
	handshake := r.take(option.SenderID, "")
	if handshake == nil {
		return message.Message{}, hookError(errUnknownConnID)
	}
	defer r.release(option.SenderID)
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.HandshakeTimeout)
	defer cancel()
	code, _, _, err := r.complete(ctx, processor, handshake, msg3, false)
	r.debugf("edhoc responder: combined request with C_R=%x token=%x: %v %v", option.SenderID, request.Token, code, err)
	if err != nil {
		return message.Message{}, endedHookError(code, err)
	}
	request.Options = request.Options.Remove(message.EDHOC)
	request.Payload = d.Rest()
	return request, nil
}

// combinedErrorMessage returns the EDHOC error message for err, which
// failed a combined request: ERR_CODE 1, with the diagnostic of err if it
// already has that code, or nil if err is an error message from the peer.
func combinedErrorMessage(err error) []byte {
	var peerErr *edhoc.PeerError
	if errors.As(err, &peerErr) {
		return nil
	}
	info := ""
	var e *edhoc.Error
	if errors.As(err, &e) && e.Code == edhoc.ErrCodeUnspecified {
		info = e.Info
	}
	return errorMessage(nil, info)
}

// errCombinedErrorMessage is a combined request that carries an EDHOC error
// message in place of message_3.
var errCombinedErrorMessage = errors.New("edhoc: combined request with an error message in place of message_3")

// endOnErrorMessage handles a combined request whose payload has an
// error message in place of message_3. It is not answered with one (RFC
// 9528, Section 6), also in a request that is malformed otherwise. It ends
// the handshake only in a combined request that would reach the handshake
// with message_3, so a malformed request or one with a kid context cannot
// end it. When it ends one, a copy of the request must not end a later
// handshake that reuses its C_R, so the error is retained
// (oscore.ErrCombinedRequestFailed).
func (r *Responder) endOnErrorMessage(option oscore.OptionValue, payload []byte) error {
	if option.SenderIDSet && !option.IDContextSet && hasOSCOREPart(payload) &&
		r.take(option.SenderID, "") != nil {
		r.release(option.SenderID)
		return fmt.Errorf("%w: %w", oscore.ErrCombinedRequestFailed, errCombinedErrorMessage)
	}
	return errCombinedErrorMessage
}

// errMalformedCombinedPayload is a combined request whose payload is not
// message_3 followed by the OSCORE ciphertext.
var errMalformedCombinedPayload = errors.New("edhoc: malformed combined request payload")

// hasOSCOREPart reports whether the payload of a combined request has a
// first CBOR item, in place of message_3, followed by more bytes, the OSCORE
// ciphertext. Like the malformed-payload check of IncomingRequestHook, it
// tells only whether the request would reach the handshake: for an error
// message, the rest may be its ERR_INFO.
func hasOSCOREPart(payload []byte) bool {
	d := cbor.NewDecoder(payload)
	_, err := d.Raw()
	return err == nil && !d.Done()
}

// errMessage4Combined is a combined request to a Responder that sends
// message_4.
var errMessage4Combined = errors.New("edhoc: combined request to a Responder that sends message_4")

// hookError returns err carrying the EDHOC error message response with
// 4.00 (Bad Request) for a combined request that changed no state, such as
// by naming no pending handshake: a retransmission gets the same answer from
// the hook again, so the response is not kept for it
// (oscore.ErrorResponse.Retain).
func hookError(err error) error {
	return hookErrorResponse(codes.BadRequest, err, false)
}

// endedHookError is hookError with code for a combined request that ended
// its handshake: a retransmission would find none, so the response is kept
// for it (oscore.ErrorResponse.Retain).
func endedHookError(code codes.Code, err error) error {
	return hookErrorResponse(code, err, true)
}

// hookErrorResponse returns err carrying the EDHOC error message response
// with code, wrapping oscore.ErrInternalProcessing for a 5.00 code. The error
// message has ERR_CODE 1 whatever err carries (RFC 9668, Section 3.3.1).
// When message_3 was an error message, which is never answered with one
// (RFC 9528, Section 6), err carries no response. When message_3 was
// processed and only the OSCORE context could not be added, the session is
// complete for the Initiator (RFC 9528, Section 5.1), so no error message
// follows, as for message_3 without message_4 in a request of its own: err
// carries a response with code and no payload. Without one, a retransmission
// of the request would find no handshake and get an error message.
func hookErrorResponse(code codes.Code, err error, retain bool) error {
	if code == codes.InternalServerError {
		err = fmt.Errorf("%w: %w", oscore.ErrInternalProcessing, err)
	}
	var notAdded *contextNotAddedError
	if errors.As(err, &notAdded) {
		return oscore.WithErrorResponse(err, oscore.ErrorResponse{Code: code, Retain: retain})
	}
	payload := combinedErrorMessage(err)
	if payload == nil {
		return err
	}
	return oscore.WithErrorResponse(err, oscore.ErrorResponse{
		Code:          code,
		ContentFormat: message.AppEDHOCCBORSeq,
		Payload:       payload,
		Retain:        retain,
	})
}
