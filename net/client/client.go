package client

import (
	"context"
	"fmt"
	"io"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/plgd-dev/go-coap/v3/net/observation"
)

type (
	GetTokenFunc = func() (message.Token, error)
)

type Conn interface {
	// create message from pool
	AcquireMessage(ctx context.Context) *pool.Message
	// return back the message to the pool for next use
	ReleaseMessage(m *pool.Message)
	WriteMessage(req *pool.Message) error
	AsyncPing(receivedPong func()) (func(), error)
	Context() context.Context
}

type Client[C Conn] struct {
	cc                 Conn
	observationHandler *observation.Handler[C]
	getToken           GetTokenFunc
	*limitparallelrequests.LimitParallelRequests
}

func New[C Conn](cc C, observationHandler *observation.Handler[C], getToken GetTokenFunc, limitParallelRequests *limitparallelrequests.LimitParallelRequests) *Client[C] {
	return &Client[C]{
		cc:                    cc,
		observationHandler:    observationHandler,
		getToken:              getToken,
		LimitParallelRequests: limitParallelRequests,
	}
}

func (c *Client[C]) GetToken() (message.Token, error) {
	return c.getToken()
}

// NewGetRequest creates get request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewGetRequest(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	err = req.SetupGet(path, token, opts...)
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Get issues a GET to the specified path.
//
// Use ctx to set timeout.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
func (c *Client[C]) Get(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewGetRequest(ctx, path, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create get request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

type Observation = interface {
	// Cancel deregisters the observation (RFC 7641 section 3.6) by repeating
	// the registration request with Observe set to 1. An option of opts
	// replaces every option of the registration with the same ID, and the
	// other options of the registration are kept. The request carries the
	// ETag of the last notification unless opts sets one. RFC 7641 section
	// 3.6 lets the request differ from the registration in ETag only, so an
	// option of opts with another ID makes it nonconforming. Until a response
	// without Observe arrives, a response with Observe on the token is taken
	// for a late notification, except a piggybacked one over UDP and DTLS. A
	// separate response with Observe, or one over TCP, is not accepted: pass a
	// ctx with a deadline, or Cancel can wait for a server that keeps Observe
	// in its response.
	Cancel(ctx context.Context, opts ...message.Option) error
	Canceled() bool
}

// NewObserveRequest creates observe request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewObserveRequest(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewGetRequest(ctx, path, opts...)
	if err != nil {
		return nil, err
	}
	req.SetObserve(0)
	return req, nil
}

// Observe subscribes for every change of resource on path. observeFunc is
// called for one notification at a time, in the order the notifications were
// accepted, and it may send requests, such as a GET, on the same connection
// and wait for their responses. Registering another observation from
// observeFunc needs a confirmable request over UDP and DTLS, and is not
// supported over TCP. A notification that arrives while observeFunc runs is
// delivered once it returns; when several arrive, only the newest is
// delivered, as it supersedes the others (RFC 7641, Section 3.4). A response
// that ends the observation is delivered last. Once the observation is
// canceled, no notification or response accepted afterwards is delivered; a
// callback for a notification accepted before may still run.
//
// The message passed to observeFunc must not be used after observeFunc
// returns, unless observeFunc hijacks it. A notification delivered after
// another callback returned is a copy of the received message that carries
// its context. Where the transport attaches post-write callbacks to that
// context (UDP), the dispatch of that message may have finished or may still
// be finishing, so a callback that responsewriter.AfterWrite registers with
// it runs once a response to the message is written, at once if it already
// was, and never if none is written. TCP attaches none, so AfterWrite
// returns false.
//
// Over OSCORE, an unprotected error response (an OSCORE processing error, or
// an error of a proxy) received while the observation is active is not
// delivered to observeFunc and does not end the observation: anyone on the
// path could have sent it (RFC 8613 Appendix D.5.3). An unprotected error
// answering the registration makes Observe fail. Ignoring an unprotected
// proxy error, too, extends that principle of RFC 8613: the client is then
// not told when the proxy loses the origin server. To notice it, watch the
// Max-Age of the notifications and register again when it passes without a
// new one (RFC 7641 section 3.3.1).
func (c *Client[C]) Observe(ctx context.Context, path string, observeFunc func(req *pool.Message), opts ...message.Option) (Observation, error) {
	req, err := c.NewObserveRequest(ctx, path, opts...)
	if err != nil {
		return nil, err
	}
	defer c.cc.ReleaseMessage(req)
	return c.DoObserve(req, observeFunc)
}

func (c *Client[C]) GetObservationRequest(token message.Token) (*pool.Message, bool) {
	return c.observationHandler.GetObservationRequest(token)
}

// NewPostRequest creates post request.
//
// Use ctx to set timeout.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
//
// If payload is nil then content format is not used.
func (c *Client[C]) NewPostRequest(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	err = req.SetupPost(path, token, contentFormat, payload, opts...)
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Post issues a POST to the specified path.
//
// Use ctx to set timeout.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
//
// If payload is nil then content format is not used.
func (c *Client[C]) Post(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewPostRequest(ctx, path, contentFormat, payload, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create post request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// NewPutRequest creates put request.
//
// Use ctx to set timeout.
//
// If payload is nil then content format is not used.
func (c *Client[C]) NewPutRequest(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	err = req.SetupPut(path, token, contentFormat, payload, opts...)
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Put issues a PUT to the specified path.
//
// Use ctx to set timeout.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
//
// If payload is nil then content format is not used.
func (c *Client[C]) Put(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewPutRequest(ctx, path, contentFormat, payload, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create put request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// NewDeleteRequest creates delete request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewDeleteRequest(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	err = req.SetupDelete(path, token, opts...)
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Delete deletes the resource identified by the request path.
//
// Use ctx to set timeout.
func (c *Client[C]) Delete(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewDeleteRequest(ctx, path, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create delete request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// NewFetchRequest creates a FETCH request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewFetchRequest(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	if err = req.SetupFetch(path, token, contentFormat, payload, opts...); err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Fetch issues a FETCH to the specified path.
//
// Use ctx to set timeout.
func (c *Client[C]) Fetch(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewFetchRequest(ctx, path, contentFormat, payload, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create fetch request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// NewPatchRequest creates a PATCH request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewPatchRequest(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	if err = req.SetupPatch(path, token, contentFormat, payload, opts...); err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// Patch issues a PATCH to the specified path.
//
// Use ctx to set timeout.
func (c *Client[C]) Patch(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewPatchRequest(ctx, path, contentFormat, payload, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create patch request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// NewIPatchRequest creates an iPATCH request.
//
// Use ctx to set timeout.
func (c *Client[C]) NewIPatchRequest(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req := c.cc.AcquireMessage(ctx)
	token, err := c.GetToken()
	if err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	if err = req.SetupIPatch(path, token, contentFormat, payload, opts...); err != nil {
		c.cc.ReleaseMessage(req)
		return nil, err
	}
	return req, nil
}

// IPatch issues an iPATCH to the specified path.
//
// Use ctx to set timeout.
func (c *Client[C]) IPatch(ctx context.Context, path string, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) (*pool.Message, error) {
	req, err := c.NewIPatchRequest(ctx, path, contentFormat, payload, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot create iPATCH request: %w", err)
	}
	defer c.cc.ReleaseMessage(req)
	return c.Do(req)
}

// Ping issues a PING to the client and waits for PONG response.
//
// Use ctx to set timeout. Ping also ends, with an error, when the connection
// closes before the PONG arrives.
func (c *Client[C]) Ping(ctx context.Context) error {
	resp := make(chan bool, 1)
	receivedPong := func() {
		select {
		case resp <- true:
		default:
		}
	}
	cancel, err := c.cc.AsyncPing(receivedPong)
	if err != nil {
		return err
	}
	defer cancel()
	select {
	case <-resp:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.cc.Context().Done():
		// A PONG received just before the connection closed still counts.
		select {
		case <-resp:
			return nil
		default:
		}
		return fmt.Errorf("connection was closed: %w", c.cc.Context().Err())
	}
}
