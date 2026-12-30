// Package protectedtokens remembers the tokens of OSCORE-protected requests
// whose responses an endpoint may still send outside the handler's own
// response, so that such a response is protected, or refused, rather than
// sent in plaintext.
package protectedtokens

import (
	"container/list"
	"sync"
	"time"
)

// State is what an endpoint may still send for a token.
type State int

const (
	// Unknown: no request is remembered for the token.
	Unknown State = iota
	// Pending: the handler of a protected request has not answered it, so a
	// separate response (RFC 7252 section 5.2.2) may follow. It is protected
	// with the binding of the request.
	// The record also tells whether a protected observation with the token
	// ended before (see EndObservation).
	Pending
	// PlaintextPending: the handler of a plaintext request has not answered
	// it. A separate response to it is sent as it is.
	PlaintextPending
	// Answered: a protected request was answered, or a protected and a
	// plaintext request with the token waited for a separate response at
	// once. A response sent afterwards is refused, not sent in plaintext or
	// protected for the wrong request.
	Answered
	// Ended: a protected observation ended: it was deregistered, canceled or
	// sent its final notification. A notification sent afterwards is
	// refused, not sent in plaintext.
	Ended
)

// Refused reports whether a response with a token in state s is refused.
func (s State) Refused() bool {
	return s == Answered || s == Ended
}

type entry[B any] struct {
	token   string
	state   State
	binding B
	expires time.Time
	// version tells this record from an earlier or later one of the token
	// in the same state (see Snapshot).
	version uint64
	// observationEnded tells of a Pending record that a protected observation
	// with the token ended, before the request came or while it waited.
	observationEnded bool
}

// entryOf returns the entry that el holds; every element of the order list
// holds one.
func entryOf[B any](el *list.Element) *entry[B] {
	e, _ := el.Value.(*entry[B])
	return e
}

// Records holds at most a bounded number of tokens of each state, each for a
// bounded time, so that the records of one state cannot push out those of
// another, such as answered requests the requests that still wait for a
// separate response or the observations that ended. When the records of a
// state are full, the oldest of them is dropped. It is not safe for concurrent
// use.
type Records[B any] struct {
	maxEntries int
	lifetime   time.Duration
	entries    map[string]*list.Element
	// orders holds the records of each state in the order they were set,
	// which is the order they expire in.
	orders map[State]*list.List
	// version is that of the record set last.
	version uint64
}

// New returns Records that hold at most maxEntries tokens of each state, each
// for lifetime.
func New[B any](maxEntries int, lifetime time.Duration) *Records[B] {
	return &Records[B]{
		maxEntries: max(maxEntries, 1),
		lifetime:   lifetime,
		entries:    make(map[string]*list.Element),
		orders: map[State]*list.List{
			Pending: list.New(), PlaintextPending: list.New(), Answered: list.New(), Ended: list.New(),
		},
	}
}

func (r *Records[B]) set(token string, state State, binding B, now time.Time) {
	r.setEntry(&entry[B]{token: token, state: state, binding: binding, expires: now.Add(r.lifetime)})
}

// setEntry sets e, whose version it assigns, as the record of its token.
func (r *Records[B]) setEntry(e *entry[B]) {
	token, state, expires := e.token, e.state, e.expires
	r.Remove(token)
	order := r.orders[state]
	for order.Len() >= r.maxEntries {
		r.Remove(entryOf[B](order.Front()).token)
	}
	r.version++
	e.version = r.version
	// Keep the order that of expiry also for a restored record, which may
	// expire before the records set after it.
	at := order.Back()
	for at != nil && entryOf[B](at).expires.After(expires) {
		at = at.Prev()
	}
	if at == nil {
		r.entries[token] = order.PushFront(e)
		return
	}
	r.entries[token] = order.InsertAfter(e, at)
}

// SetPending remembers that a separate response to the protected request
// with token may follow, to be protected with binding. That an observation with
// the token ended stays remembered.
func (r *Records[B]) SetPending(token string, binding B, now time.Time) {
	r.setPending(token, binding, r.observationEnded(token, now), now)
}

