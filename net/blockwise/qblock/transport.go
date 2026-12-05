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

// AliasRetirer releases recovery tokens belonging to a replaced body while
// keeping the exchange's original token routed.
type AliasRetirer interface {
	RetireAliases(message.Token)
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

func qBodyMethod(code codes.Code) bool {
	return code == codes.POST || code == codes.PUT ||
		code == codes.FETCH || code == codes.PATCH || code == codes.IPATCH
}
