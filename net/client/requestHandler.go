package client

import (
	"errors"
	"fmt"
	"sync"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
)

// RegisterRequestHandler is RegisterResponseHandler with tokenHandlers keyed
// by Token.Hash: it returns the response channel and the cleanup function
// described there, and errors marked RequestNotSentError leave tokenless
// requests usable as well.
//
// Deprecated: distinct tokens can share a Token.Hash, so a response could
// reach the handler of another token. Use RegisterResponseHandler, which keys
// handlers by the token bytes. RegisterRequestHandler will be removed in the
// next major version.
func RegisterRequestHandler[C responsewriter.Client](
	token message.Token,
	tokenHandlers *coapSync.Map[uint64, func(*responsewriter.ResponseWriter[C], *pool.Message)],
	tokenlessHandler *TokenlessHandler[func(*responsewriter.ResponseWriter[C], *pool.Message)],
) (<-chan *pool.Message, func(error) error, error) {
	return registerRequestHandler(token, token.Hash(), tokenHandlers, tokenlessHandler, nil)
}

// RegisterResponseHandler registers a response handler and returns its
// response channel and cleanup function. tokenHandlers is keyed by the token
// bytes (string(token)), so a response reaches the handler only when its
// token equals the request token (RFC 7252 section 5.3.2). Cleanup takes the
// request error and returns it with recovery instructions if tokenless
// requests become blocked. Errors marked RequestNotSentError leave tokenless
// requests usable.
func RegisterResponseHandler[C responsewriter.Client](
	token message.Token,
	tokenHandlers *coapSync.Map[string, func(*responsewriter.ResponseWriter[C], *pool.Message)],
	tokenlessHandler *TokenlessHandler[func(*responsewriter.ResponseWriter[C], *pool.Message)],
) (<-chan *pool.Message, func(error) error, error) {
	return registerRequestHandler(token, string(token), tokenHandlers, tokenlessHandler, nil)
}

// RegisterAcceptingResponseHandler is RegisterResponseHandler whose handler
// passes a response to the channel only when accept returns true for it. A
// response it does not accept is dropped, and released when the handler is
// given a ResponseWriter, so that it does not take the place of a later
// response that is accepted; the handler, which the lookup of a response
// consumes, is then registered again until cleanup, so that a later response
// with the token still reaches it.
func RegisterAcceptingResponseHandler[C responsewriter.Client](
	token message.Token,
	tokenHandlers *coapSync.Map[string, func(*responsewriter.ResponseWriter[C], *pool.Message)],
	tokenlessHandler *TokenlessHandler[func(*responsewriter.ResponseWriter[C], *pool.Message)],
	accept func(*pool.Message) bool,
) (<-chan *pool.Message, func(error) error, error) {
	return registerRequestHandler(token, string(token), tokenHandlers, tokenlessHandler, accept)
}

func registerRequestHandler[C responsewriter.Client, K comparable](
	token message.Token,
	key K,
	tokenHandlers *coapSync.Map[K, func(*responsewriter.ResponseWriter[C], *pool.Message)],
	tokenlessHandler *TokenlessHandler[func(*responsewriter.ResponseWriter[C], *pool.Message)],
	accept func(*pool.Message) bool,
) (<-chan *pool.Message, func(error) error, error) {
	responses := make(chan *pool.Message, 1)
	// newHandler returns the handler; restore registers it again after the
	// lookup of a response it did not accept consumed it. A response with
	// the token that another receive loop looks up in the short time between
	// the two still finds no handler.
	newHandler := func(restore func()) func(*responsewriter.ResponseWriter[C], *pool.Message) {
		return func(w *responsewriter.ResponseWriter[C], response *pool.Message) {
			response.Hijack()
			if accept != nil && !accept(response) {
				if w != nil {
					w.Conn().ReleaseMessage(response)
				}
				restore()
				return
			}
			select {
			case responses <- response:
			default:
				if w != nil {
					w.Conn().ReleaseMessage(response)
				}
			}
		}
	}
	if len(token) == 0 {
		remove, err := tokenlessHandler.register(newHandler)
		if err != nil {
			return nil, nil, err
		}
		return responses, func(requestErr error) error {
			var notSent *RequestNotSentError
			block := requestErr != nil && !errors.As(requestErr, &notSent)
			remove(!block)
			if block {
				return errors.Join(requestErr, ErrTokenlessRequestsBlocked)
			}
			return requestErr
		}, nil
	}
	// removed is set by cleanup, so that restore does not register the
	// handler again once its request has ended.
	var mu sync.Mutex
	removed := false
	var handler func(*responsewriter.ResponseWriter[C], *pool.Message)
	handler = newHandler(func() {
		mu.Lock()
		defer mu.Unlock()
		if !removed {
			// A handler registered with the token in the meantime is kept.
			_, _ = tokenHandlers.LoadOrStore(key, handler)
		}
	})
	if _, loaded := tokenHandlers.LoadOrStore(key, handler); loaded {
		return nil, nil, fmt.Errorf("cannot add token(%v) handler: %w", token, coapErrors.ErrKeyAlreadyExists)
	}
	return responses, func(requestErr error) error {
		mu.Lock()
		removed = true
		mu.Unlock()
		_, _ = tokenHandlers.LoadAndDelete(key)
		return requestErr
	}, nil
}
