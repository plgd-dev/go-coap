package observationidentity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"slices"
	"sync/atomic"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// Payload is the digest of the payload of a request. It is unknown until Set
// is called, as for a request whose payload has not arrived yet as a whole.
type Payload struct {
	digest atomic.Pointer[[sha256.Size]byte]
	// of is the payload that this one is the same as, if set by SharePayload.
	of atomic.Pointer[Payload]
}

// shared returns the payload that p is the same as, or p itself.
func (p *Payload) shared() *Payload {
	if p != nil {
		if of := p.of.Load(); of != nil {
			return of
		}
	}
	return p
}

// Set sets the digest of the body of r, the whole request that the application
// handles, and keeps the position of the body. The payload of a body that cannot
// be read is known to be the same as no other one. A nil p is left as it is.
func (p *Payload) Set(r *pool.Message) {
	if p == nil {
		return
	}
	digest, err := bodyDigest(r.Body())
	if err != nil {
		digest = [sha256.Size]byte{}
		_, _ = rand.Read(digest[:])
	}
	p.shared().digest.Store(&digest)
}

func bodyDigest(body io.ReadSeeker) (digest [sha256.Size]byte, err error) {
	h := sha256.New()
	if body != nil {
		position, errS := body.Seek(0, io.SeekCurrent)
		if errS != nil {
			return digest, errS
		}
		defer func() { _, _ = body.Seek(position, io.SeekStart) }()
		if _, err = body.Seek(0, io.SeekStart); err != nil {
			return digest, err
		}
		if _, err = io.Copy(h, body); err != nil {
			return digest, err
		}
	}
	h.Sum(digest[:0])
	return digest, nil
}

// Known reports whether the payload of the request is known, also when it does
// not select the resource.
func (p *Payload) Known() bool {
	return p == nil || p.shared().digest.Load() != nil
}

// IsOther reports whether p is known and has another digest than digest.
func (p *Payload) IsOther(digest [sha256.Size]byte) bool {
	if p == nil {
		return false
	}
	known := p.shared().digest.Load()
	return known != nil && *known != digest
}

// Handled tells whether the application got a request: block-wise answers some
// itself. That of a nil *Handled is not known, and taken as not. It also keeps
// whether the connection accepts the observation that the request asks for.
type Handled struct {
	done atomic.Bool
	// arrival is that of the request that the application got.
	arrival atomic.Uint64
	// observer is the arrival of the registration that MayObserve accepted
	// last, and refused tells that it refused one.
	observer atomic.Uint64
	refused  atomic.Bool
	// answer is the code with which the application answered, or nil.
	answer atomic.Pointer[codes.Code]
	// of is what this one is the same as, if set by ShareHandled.
	of atomic.Pointer[Handled]
}

// shared returns what h is the same as, or h itself.
func (h *Handled) shared() *Handled {
	if h != nil {
		if of := h.of.Load(); of != nil {
			return of
		}
	}
	return h
}

// Set records that the application gets the request with arrival. A nil h is left
// as it is.
func (h *Handled) Set(arrival uint64) {
	if h != nil {
		h = h.shared()
		h.arrival.CompareAndSwap(0, arrival)
		h.done.Store(true)
	}
}

// Done reports whether the application got the request, or another one of the
// same body (see ShareHandled).
func (h *Handled) Done() bool {
	return h != nil && h.shared().done.Load()
}

// SetAnswer records the code with which the application answered the request.
func (h *Handled) SetAnswer(code codes.Code) {
	if h != nil {
		h.shared().answer.Store(&code)
	}
}

// AnswerOr returns the code with which the application answered the request, or
// code, that of the response to send, if it did not: block-wise and the transport
// may replace the response of the application with another one.
func (h *Handled) AnswerOr(code codes.Code) codes.Code {
	if h != nil {
		if answer := h.shared().answer.Load(); answer != nil && *answer != codes.Empty {
			return *answer
		}
	}
	return code
}

