package responsewriter

import (
	"context"
	"io"
	"slices"
	"sync"

	"github.com/plgd-dev/go-coap/v3/internal/postwrite"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

type postWriteCallbacks struct {
	mutex     sync.Mutex
	callbacks []func()
	complete  bool
}

// Registered reports whether a callback that AfterWrite registered is still to
// run.
func (c *postWriteCallbacks) Registered() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return len(c.callbacks) > 0
}

// WithPostWriteCallbacks returns a context that supports callbacks after the
// response has been written, and a function to run those callbacks.
func WithPostWriteCallbacks(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	callbacks := new(postWriteCallbacks)
	ctx = context.WithValue(ctx, postwrite.Key{}, callbacks)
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
//
// A callback that the handler registered before it returned may reuse or close
// the body of its response: the response is not read from it anymore. When
// more blocks of it may be asked for, it is copied for them.
func AfterWrite(ctx context.Context, callback func()) bool {
	if ctx == nil {
		return false
	}
	callbacks, ok := ctx.Value(postwrite.Key{}).(*postWriteCallbacks)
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
	replaced        bool
	// discarded, discardedCode and discardedObserve hold the state that
	// Discarded reports.
	discarded        bool
	discardedCode    codes.Code
	discardedObserve bool
}

func New[C Client](response *pool.Message, cc C, requestOptions ...message.Option) *ResponseWriter[C] {
	return &ResponseWriter[C]{
		response:        response,
		cc:              cc,
		noResponseValue: noResponseValueOf(requestOptions),
	}
}

func noResponseValueOf(requestOptions message.Options) *uint32 {
	if len(requestOptions) == 0 {
		return nil
	}
	v, err := requestOptions.GetUint32(message.NoResponse)
	if err != nil {
		return nil
	}
	return &v
}

// SetRequestOptions takes the No-Response option, which decides the
// responses SetResponse suppresses, from requestOptions instead of from the
// options New got. A connection uses it when the request it answers is
// decrypted after the writer was created, as with OSCORE Outer Block-wise,
// where No-Response is in the encrypted part of the request (RFC 8613,
// Section 4.1). It does not change a response set earlier.
func (r *ResponseWriter[C]) SetRequestOptions(requestOptions ...message.Option) {
	r.noResponseValue = noResponseValueOf(requestOptions)
}

// SetResponse simplifies the setup of the response for the request. ETags must be set via options. For advanced setup, use Message().
//
// d is read after the handler returned, and again for each later block when the
// response is sent in blocks, so its content must not change, e.g. replace a
// file by renaming a new one over it instead of rewriting it. A handler that
// reuses or closes d does so in a callback that it registers with AfterWrite
// before it returns. TCP does not run such callbacks.
//
// Over UDP and DTLS, code codes.Empty answers a Confirmable request with an
// Empty Acknowledgement, which carries no token, options or payload (RFC 7252
// §4.1). The same code answers a Non-confirmable request with nothing (RFC 7252
// §4.3). go-coap v3.9.x and earlier send the token, options and payload in that
// Acknowledgement, and newer versions ignore it (RFC 7252 §4.2), so a newer
// sender retransmits to an older peer whose handler answers codes.Empty until
// it times out. Leaving the response unset sends a clean Empty Acknowledgement
// in every version. See the UDP guide.
//
// If the No-Response option suppresses the code, no response is sent and an
// earlier response is discarded. Over UDP and DTLS, a Confirmable request is
// then answered with an Empty Acknowledgement.
//
// A nil d sends no payload: it also drops a body set earlier through Message(),
// which would otherwise be sent without a Content-Format.
func (r *ResponseWriter[C]) SetResponse(code codes.Code, contentFormat message.MediaType, d io.ReadSeeker, opts ...message.Option) error {
	if r.noResponseValue != nil {
		err := noresponse.IsNoResponseCode(code, *r.noResponseValue)
		if err != nil {
			r.discard(code, slices.ContainsFunc(opts, func(o message.Option) bool { return o.ID == message.Observe }))
			return err
		}
	}

	r.discarded = false
	r.response.SetCode(code)
	r.response.ResetOptionsTo(opts)
	if d != nil {
		r.response.SetContentFormat(contentFormat)
	}
	r.response.SetBody(d)
	return nil
}

// Discard throws away the response set so far, so that none is sent, just as
// the No-Response option does when it suppresses one. When no response was
// set, it marks the request itself as dropped: no separate response (RFC 7252
// §5.2.2) will follow it either. Once a response was thrown away, that one
// remains what Discarded reports.
func (r *ResponseWriter[C]) Discard() {
	code, observe, discarded := r.Discarded()
	if !discarded {
		code, observe = r.response.Code(), r.response.HasOption(message.Observe)
	}
	r.discard(code, observe)
}

func (r *ResponseWriter[C]) discard(code codes.Code, observe bool) {
	r.discarded = true
	r.discardedCode = code
	r.discardedObserve = observe
	r.response.SetCode(codes.Empty)
	r.response.ResetOptionsTo(nil)
	r.response.SetBody(nil)
	r.response.SetModified(false)
}

// Discarded reports whether the response is empty because Discard or the
// No-Response option threw it away, rather than because the handler answers
// later. It also returns the code that response had, which is codes.Empty for
// a dropped request, and whether it carried the Observe option or was given
// one afterwards through Message.
func (r *ResponseWriter[C]) Discarded() (code codes.Code, observe, ok bool) {
	observe = r.discardedObserve || r.response.HasOption(message.Observe)
	return r.discardedCode, observe, r.discarded && r.response.Code() == codes.Empty
}

// SetMessage replaces the response message. The original message was released to the message pool, so don't use it any more. Ensure that Token, MessageID(udp), and Type(udp) messages are paired correctly.
//
// m may come from another connection, so the connection writes it as for a
// message it did not allocate: a response (any code except a request code)
// is written with the context of the connection that received the request,
// replacing the context of m with its deadline and cancellation, and over UDP
// it is sent from the endpoint the request was sent to, replacing the control
// message of m. A request set while handling a received response (the next
// block of a block-wise transfer) keeps the context of m, and canceling that
// context abandons only its exchange. See Message for a response modified in
// place.
//
// m is marked as modified, so a response received from another peer is sent
// even if it was not changed.
//
// The writer takes ownership of m (see pool.Message.Hijack), so a handler may
// also set the request it received.
//
// Setting the current response again changes nothing: it is not released.
func (r *ResponseWriter[C]) SetMessage(m *pool.Message) {
	if m == r.response {
		return
	}
	r.cc.ReleaseMessage(r.response)
	if m != nil {
		// The transport must not release a received message that is now the
		// response.
		m.Hijack()
		// A decoded message is not modified, and only a modified response is
		// written.
		m.SetModified(true)
	}
	r.response = m
	r.replaced = true
	r.discarded = false
}

// MessageReplaced reports whether SetMessage has installed a message other
// than the one the connection allocated for the response.
func (r *ResponseWriter[C]) MessageReplaced() bool {
	return r.replaced
}

// Message direct access to the response. A response modified in place is
// still written with the context of the connection that received the request.
// Over UDP, a control message set on it is kept, for example to choose the
// interface of the reply to a multicast request; without one, the response is
// sent from the endpoint the request was sent to. A response split into
// Block2 blocks keeps it on its first block; later blocks answer other
// requests and are sent from their endpoints, and so are Q-Block2 responses.
func (r *ResponseWriter[C]) Message() *pool.Message {
	return r.response
}

// Swap message in response without releasing. Swap does not change whether
// the response counts as replaced (see MessageReplaced): after a direct Swap,
// m is written as the connection's own response message (see Message) and
// keeps a control message set on it, but after SetMessage it is written as a
// replaced one and its control message is replaced. Block-wise swaps in the
// blocks of a split response this way, so a response installed with
// SetMessage never sends control information it brought from elsewhere.
//
// The writer takes ownership of m, as with SetMessage; the returned message
// belongs to the caller.
func (r *ResponseWriter[C]) Swap(m *pool.Message) *pool.Message {
	if m != nil {
		m.Hijack()
	}
	tmp := r.response
	r.response = m
	return tmp
}

// CConn peer connection.
func (r *ResponseWriter[C]) Conn() C {
	return r.cc
}
