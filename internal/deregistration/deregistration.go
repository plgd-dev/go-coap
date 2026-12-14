// Package deregistration tells the response to an observation
// deregistration from a late notification on the same token.
//
// A deregistration repeats the registration with Observe 1, and its response
// carries no Observe option (RFC 7641 section 4.1). A response with Observe on
// the token of a deregistration in flight is therefore a late notification,
// sent before the server processed the deregistration, unless it is a
// piggybacked response: a notification is a Confirmable or Non-confirmable
// message (RFC 7641 section 4.5), never an acknowledgement. An
// acknowledgement the connection matched by message ID to a request of its
// own (pool.Message.MatchedByMessageID) answers that request, even from a
// server that keeps the Observe option in it. A response reassembled by
// block-wise transfer is matched if its first block is. A separate response,
// sent after an empty acknowledgement, and any response over TCP cannot be
// told from a late notification.
package deregistration

import (
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
)

// IsRequest reports whether req deregisters an observation.
func IsRequest(req *pool.Message) bool {
	observe, err := req.Observe()
	return err == nil && observe == 1 && len(req.Token()) > 0
}

// IsLateNotification reports whether response, received for request, is a
// late notification: request is a deregistration and response is not its
// response.
func IsLateNotification(request, response *pool.Message) bool {
	return IsRequest(request) && isNotification(response)
}

func isNotification(response *pool.Message) bool {
	return response.HasOption(message.Observe) && !response.MatchedByMessageID()
}

// Tracker records the deregistrations in flight on a connection.
type Tracker struct {
	// requests counts the deregistrations in flight by token bytes: distinct
	// tokens can share a Token.Hash.
	requests *coapSync.Map[string, int]
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker {
	return &Tracker{requests: coapSync.NewMap[string, int]()}
}

func doNothing() {
	// Nothing to undo: Start recorded no request.
}

// Start records req when it is a deregistration. Call it before the handler
// of its response is registered, and call the returned function after that
// handler is removed. Several deregistrations with the same token are each
// recorded.
func (t *Tracker) Start(req *pool.Message) func() {
	if !IsRequest(req) {
		return doNothing
	}
	key := string(req.Token())
	t.requests.ReplaceWithFunc(key, func(count int, _ bool) (int, bool) {
		return count + 1, false
	})
	return func() {
		t.requests.ReplaceWithFunc(key, func(count int, _ bool) (int, bool) {
			return count - 1, count <= 1
		})
	}
}

// IsLateNotification reports whether response is a late notification on the
// token of a deregistration in flight.
func (t *Tracker) IsLateNotification(response *pool.Message) bool {
	if len(response.Token()) == 0 || !isNotification(response) {
		return false
	}
	_, ok := t.requests.Load(string(response.Token()))
	return ok
}

// LoadResponseHandler returns the handler registered in handlers, keyed by
// token bytes, for the token of response, and removes it when remove is set,
// unless response is a late notification or answers a request of a Do that
// returned (see observationinstance.ReturnedDo). The checks and the lookup are
// one operation under the lock of handlers, so a handler registered after
// Start is never taken by a late notification checked before Start, and the
// handler of a later Do that reuses the token, registered once the earlier Do
// removed its own, is never taken by the rest of the response to the earlier
// Do: the earlier Do reports that it returned before it removes its handler.
func LoadResponseHandler[V any](t *Tracker, handlers *coapSync.Map[string, V], response *pool.Message, remove bool) (V, bool) {
	var handler V
	var found bool
	handlers.ReplaceWithFunc(string(response.Token()), func(value V, loaded bool) (V, bool) {
		if !loaded {
			return value, true
		}
		if t.IsLateNotification(response) || observationinstance.ReturnedDo(response.Context()) {
			return value, false
		}
		handler, found = value, true
		return value, remove
	})
	return handler, found
}