func (r *Records[B]) setPending(token string, binding B, observationEnded bool, now time.Time) {
	r.setEntry(&entry[B]{
		token: token, state: Pending, binding: binding, expires: now.Add(r.lifetime), observationEnded: observationEnded,
	})
}

// observationEnded reports whether the record of token tells that a protected
// observation with it ended.
func (r *Records[B]) observationEnded(token string, now time.Time) bool {
	if state, _ := r.Get(token, now); state == Unknown {
		return false
	}
	e := entryOf[B](r.entries[token])
	return e.state == Ended || e.observationEnded
}

// SetPlaintextPending remembers that a separate response to the plaintext
// request with token may follow.
func (r *Records[B]) SetPlaintextPending(token string, now time.Time) {
	var zero B
	r.set(token, PlaintextPending, zero, now)
}

// SetAnswered remembers that the protected request with token was answered,
// with binding telling which request that was. When an observation with the
// token ended before, it is Ended instead: a late notification may still
// come, so other answered requests must not push the record out.
func (r *Records[B]) SetAnswered(token string, binding B, now time.Time) {
	state := Answered
	if r.observationEnded(token, now) {
		state = Ended
	}
	r.set(token, state, binding, now)
}

// SetEnded remembers that the protected observation with token ended, with
// binding telling which request ended it.
func (r *Records[B]) SetEnded(token string, binding B, now time.Time) {
	r.set(token, Ended, binding, now)
}

// EndObservation remembers that the protected observation with token ended. A
// request that waits for its answer, such as one that registers again, keeps
// its record, which then tells it for a lifetime from now, and is Ended once
// the request is answered without a new observation. Otherwise it is SetEnded
// with binding.
func (r *Records[B]) EndObservation(token string, binding B, now time.Time) {
	if state, pending := r.Get(token, now); state == Pending {
		r.setPending(token, pending, true, now)
		return
	}
	r.SetEnded(token, binding, now)
}

// Update changes the binding of the record of token, if any, with update. The
// record keeps its state, expiry and place, but is no longer the one of an
// earlier Snapshot.
func (r *Records[B]) Update(token string, update func(binding *B)) {
	if el, ok := r.entries[token]; ok {
		e := entryOf[B](el)
		update(&e.binding)
		r.version++
		e.version = r.version
	}
}

// Get returns the state of token and its binding, the zero value when it is
// Unknown or PlaintextPending.
func (r *Records[B]) Get(token string, now time.Time) (State, B) {
	var zero B
	el, ok := r.entries[token]
	if !ok {
		return Unknown, zero
	}
	e := entryOf[B](el)
	if !now.Before(e.expires) {
		r.Remove(token)
		return Unknown, zero
	}
	return e.state, e.binding
}

// Snapshot is the record of a token at one moment, as Snapshot returns it.
type Snapshot[B any] struct {
	held  bool
	entry entry[B]
}

// Snapshot returns the record of token, to be compared by Unchanged or put
// back by Restore.
func (r *Records[B]) Snapshot(token string, now time.Time) Snapshot[B] {
	if state, _ := r.Get(token, now); state == Unknown {
		return Snapshot[B]{}
	}
	return Snapshot[B]{held: true, entry: *entryOf[B](r.entries[token])}
}

// Unchanged reports whether the record of token is still the one snapshot
// was taken of: no record has been set, removed or expired since. When there
// was none, it cannot tell whether one was set and is gone again.
func (r *Records[B]) Unchanged(token string, snapshot Snapshot[B], now time.Time) bool {
	current := r.Snapshot(token, now)
	return current.held == snapshot.held && current.entry.version == snapshot.entry.version
}

// Restore puts back snapshot as the record of token, with the expiry it had,
// and reports whether it did. A record that was not held is forgotten. A
// record that has expired meanwhile, or whose place other tokens have taken,
// is not put back: the record of token is left as it is.
func (r *Records[B]) Restore(token string, snapshot Snapshot[B], now time.Time) bool {
	if !snapshot.held {
		r.Remove(token)
		return true
	}
	r.Expire(now)
	order := r.orders[snapshot.entry.state]
	full := order.Len() >= r.maxEntries
	if el, ok := r.entries[token]; ok && entryOf[B](el).state == snapshot.entry.state {
		// It takes the place of the record that token has.
		full = false
	}
	if full || !now.Before(snapshot.entry.expires) {
		return false
	}
	restored := snapshot.entry
	restored.token = token
	r.setEntry(&restored)
	return true
}