// Until returns the arrival of the request that the application got, if that is
// another one of the same body which came before the one with arrival, and
// arrival otherwise. The request must be Done.
func (h *Handled) Until(arrival uint64) uint64 {
	if h == nil {
		return arrival
	}
	return min(arrival, h.shared().arrival.Load())
}

// MayObserve reports whether the connection accepts the observation that the
// request with arrival, or another one of the same body, asks for, so that all
// their responses tell the same. accept decides that once, and again when
// another request of the body registers an observation that was accepted
// before: that one may be over. MayObserve must not be called concurrently for
// one body.
func (h *Handled) MayObserve(arrival uint64, registers bool, accept func() bool) bool {
	if h == nil {
		return accept()
	}
	h = h.shared()
	if h.refused.Load() {
		return false
	}
	if observer := h.observer.Load(); observer != 0 && (!registers || observer == arrival) {
		return true
	}
	if !accept() {
		h.refused.Store(true)
		return false
	}
	h.observer.Store(arrival)
	return true
}

// same reports whether p and other are known to be equal. Neither the
// Request-Tag nor the blocks that came tell that before the whole payloads are
// known: the client may use a Request-Tag again for another body once the
// exchange is over (RFC 9175 section 3.4).
func (p *Payload) same(other *Payload) bool {
	p, other = p.shared(), other.shared()
	if p == nil || other == nil || p == other {
		return p == other
	}
	a, b := p.digest.Load(), other.digest.Load()
	return a != nil && b != nil && *a == *b
}

// NewPayload returns the payload of request, which was just received, or nil
// when the payload does not select the resource: only that of a FETCH does (RFC
// 8132 section 2). It is unknown when request may carry only a part of it.
func NewPayload(request message.Message) *Payload {
	if request.Code != codes.FETCH {
		return nil
	}
	payload := &Payload{}
	if !request.Options.HasOption(message.Block1) && !request.Options.HasOption(message.QBlock1) {
		digest := sha256.Sum256(request.Payload)
		payload.digest.Store(&digest)
	}
	return payload
}

// Request tells who asked for what: the OSCORE identity of a protected request
// and the resource that the request names.
type Request struct {
	Context *oscore.Context
	Code    codes.Code
	Options *RequestOptions
	Payload *Payload
	// Handled tells whether the application got the request, or is nil when the
	// connection does not tell.
	Handled *Handled
	// Arrival is the number of the request on its connection.
	Arrival uint64
}

// Same reports whether r and other come from one OSCORE identity and ask for
// the same: a registration then only refreshes the observation of the other
// one. Options that do not name the resource do not matter (see namesResource).
// FETCH requests are only the same once both payloads are known.
func (r Request) Same(other Request) bool {
	return r.Code == other.Code && Same(r.Context, other.Context) && r.Payload.same(other.Payload) &&
		r.Options.NameSame(other.Options)
}

// IsElectiveNoCacheKey reports whether id is an elective NoCacheKey option
// number (RFC 7252 section 5.4.6): one with (id & 0x1e) == 0x1c and a clear
// Critical bit, 0x01. Requests that match may differ in such options (RFC 9175
// section 1.1).
func IsElectiveNoCacheKey(id message.OptionID) bool {
	return id&0x1f == 0x1c
}

// maxRequests bounds how many requests a set of Requests holds: the registration
// of the current observation, which is added when a request comes, and those of
// four earlier ones.
const maxRequests = 5

// Requests is a set of requests, of which it holds a bounded number. The zero
// value is empty. Its methods return a new set and do not change the old one.
type Requests struct {
	held []Request
	// more tells that a request did not fit in held: the set then has another
	// one than any request. It stays so once the held ones are removed, as
	// nothing tells which requests did not fit.
	more bool
}

