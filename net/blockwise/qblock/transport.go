package qblock

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
)

// Exchange routes every response token for a body until Close, rather
// than retiring a token after the first payload. An Exchange that can stop
// routing the recovery tokens of a replaced Observe representation before
// Close should also implement AliasRetirer; an Exchange that wraps another
// one, such as one that protects its messages, must implement AliasRetirer by
// delegating to the wrapped Exchange, or the tokens stay reserved until Close.
type Exchange interface {
	NewToken() (message.Token, error)
	Send(*pool.Message) error
	// Receive returns the next response or an error: exactly one of them is
	// not nil. A response of nil without an error is taken for a closed
	// exchange (net.ErrClosed). After the exchange is closed, Receive
	// returns an error. Close of an open exchange of a UDP connection makes
	// it context.Canceled; an exchange already closed by its context or by
	// a failure keeps that error.
	Receive(context.Context) (*pool.Message, error)
	Close()
}

// AliasRetirer releases recovery tokens belonging to a replaced body while
// keeping the exchange's original token routed. It is a separate interface so
// that adding it does not break the existing implementations of Exchange; the
// engine calls it through a type assertion (RFC 9177 Section 4.4).
type AliasRetirer interface {
	RetireAliases(message.Token)
}

// Transport is implemented by datagram connections. A connection owns
// one bounded deadline worker, shared by all of its Q-Block bodies.
type Transport interface {
	OpenQBlockExchange(context.Context, message.Token) (Exchange, error)
	// ScheduleQBlock schedules a job to run at a deadline under a key, and
	// should replace any job already scheduled under the same key. An
	// implementation that may keep an earlier job with the key instead, and
	// never call the new one, must also implement
	// ScheduleQBlockKept(string, time.Time, func() error) (bool, error) and
	// report true then; otherwise the engine tracks a job that never runs
	// until its transfer ends.
	ScheduleQBlock(string, time.Time, func() error) error
	DelayQBlock(string, time.Time)
	CancelQBlock(string)
	// SendQBlock returns after the ACK of a CON message, or when its context
	// is canceled. A CON message rejected with a Reset fails with an error
	// wrapping ErrMessageReset, and one that is not acknowledged after its
	// last retransmission with an error wrapping ErrMessageNotAcknowledged;
	// only these two remove the observer of a notification (RFC 7641
	// Section 4.5).
	SendQBlock(*pool.Message) error
}

// scheduleKeeper is implemented by a Transport whose ScheduleQBlock can keep an
// earlier job with the same key. ScheduleQBlockKept then reports true, and run
// is never called. See Transport.ScheduleQBlock.
type scheduleKeeper interface {
	ScheduleQBlockKept(string, time.Time, func() error) (bool, error)
}

// scheduleQBlockKept schedules run and reports whether an earlier job with
// the same key was kept instead. A transport that cannot tell reports false.
func scheduleQBlockKept(transport Transport, key string, deadline time.Time, run func() error) (bool, error) {
	if keeper, ok := transport.(scheduleKeeper); ok {
		return keeper.ScheduleQBlockKept(key, deadline, run)
	}
	return false, transport.ScheduleQBlock(key, deadline, run)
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
	if response == nil && err == nil {
		// The callers read the response; report the exchange as closed
		// instead of returning none.
		return nil, fmt.Errorf("Q-Block exchange closed: %w", net.ErrClosed)
	}
	if response != nil {
		responseContext := response.Context()
		response.SetContext(ctx)
		observation.CopyOSCOREResponseMarks(responseContext, response)
	}
	return response, err
}

// receiveQBlockResponseTo receives a response to request. A late block of a
// notification received for a deregistration, as isLate tells it, is
// released and not taken for the response. The deadline and the request
// context are checked after each released response, because an exchange
// returns queued responses without checking its context.
func receiveQBlockResponseTo(request *pool.Message, exchange Exchange, deadline time.Time,
	release func(*pool.Message), isLate func(*pool.Message) bool,
) (*pool.Message, error) {
	for {
		response, err := receiveQBlockResponse(request.Context(), exchange, deadline)
		if err != nil || !isLate(response) {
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

// isLateNotificationTo returns the late notification test for request (see
// package deregistration), sent in Q-Block1 payloads. The body of a response
// to a deregistration starts with its first payload: another one before it may
// belong to the response to a refresh of the registration, so it does not end
// the upload. When it is one of the response, it is requested again.
func isLateNotificationTo(request *pool.Message) func(*pool.Message) bool {
	return func(response *pool.Message) bool {
		return deregistration.IsLateNotification(request, response) ||
			deregistration.IsRequest(request) && !q2StartsRepresentation(response)
	}
}

func qBodyMethod(code codes.Code) bool {
	return code == codes.POST || code == codes.PUT ||
		code == codes.FETCH || code == codes.PATCH || code == codes.IPATCH
}
