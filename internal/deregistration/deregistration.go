// Package deregistration tells the response to an observation
// deregistration from a late notification on the same token.
//
// A deregistration repeats the registration with Observe 1, and its response
// carries no Observe option (RFC 7641 section 3.6). A response with Observe on
// the token of a deregistration in flight is therefore a late notification,
// sent before the server processed the deregistration, unless it is an
// acknowledgement: a notification is a Confirmable or Non-confirmable message
// (RFC 7641 section 4.5), never a piggybacked response, so an acknowledgement
// answers a request, even from a server that keeps the Observe option in it.
// Over TCP, nothing tells such a response from a late notification.
package deregistration

import (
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
	return response.HasOption(message.Observe) && response.Type() != message.Acknowledgement
}

// Tracker records the tokens of the deregistrations in flight on a
// connection.
type Tracker struct {
	tokens *coapSync.Map[uint64, struct{}]
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker {
	return &Tracker{tokens: coapSync.NewMap[uint64, struct{}]()}
}

// Start records req when it is a deregistration. Call the returned function
// once its response has been received or the request has failed.
func (t *Tracker) Start(req *pool.Message) func() {
	if !IsRequest(req) {
		return func() {}
	}
	key := req.Token().Hash()
	t.tokens.Store(key, struct{}{})
	return func() { t.tokens.Delete(key) }
}

// IsLateNotification reports whether response is a late notification on the
// token of a deregistration in flight.
func (t *Tracker) IsLateNotification(response *pool.Message) bool {
	if !isNotification(response) {
		return false
	}
	_, ok := t.tokens.Load(response.Token().Hash())
	return ok
}