// With returns s with request. Of requests that are the same it holds the
// latest arrival.
func (s Requests) With(request Request) Requests {
	if i := slices.IndexFunc(s.held, request.Same); i >= 0 {
		if s.held[i].Arrival >= request.Arrival {
			return s
		}
		held := slices.Clone(s.held)
		held[i].Arrival = request.Arrival
		return Requests{held: held, more: s.more}
	}
	if len(s.held) >= maxRequests {
		return Requests{held: s.held, more: true}
	}
	return Requests{held: append(slices.Clip(s.held), request), more: s.more}
}

// Union returns the requests of s and other.
func (s Requests) Union(other Requests) Requests {
	for _, request := range other.held {
		s = s.With(request)
	}
	s.more = s.more || other.more
	return s
}

// WithoutUntil returns s without the requests that are the same as request and
// did not arrive after it.
func (s Requests) WithoutUntil(request Request) Requests {
	ended := func(held Request) bool { return held.Arrival <= request.Arrival && held.Same(request) }
	if !slices.ContainsFunc(s.held, ended) {
		return s
	}
	return Requests{held: slices.DeleteFunc(slices.Clone(s.held), ended), more: s.more}
}

// HasOther reports whether s has a request that is not the same as request. One
// whose payload is not known does not count: the application did not get it yet.
func (s Requests) HasOther(request Request) bool {
	return s.more || slices.ContainsFunc(s.held, func(held Request) bool {
		return held.Payload.Known() && !held.Same(request)
	})
}

type receivedRequestContextKey struct{ connctx.MessageKey }

// WithReceivedRequest returns ctx, that of a protected request that came, with
// what the connection knows of the request: Q-Block keeps it with the
// observation that the request registers.
func WithReceivedRequest(ctx context.Context, request Request) context.Context {
	return context.WithValue(ctx, receivedRequestContextKey{}, &request)
}

// ReceivedRequest returns the request that WithReceivedRequest set, or nil.
func ReceivedRequest(ctx context.Context) *Request {
	if ctx == nil {
		return nil
	}
	request, _ := ctx.Value(receivedRequestContextKey{}).(*Request)
	return request
}

// ReceivedPayload returns the payload of the request that WithReceivedRequest set
// in ctx, or nil.
func ReceivedPayload(ctx context.Context) *Payload {
	if request := ReceivedRequest(ctx); request != nil {
		return request.Payload
	}
	return nil
}

// SharePayload tells that the request that came with the context ctx has the
// given payload, also if that is only known later: Q-Block sends one body in
// several requests, of which the application gets only one.
func SharePayload(ctx context.Context, payload *Payload) {
	if shared := ReceivedPayload(ctx); shared != nil && payload != nil && shared != payload {
		shared.of.Store(payload)
	}
}

// ReceivedHandled returns the Handled of the request that WithReceivedRequest
// set in ctx, or nil.
func ReceivedHandled(ctx context.Context) *Handled {
	if request := ReceivedRequest(ctx); request != nil {
		return request.Handled
	}
	return nil
}

// ShareHandled is SharePayload for whether the application got the request.
func ShareHandled(ctx context.Context, handled *Handled) {
	if shared := ReceivedHandled(ctx); shared != nil && handled != nil && shared != handled {
		shared.of.Store(handled)
	}
}

type answeredRequestContextKey struct{ connctx.MessageKey }

// WithAnsweredRequest returns ctx, that of a response being written, with the
// request that the connection protects the response for: block-wise serves its
// later blocks only to a request for the same resource.
func WithAnsweredRequest(ctx context.Context, request Request) context.Context {
	return context.WithValue(ctx, answeredRequestContextKey{}, request)
}

// AnsweredRequest returns the request that WithAnsweredRequest set.
func AnsweredRequest(ctx context.Context) (Request, bool) {
	if ctx == nil {
		return Request{}, false
	}
	request, ok := ctx.Value(answeredRequestContextKey{}).(Request)
	return request, ok
}
