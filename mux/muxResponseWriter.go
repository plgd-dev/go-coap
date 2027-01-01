package mux

import (
	"io"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

// ToHandler converts mux handler to udp/dtls/tcp handler.
func ToHandler[C Conn](m Handler) func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
	return func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
		muxw := &muxResponseWriter[C]{
			w: w,
		}
		m.ServeCOAP(muxw, &Message{
			Message:     r,
			RouteParams: new(RouteParams),
		})
	}
}

type muxResponseWriter[C Conn] struct {
	w *responsewriter.ResponseWriter[C]
}

// SetResponse simplifies the setup of the response for the request. ETags must be set via options. For advanced setup, use Message().
//
// d is read after the handler returned, and again for each later block when the
// response is sent in blocks, so its content must not change, e.g. replace a
// file by renaming a new one over it instead of rewriting it. A handler that
// reuses or closes d does so in a callback that it registers with
// responsewriter.AfterWrite before it returns. TCP does not run such callbacks.
func (w *muxResponseWriter[C]) SetResponse(code codes.Code, contentFormat message.MediaType, d io.ReadSeeker, opts ...message.Option) error {
	return w.w.SetResponse(code, contentFormat, d, opts...)
}

// Conn peer connection.
func (w *muxResponseWriter[C]) Conn() Conn {
	return w.w.Conn()
}

// Message direct access to the response.
func (w *muxResponseWriter[C]) Message() *pool.Message {
	return w.w.Message()
}

// SetMessage replaces the response message. Ensure that Token, MessageID(udp), and Type(udp) messages are paired correctly.
func (w *muxResponseWriter[C]) SetMessage(msg *pool.Message) {
	w.w.SetMessage(msg)
}

// Discard throws away the response set so far, so that none is sent; see
// Discarder.
func (w *muxResponseWriter[C]) Discard() {
	w.w.Discard()
}
