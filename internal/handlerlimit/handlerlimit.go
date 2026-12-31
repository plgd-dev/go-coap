// Package handlerlimit bounds the handlers that a connection runs at once.
package handlerlimit

import (
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

// ErrTooManyHandlers reports a message that was not passed to the handler of
// the connection.
var ErrTooManyHandlers = errors.New("too many handlers of the connection are running")

// Wrap returns handler, wrapped so that it is not called while reached reports
// that the connection runs as many handlers as it may. A request then gets 5.03
// (Service Unavailable), whose default Max-Age tells the peer when to try
// again (RFC 7252 section 5.9.3.4); a response that no request waits for is
// dropped. Both are reported with report.
func Wrap[C responsewriter.Client](
	handler func(w *responsewriter.ResponseWriter[C], r *pool.Message), reached func() bool, report func(error),
) func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
	if handler == nil {
		return nil
	}
	return func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
		if !reached() {
			handler(w, r)
			return
		}
		report(fmt.Errorf("cannot handle message with code %v: %w", r.Code(), ErrTooManyHandlers))
		if codes.IsRequestClassCode(r.Code()) {
			// The error of SetResponse tells that the No-Response option
			// suppresses the response.
			_ = w.SetResponse(codes.ServiceUnavailable, 0, nil)
		}
	}
}
