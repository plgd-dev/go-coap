package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

// Discover sends GET to multicast or unicast address and waits for responses until context timeouts or server shutdown.
// For unicast there is a difference against the Dial. The Dial is connection-oriented and it means that, if you send a request to an address, the peer must send the response from the same
// address where was request sent. For Discover it allows the client to send a response from another address where was request send.
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
//
// The request is sent, and the responses are accepted, without OSCORE protection,
// also when the server is configured with options.WithOSCORE. Take a response only
// as a hint where a device may be, and use a protected request to the device for
// anything that has to be authentic or confidential.
//
// A response is passed to receiverFunc only if it is admitted before ctx ends
// or the server shuts down; the call for a response admitted just before may
// still start shortly after. Before Discover returns, it waits for every
// receiverFunc call it admitted to return, so receiverFunc is never called
// after Discover returns. Its return may therefore come after ctx ends: receiverFunc must
// return promptly, must not wait for the caller of Discover and must not take
// locks the caller holds.
// Once the request has been written, the end of ctx ends the discovery normally
// and Discover returns nil. A server shutdown instead returns an error that
// wraps ErrServerClosed; test for it to tell a shutdown from the end of ctx.
// The error always wraps context.Canceled; if the server's context ended with
// the deadline of its parent context, it wraps context.DeadlineExceeded as
// well. If both ctx has ended and the server has shut down by the time the
// discovery stops listening, it returns nil. Before the request has been
// written, while Discover waits for the server to start serving or writes the
// request, the end of ctx or a shutdown is returned as an error. The request
// counts as written once the write returns without an error, even if no
// datagram was sent: for a multicast address, when no interface is usable for
// the address (none is up and multicast capable, or none has an address of the
// address's family), or when a failure on an interface is reported to a
// WithMulticastInterfaceError callback, which is not set by default, instead of
// being returned. Without the callback, a failure is returned only when no
// interface has sent. With WithAnyMulticastInterface a write failure is always
// returned. A write that fails once the server has started to stop is reported
// as a shutdown, even if it failed for another reason: the error then wraps
// both the write error and ErrServerClosed.
func (s *Server) Discover(ctx context.Context, address, path string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	token, err := s.cfg.GetToken()
	if err != nil {
		return fmt.Errorf("cannot get token: %w", err)
	}
	req := s.cfg.MessagePool.AcquireMessage(ctx)
	defer s.cfg.MessagePool.ReleaseMessage(req)
	err = req.SetupGet(path, token)
	if err != nil {
		return fmt.Errorf("cannot create discover request: %w", err)
	}
	req.SetMessageID(s.cfg.GetMID())
	req.SetType(message.NonConfirmable)
	return s.DiscoveryRequest(req, address, receiverFunc, opts...)
}

// ErrNilReceiverFunc is returned by Discover and DiscoveryRequest for a nil
// receiverFunc.
var ErrNilReceiverFunc = errors.New("receiverFunc must not be nil")

