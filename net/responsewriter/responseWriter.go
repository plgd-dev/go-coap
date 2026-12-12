package responsewriter

import (
	"context"
	"io"
	"sync"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

type postWriteCallbacksKey struct{}

type postWriteCallbacks struct {
	mutex     sync.Mutex
	callbacks []func()
	complete  bool
}

// WithPostWriteCallbacks returns a context that supports callbacks after the
// response has been written, and a function to run those callbacks.
func WithPostWriteCallbacks(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	callbacks := new(postWriteCallbacks)
	ctx = context.WithValue(ctx, postWriteCallbacksKey{}, callbacks)
	return ctx, func() {
		callbacks.mutex.Lock()
		callbacks.complete = true
		pending := callbacks.callbacks
		callbacks.callbacks = nil
		callbacks.mutex.Unlock()
		for _, callback := range pending {
			callback()
		}
	}
}

// AfterWrite registers callback to run after the response is written. It
// returns false when ctx was not created by WithPostWriteCallbacks. Once the
// response is written, the connection runs the callbacks registered so far as
// an active handler (see the StopReceivedMessageProcessing method of the UDP
// client Conn): shutdown waits for them while they run, and once received
// message processing has stopped, they may be skipped if they have not started
// yet. A callback registered after they have run is called at once, in the
// calling goroutine; shutdown does not wait for one that AfterWrite calls so
// from a goroutine the handler started, as for other work in such goroutines.
// A callback registered after they were skipped never runs.
func AfterWrite(ctx context.Context, callback func()) bool {
	if ctx == nil {
		return false
	}
	callbacks, ok := ctx.Value(postWriteCallbacksKey{}).(*postWriteCallbacks)
	if !ok {
		return false
	}
	callbacks.mutex.Lock()
	if callbacks.complete {
		callbacks.mutex.Unlock()
		callback()
		return true
	}
	callbacks.callbacks = append(callbacks.callbacks, callback)
	callbacks.mutex.Unlock()
	return true
}

type Client interface {
	ReleaseMessage(msg *pool.Message)
}

// A ResponseWriter is used by an COAP handler to construct an COAP response.
type ResponseWriter[C Client] struct {
	noResponseValue *uint32
	response        *pool.Message
	cc              C
}

func New[C Client](response *pool.Message, cc C, requestOptions ...message.Option) *ResponseWriter[C] {
	var noResponseValue *uint32
	if len(requestOptions) > 0 {
		reqOpts := message.Options(requestOptions)
		v, err := reqOpts.GetUint32(message.NoResponse)
		if err == nil {
			noResponseValue = &v
		}
	}

	return &ResponseWriter[C]{
		response:        response,
		cc:              cc,
		noResponseValue: noResponseValue,
	}
}

// SetResponse simplifies the setup of the response for the request. ETags must be set via options. For advanced setup, use Message().
// If the No-Response option suppresses the code, no response is sent and an earlier response is discarded.
func (r *ResponseWriter[C]) SetResponse(code codes.Code, contentFormat message.MediaType, d io.ReadSeeker, opts ...message.Option) error {
	if r.noResponseValue != nil {
		err := noresponse.IsNoResponseCode(code, *r.noResponseValue)
		if err != nil {
			r.response.SetCode(codes.Empty)
			r.response.ResetOptionsTo(nil)
			r.response.SetBody(nil)
			r.response.SetModified(false)
			return err
		}
	}

	r.response.SetCode(code)
	r.response.ResetOptionsTo(opts)
	if d != nil {
		r.response.SetContentFormat(contentFormat)
	}
	r.response.SetBody(d)
	return nil
}

// SetMessage replaces the response message. The original message was released to the message pool, so don't use it any more. Ensure that Token, MessageID(udp), and Type(udp) messages are paired correctly.
func (r *ResponseWriter[C]) SetMessage(m *pool.Message) {
	r.cc.ReleaseMessage(r.response)
	r.response = m
}

// Message direct access to the response.
func (r *ResponseWriter[C]) Message() *pool.Message {
	return r.response
}

// Swap message in response without releasing.
func (r *ResponseWriter[C]) Swap(m *pool.Message) *pool.Message {
	tmp := r.response
	r.response = m
	return tmp
}

// CConn peer connection.
func (r *ResponseWriter[C]) Conn() C {
	return r.cc
}