// markObservationEnded marks the record of token, if it is Pending, as one after
// an observation, without changing its expiry.
func (r *Records[B]) markObservationEnded(token string) {
	if el, ok := r.entries[token]; ok {
		e := entryOf[B](el)
		e.observationEnded = e.observationEnded || e.state == Pending
	}
}

// Exchange is the exchange of a protected request, as oscore.Exchange.
type Exchange interface {
	// ResponseNotSent releases the response last protected for it, so that
	// it may protect another one.
	ResponseNotSent()
}

// Answer calls answer, which records that a response protected for exchange
// answered the request of token or ended its observation, by changing r and
// observations. It returns the function to call when that response is then
// certainly not sent. That function puts back the record of token and its
// observation as they were before answer, and releases the response in
// exchange, so that the request may still be answered, and reports true. It
// changes nothing and reports false if:
//   - the token has changed since answer: its record was set, removed or
//     expired, or its observation changed, e.g. for a later request with it,
//     or as a notification of the observation that the response registered
//     was let through, which may reach the peer (sameObservation then tells
//     the observation from the one answer left). A response that registers an
//     observation leaves no record, so a later request with the token must
//     change that observation when it comes: its record may be gone by now;
//   - nothing would protect a later response with the token: the record of
//     the request has expired or lost its place to other tokens meanwhile,
//     or there was neither a record nor an observation of the token. The
//     record of a request that was answered already is not needed when the
//     observation is put back, which then protects such a response.
//
// In those cases the response stays answered, so that a later response with
// the token is refused, or protected for its observation, and never sent in
// plaintext. mu guards r and observations: it must be held when Answer is
// called, and the returned function locks it.
func Answer[B, O any](
	mu sync.Locker,
	r *Records[B],
	observations map[string]O,
	token string,
	exchange Exchange,
	sameObservation func(a, b O) bool,
	answer func(),
) func() bool {
	now := time.Now()
	before := r.Snapshot(token, now)
	observationBefore, observedBefore := observations[token]
	answer()
	after := r.Snapshot(token, now)
	observationAfter, observedAfter := observations[token]
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		current, observed := observations[token]
		if !after.held && !observedAfter || !before.held && !observedBefore {
			// Nothing tells whether the token has changed, or nothing is
			// there to put back.
			return false
		}
		if !r.Unchanged(token, after, now) || observed != observedAfter ||
			observed && !sameObservation(current, observationAfter) {
			return false
		}
		if !r.restoreBefore(token, before, observedBefore, now) {
			return false
		}
		exchange.ResponseNotSent()
		if observedBefore {
			observations[token] = observationBefore
			return true
		}
		delete(observations, token)
		if observedAfter {
			// The application may notify the observer all the same.
			r.markObservationEnded(token)
		}
		return true
	}
}

// restoreBefore puts back before, the record of token before its answer, and
// reports whether a response with token is then protected. It is without the
// record of a request that was answered already, if its observation is put back.
func (r *Records[B]) restoreBefore(token string, before Snapshot[B], observed bool, now time.Time) bool {
	if r.Restore(token, before, now) {
		return true
	}
	if !observed || !before.entry.state.Refused() {
		return false
	}
	r.Remove(token)
	return true
}

// Remove forgets token.
func (r *Records[B]) Remove(token string) {
	el, ok := r.entries[token]
	if !ok {
		return
	}
	r.orders[entryOf[B](el).state].Remove(el)
	delete(r.entries, token)
}

// Expire forgets the tokens whose lifetime has passed.
func (r *Records[B]) Expire(now time.Time) {
	for _, order := range r.orders {
		for el := order.Front(); el != nil; el = order.Front() {
			e := entryOf[B](el)
			if now.Before(e.expires) {
				break
			}
			order.Remove(el)
			delete(r.entries, e.token)
		}
	}
}

// Len returns the number of tokens held.
func (r *Records[B]) Len() int {
	return len(r.entries)
}
