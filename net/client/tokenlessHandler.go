package client

import (
	"errors"
	"fmt"
	"sync"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
)

// ErrTokenlessRequestsBlocked indicates that the connection must be recreated
// before sending another tokenless request.
var ErrTokenlessRequestsBlocked = errors.New("tokenless requests blocked after an unsuccessful request: a late response could be mistaken for a new response; recreate the connection to send tokenless requests again")

// TokenlessHandler tracks the single pending tokenless request on a connection.
// Its zero value is ready to use.
type TokenlessHandler[H any] struct {
	mu       sync.Mutex
	handler  *H
	consumed bool
	blocked  bool
}

// Register installs a handler and returns its cleanup function. Cleanup must be
// called with true only if the request completed successfully; otherwise future
// registrations are permanently blocked.
func (h *TokenlessHandler[H]) Register(handler H) (func(bool), error) {
	return h.register(func(func()) H { return handler })
}

// register is Register for the handler that newHandler returns. newHandler is
// given restore, which makes the handler loadable again after a Load
// consumed it, as long as it is registered; restore exists before the
// handler can be loaded.
func (h *TokenlessHandler[H]) register(newHandler func(restore func()) H) (func(bool), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.blocked {
		return nil, ErrTokenlessRequestsBlocked
	}
	if h.handler != nil {
		return nil, fmt.Errorf("cannot add tokenless request handler: %w", coapErrors.ErrKeyAlreadyExists)
	}
	handler := new(H)
	*handler = newHandler(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.handler == handler {
			h.consumed = false
		}
	})
	h.handler = handler
	h.consumed = false
	return func(completed bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.handler == handler {
			h.handler = nil
			h.blocked = !completed
		}
	}, nil
}

// Pending reports whether a tokenless request is registered and waits for its
// response or cleanup. It holds the handler's lock only to read the state and
// calls out to nothing, so it may be called while holding other locks, such as
// a server's lock around client.Conn.Idle; nothing may call back into such a
// caller while holding the handler's lock.
func (h *TokenlessHandler[H]) Pending() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.handler != nil
}

// Load returns the current handler, optionally consuming it. The registration
// remains reserved until cleanup determines whether the request completed.
func (h *TokenlessHandler[H]) Load(remove bool) (H, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.loadLocked(remove, false)
}

// LoadForResponse is Load for response, unless response answers a request of
// a Do that returned (see observationinstance.ReturnedDo): the check is made
// under the lock that Register and the cleanup take, so the handler of a later
// tokenless Do, registered once the earlier Do removed its own, is never taken
// by the rest of the response to the earlier Do. The earlier Do reports that
// it returned before it removes its handler.
func (h *TokenlessHandler[H]) LoadForResponse(response *pool.Message, remove bool) (H, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.loadLocked(remove, observationinstance.ReturnedDo(response.Context()))
}

// loadLocked is Load with h.mu held; it returns no handler when skip is set.
func (h *TokenlessHandler[H]) loadLocked(remove, skip bool) (H, bool) {
	if skip || h.handler == nil || h.consumed {
		var zero H
		return zero, false
	}
	handler := *h.handler
	if remove {
		h.consumed = true
	}
	return handler, true
}
