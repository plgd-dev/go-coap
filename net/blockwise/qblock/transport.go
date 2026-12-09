package qblock

import (
	"context"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
)

// Exchange routes every response token for a body until Close, rather
// than retiring a token after the first payload.
type Exchange interface {
	NewToken() (message.Token, error)
	Send(*pool.Message) error
	Receive(context.Context) (*pool.Message, error)
	Close()
}

// Transport is implemented by datagram connections. A connection owns
// one bounded deadline worker, shared by all of its Q-Block bodies.
type Transport interface {
	OpenQBlockExchange(context.Context, message.Token) (Exchange, error)
	ScheduleQBlock(string, time.Time, func() error) error
	DelayQBlock(string, time.Time)
	CancelQBlock(string)
	SendQBlock(*pool.Message) error
}

// AsyncSender permits scheduled CON payloads to await ACKs without blocking
// the shared deadline worker. Implementations retain their own message copy and
// bound pending sends. On a nil return, done is called exactly once.
type AsyncSender interface {
	SendQBlockAsync(*pool.Message, func(error)) error
}

// AsyncTransport is retained for compatibility.
type AsyncTransport = AsyncSender

func receiveQBlockResponse(ctx context.Context, exchange Exchange, deadline time.Time) (*pool.Message, error) {
	receiveCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	response, err := exchange.Receive(receiveCtx)
	if response != nil {
		responseContext := response.Context()
		response.SetContext(ctx)
		observation.CopyAuthenticatedSequenceNumber(responseContext, response)
	}
	return response, err
}

// receiveQBlockResponseTo receives a response to request. The response to a
// deregistration (Observe 1) carries no Observe option (RFC 7641 section
// 3.6): a response with one, on the same token, is a late block of a
// notification. It is released and not taken for the response. The deadline
// and the request context are checked after each released response, because
// an exchange returns queued responses without checking its context.
func receiveQBlockResponseTo(request *pool.Message, exchange Exchange, deadline time.Time,
	release func(*pool.Message),
) (*pool.Message, error) {
	for {
		response, err := receiveQBlockResponse(request.Context(), exchange, deadline)
		if err != nil || !isLateNotification(request, response) {
			return response, err
		}
		release(response)
		if err = request.Context().Err(); err != nil {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
	}
}

func isLateNotification(request, response *pool.Message) bool {
	observe, err := request.Observe()
	return err == nil && observe == 1 && response.HasOption(message.Observe)
}

func qBodyMethod(code codes.Code) bool {
	return code == codes.POST || code == codes.PUT ||
		code == codes.FETCH || code == codes.PATCH || code == codes.IPATCH
}