// DiscoveryRequest sends request to multicast/unicast address and wait for responses until request timeouts or server shutdown.
// For unicast there is a difference against the Dial. The Dial is connection-oriented and it means that, if you send a request to an address, the peer must send the response from the same
// address where was request sent. For Discover it allows the client to send a response from another address where was request send.
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
//
// The request is sent, and the responses are accepted, without OSCORE protection,
// also when the server is configured with options.WithOSCORE. Take a response only
// as a hint where a device may be, and use a protected request to the device for
// anything that has to be authentic or confidential.
//
// A response is passed to receiverFunc only if it is admitted before the
// request's context ends or the server shuts down; the call for a response
// admitted just before may still start shortly after. Before DiscoveryRequest
// returns, it waits for every receiverFunc call it admitted to return, so
// receiverFunc is never called after DiscoveryRequest returns. Its return may therefore come after
// the request's context ends: receiverFunc must return promptly, must not wait
// for the caller of DiscoveryRequest and must not take locks the caller holds.
// Once the request has been written, the end of the request's context ends the
// discovery normally and DiscoveryRequest returns nil. A server shutdown
// instead returns an error that wraps ErrServerClosed; test for it to tell a
// shutdown from the end of the request's context. The error always wraps
// context.Canceled; if the server's context ended with the deadline of its
// parent context, it wraps context.DeadlineExceeded as well. If both the
// request's context has ended and the server has shut down by the time the
// discovery stops listening, it returns nil. Before the request has been
// written, while DiscoveryRequest waits for the server to start serving or
// writes the request, the end of the request's context or a shutdown is
// returned as an error. The request counts as written once the write returns
// without an error, even if no datagram was sent: for a multicast address, when
// no interface is usable for the address (none is up and multicast capable, or
// none has an address of the address's family), or when a failure on an
// interface is reported to a WithMulticastInterfaceError callback, which is not
// set by default, instead of being returned. Without the callback, a failure is
// returned only when no interface has sent. With WithAnyMulticastInterface a
// write failure is always returned. A write that fails once the server has
// started to stop is reported as a shutdown, even if it failed for another
// reason: the error then wraps both the write error and ErrServerClosed.
func (s *Server) DiscoveryRequest(req *pool.Message, address string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	if receiverFunc == nil {
		return ErrNilReceiverFunc
	}
	token := req.Token()
	if len(token) == 0 {
		return errors.New("invalid token")
	}
	listen := req.Context()
	c, err := s.connWithin(listen)
	if err != nil {
		return err
	}
	addr, err := net.ResolveUDPAddr(c.Network(), address)
	if err != nil {
		return fmt.Errorf("cannot resolve address: %w", err)
	}

	if s.cfg.BlockwiseEnable {
		// The continuations of a Block2 response take their options from req
		// for as long as it is in multicastRequests, so the tag is set before
		// req is marshaled and removed only after it has been deleted there.
		cleanupRequestTag, errT := blockwise.AddBlock2RequestTagIfRequired(req)
		if errT != nil {
			return errT
		}
		defer cleanupRequestTag()
	}
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return fmt.Errorf("cannot marshal req: %w", err)
	}
	handler := &multicastResponseHandler{receiverFunc: receiverFunc, listen: listen, server: s.ctx}
	// Claim the token before publishing req, so a colliding discovery cannot
	// replace or remove the request of the discovery that owns the token.
	if _, loaded := s.multicastHandler.LoadOrStore(string(token), handler); loaded {
		return pkgErrors.ErrKeyAlreadyExists
	}
	s.multicastRequests.Store(string(token), req)
	defer func() {
		// No receiverFunc call starts once the handler is closed, and no
		// Block2 transfer pairs with req once it is removed; a transfer
		// already in progress is dropped. The handler stays registered until
		// the calls in progress return, so the token remains claimed.
		handler.close()
		s.multicastRequests.Delete(string(token))
		handler.wait()
		_, _ = s.multicastHandler.LoadAndDelete(string(token))
	}()

	if err = s.sendDiscovery(listen, c, addr, data, opts...); err != nil {
		return s.serverClosedError(err)
	}

	select {
	case <-listen.Done():
		return nil
	case <-s.ctx.Done():
		if listen.Err() != nil {
			// Both have ended. Which ended first cannot be told, so the end
			// of the discovery's own context takes precedence, as documented.
			return nil
		}
		return s.closedError()
	}
}

// sendDiscovery writes data to addr within the server's write timeout. The
// write context is released when the write returns, not when the discovery
// ends.
func (s *Server) sendDiscovery(ctx context.Context, c *coapNet.UDPConn, addr *net.UDPAddr, data []byte, opts ...coapNet.MulticastOption) error {
	writeCtx, cancelWrite := writecontext.New(ctx, s.ctx, s.cfg.WriteTimeout)
	defer cancelWrite()
	if addr.IP.IsMulticast() {
		return c.WriteMulticast(writeCtx, addr, data, opts...)
	}
	return c.WriteWithContext(writeCtx, addr, data)
}

