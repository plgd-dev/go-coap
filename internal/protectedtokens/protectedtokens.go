// Package protectedtokens remembers the tokens of OSCORE-protected requests
// whose responses an endpoint may still send outside the handler's own
// response, so that such a response is protected, or refused, rather than
// sent in plaintext.
package protectedtokens

import (
	"container/list"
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
	r.Remove(token)
	order := r.orders[state]
	for order.Len() >= r.maxEntries {
		r.Remove(entryOf[B](order.Front()).token)
	}
	r.entries[token] = order.PushBack(&entry[B]{token: token, state: state, binding: binding, expires: now.Add(r.lifetime)})
}

// SetPending remembers that a separate response to the protected request
// with token may follow, to be protected with binding.
func (r *Records[B]) SetPending(token string, binding B, now time.Time) {
	r.set(token, Pending, binding, now)
}

// SetPlaintextPending remembers that a separate response to the plaintext
// request with token may follow.
func (r *Records[B]) SetPlaintextPending(token string, now time.Time) {
	var zero B
	r.set(token, PlaintextPending, zero, now)
}

// SetAnswered remembers that the protected request with token was answered.
func (r *Records[B]) SetAnswered(token string, now time.Time) {
	var zero B
	r.set(token, Answered, zero, now)
}

// SetEnded remembers that the protected observation with token ended.
func (r *Records[B]) SetEnded(token string, now time.Time) {
	var zero B
	r.set(token, Ended, zero, now)
}

// Get returns the state of token and, when it is Pending, its binding.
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
