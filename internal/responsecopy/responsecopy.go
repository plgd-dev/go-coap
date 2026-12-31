// Package responsecopy writes responses of the application with OSCORE enabled.
//
// Protection replaces the message that is written, and the OSCORE option it
// gets would let the response of the application be sent as it is when it is
// written again with another body.
package responsecopy

import (
	"context"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

// Pool provides messages, as a connection does.
type Pool interface {
	AcquireMessage(ctx context.Context) *pool.Message
	ReleaseMessage(msg *pool.Message)
}

// Write calls write with a copy of resp, which it releases afterwards. The body
// of resp is read, so its recipient is to be decided before.
func Write(messages Pool, resp *pool.Message, write func(*pool.Message) error) error {
	wire := messages.AcquireMessage(resp.Context())
	defer messages.ReleaseMessage(wire)
	if err := resp.Clone(wire); err != nil {
		return &requestnotsent.Error{Err: fmt.Errorf("cannot copy response: %w", err)}
	}
	return write(wire)
}
