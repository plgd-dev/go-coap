// Package deregistration tells the response to an observation
// deregistration from a late notification on the same token.
//
// A deregistration repeats the registration with Observe 1, and its response
// carries no Observe option (RFC 7641 section 3.6). A response with Observe on
// the token of a deregistration in flight is therefore a late notification,
// sent before the server processed the deregistration, unless it is the
// piggybacked response to the deregistration: a notification is a Confirmable
// or Non-confirmable message (RFC 7641 section 4.5), never an acknowledgement,
// so an acknowledgement of the deregistration answers it, even from a server
// that keeps the Observe option in it. Over TCP, nothing tells such a response
// from a late notification.
package deregistration

import (
	"slices"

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
//
// Any acknowledgement is taken for a response: requests for further blocks
// of the response have message IDs of their own, and the connection matches
// an acknowledgement to its request before.
func IsLateNotification(request, response *pool.Message) bool {
	return IsRequest(request) && response.HasOption(message.Observe) &&
		response.Type() != message.Acknowledgement
}

// Tracker records the deregistrations in flight on a connection.
type Tracker struct {
	requests *coapSync.Map[uint64, []*request]
}

type request struct {
	typ       message.Type
	messageID int32
}

// answeredBy reports whether response is the piggybacked response to r: an
// acknowledgement with its message ID, or one reassembled by block-wise
// transfer, which has no message ID and whose first block block-wise transfer
// checked with IsLateNotification.
func (r *request) answeredBy(response *pool.Message) bool {
	if r.typ != message.Confirmable || response.Type() != message.Acknowledgement {
		return false
	}
	return response.MessageID() == r.messageID || !message.ValidateMID(response.MessageID())
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker {
	return &Tracker{requests: coapSync.NewMap[uint64, []*request]()}
}

func doNothing() {
	// Nothing to undo: Start recorded no request.
}

// Start records req when it is a deregistration. Call it once the type and
// message ID of req are set and before the handler of its response is
// registered, and call the returned function after that handler is removed.
// Several deregistrations with the same token are each recorded.
func (t *Tracker) Start(req *pool.Message) func() {
	if !IsRequest(req) {
		return doNothing
	}
	key := req.Token().Hash()
	r := &request{typ: req.Type(), messageID: req.MessageID()}
	t.requests.ReplaceWithFunc(key, func(requests []*request, _ bool) ([]*request, bool) {
		return append(slices.Clone(requests), r), false
	})
	return func() {
		t.requests.ReplaceWithFunc(key, func(requests []*request, _ bool) ([]*request, bool) {
			requests = slices.DeleteFunc(slices.Clone(requests), func(v *request) bool { return v == r })
			return requests, len(requests) == 0
		})
	}
}

// IsLateNotification reports whether response is a late notification on the
// token of a deregistration in flight: it carries Observe and is not the
// piggybacked response to any of them.
func (t *Tracker) IsLateNotification(response *pool.Message) bool {
	if len(response.Token()) == 0 || !response.HasOption(message.Observe) {
		return false
	}
	requests, ok := t.requests.Load(response.Token().Hash())
	return ok && !slices.ContainsFunc(requests, func(r *request) bool { return r.answeredBy(response) })
}

// LoadResponseHandler returns the handler registered in handlers for the
// token of response, and removes it when remove is set, unless response is a
// late notification. The check and the lookup are one operation under the
// lock of handlers, so a handler registered after Start is never taken by a
// late notification checked before Start.
func LoadResponseHandler[V any](t *Tracker, handlers *coapSync.Map[uint64, V], response *pool.Message, remove bool) (V, bool) {
	var handler V
	var found bool
	handlers.ReplaceWithFunc(response.Token().Hash(), func(value V, loaded bool) (V, bool) {
		if !loaded {
			return value, true
		}
		if t.IsLateNotification(response) {
			return value, false
		}
		handler, found = value, true
		return value, remove
	})
	return handler, found
}
