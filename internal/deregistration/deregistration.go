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
//
// A client may also refresh its registration while it observes, by sending it
// again with the same token (RFC 7641 section 3.3.1). The piggybacked response
// to the refresh is matched by message ID too, but to the refresh: it does not
// answer a deregistration sent since, with or without Observe, and is handled
// as a late notification (see pool.Message.AnswersRegistration). Only the
// first such acknowledgement is matched. Without Observe, as when the server
// refused the refresh, a duplicate of it, or a separate response to the
// refresh, cannot be told from the response to the deregistration, unless
// OSCORE protects it: it is verified with the exchange of the refresh, and
// marked too, also over TCP. A notification that OSCORE verified with the
// exchange of the registration is marked over UDP and DTLS, as its type and
// message ID are not protected. A response without Observe that follows an accepted
// registration ends the observation, and completes a deregistration. The rest of
// a response in blocks counts as matched to the refresh when it is piggybacked
// on the acknowledgement of a request for it. Once the first block of another
// response comes, it takes the place of an unfinished response to the refresh.
package deregistration

import (
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
)

// IsRequest reports whether req, a request of this endpoint, deregisters an
// observation. go-coap observes only with a token.
func IsRequest(req *pool.Message) bool {
	return IsReceivedRequest(req) && len(req.Token()) > 0
}

// IsReceivedRequest reports whether r, received from the peer, deregisters an
// observation. The peer may observe with the empty token, as libcoap does. A
// notification with Observe 1 is no deregistration.
func IsReceivedRequest(r *pool.Message) bool {
	if !codes.IsRequestClassCode(r.Code()) {
		return false
	}
	observe, err := r.Observe()
	return err == nil && observe == 1
}

// IsRefusal reports whether a response with code tells that the peer did not
// process the deregistration that it answers, so that the observation goes on:
// it did not know an option (4.02), did not get the whole body (4.08, 4.13), or
// handles no such request for now (4.29, 5.03). Any other error may come from
// a resource that has handled the request.
func IsRefusal(code codes.Code) bool {
	switch code {
	case codes.BadOption, codes.RequestEntityIncomplete, codes.RequestEntityTooLarge,
		codes.TooManyRequests, codes.ServiceUnavailable:
		return true
	default:
		return false
	}
}

// AnswerCode returns the code of the response that the handler of a request set
// in w, also when it was discarded, e.g. as the No-Response option suppresses it.
func AnswerCode[C responsewriter.Client](w *responsewriter.ResponseWriter[C]) codes.Code {
	if code, _, discarded := w.Discarded(); discarded {
		return code
	}
	return w.Message().Code()
}

// IsLateNotification reports whether response, received for request, is a
// late notification: request is a deregistration and response is not its
// response.
func IsLateNotification(request, response *pool.Message) bool {
	return IsRequest(request) && isNotification(response)
}

// IsRegistration reports whether msg, a message of this endpoint, is a request
// that registers an observation or refreshes its registration. A notification
// with Observe 0 is none.
func IsRegistration(msg *pool.Message) bool {
	observe, err := msg.Observe()
	return err == nil && observe == 0 && codes.IsRequestClassCode(msg.Code())
}

// isNotification reports whether response, received on the token of a
// deregistration, does not answer it.
func isNotification(response *pool.Message) bool {
	return response.AnswersRegistration() || response.HasOption(message.Observe) && !response.MatchedByMessageID()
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