// connWithin waits for the server to start serving and returns its connection,
// or an error once ctx ends or the server shuts down first.
func (s *Server) connWithin(ctx context.Context) (*coapNet.UDPConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("server doesn't serve connection: %w", err)
	}
	s.listenMutex.Lock()
	serverStartedChan := s.serverStartedChan
	s.listenMutex.Unlock()
	select {
	case <-serverStartedChan:
	case <-s.ctx.Done():
		return nil, s.closedError()
	case <-ctx.Done():
		return nil, fmt.Errorf("server doesn't serve connection: %w", ctx.Err())
	}
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	if s.listen == nil {
		// The server started serving and has stopped since; a server serves
		// once, so it will not serve again.
		return nil, s.closedError()
	}
	return s.listen, nil
}

// closedError returns an error that wraps ErrServerClosed and always
// context.Canceled: for compatibility, as the error wrapped context.Canceled
// before ErrServerClosed, and also when the server's context has not been
// canceled yet, since Stop marks the server stopped before it cancels the
// context. If the context ended with the deadline of the server's parent
// context, context.DeadlineExceeded is wrapped as well, so the error matches
// both context.Canceled and context.DeadlineExceeded.
func (s *Server) closedError() error {
	err := fmt.Errorf("discovery: %w: %w", ErrServerClosed, context.Canceled)
	if ctxErr := s.ctx.Err(); ctxErr != nil && !errors.Is(ctxErr, context.Canceled) {
		return fmt.Errorf("%w: %w", err, ctxErr)
	}
	return err
}

// serverClosedError returns err, also wrapping ErrServerClosed once the server
// has stopped or is stopping. Stop closes the socket before it cancels the
// server's context, so the stopped flag is checked as well. A failure that
// races with Stop is reported as a shutdown whatever its cause: the type of
// err cannot tell, since a multicast write to several interfaces does not
// keep the errors it joins, and err stays wrapped either way.
func (s *Server) serverClosedError(err error) error {
	s.listenMutex.Lock()
	stopped := s.stopped
	s.listenMutex.Unlock()
	if !stopped && s.ctx.Err() == nil {
		return err
	}
	return fmt.Errorf("%w: %w", err, s.closedError())
}

// multicastResponseHandler dispatches the responses to one discovery to its
// receiverFunc until it is closed or the listen or server context ends. Its
// zero value, with a receiverFunc set, is open; a nil context never ends. Its
// receiverFunc must not be nil.
type multicastResponseHandler struct {
	mutex        sync.Mutex
	closed       bool
	callbacks    sync.WaitGroup
	receiverFunc func(cc *client.Conn, resp *pool.Message)
	listen       context.Context
	server       context.Context
}

func (h *multicastResponseHandler) admits() bool {
	if h.closed {
		return false
	}
	for _, ctx := range []context.Context{h.listen, h.server} {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
	}
	return true
}

// handle calls receiverFunc for r and reports whether the handler took r: a
// closed handler, or one whose listen or server context has ended, does not.
func (h *multicastResponseHandler) handle(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) bool {
	h.mutex.Lock()
	if !h.admits() {
		h.mutex.Unlock()
		return false
	}
	h.callbacks.Add(1)
	h.mutex.Unlock()

	defer h.callbacks.Done()
	h.receiverFunc(w.Conn(), r)
	return true
}

// accepting reports whether the handler would take a response now: it is not
// closed and neither its listen nor its server context has ended.
func (h *multicastResponseHandler) accepting() bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return h.admits()
}

// isClosed reports whether close has been called.
func (h *multicastResponseHandler) isClosed() bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return h.closed
}

// close stops the handler from starting receiverFunc calls.
func (h *multicastResponseHandler) close() {
	h.mutex.Lock()
	h.closed = true
	h.mutex.Unlock()
}

// wait waits for the receiverFunc calls started before close to return.
func (h *multicastResponseHandler) wait() {
	h.callbacks.Wait()
}
