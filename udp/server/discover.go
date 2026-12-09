package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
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
// Discover returns as soon as ctx ends or the server shuts down. receiverFunc is
// not called for a response that arrives after that, but a call already in
// progress may still be running when Discover returns, so receiverFunc must not
// use anything the caller releases after Discover returns without
// synchronizing with it. DiscoverFor waits for such calls instead.
func (s *Server) Discover(ctx context.Context, address, path string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	return s.discover(ctx, address, path, receiverFunc, discoveryWait{}, opts...)
}

// DiscoverFor sends GET to a multicast or unicast address, as Discover does,
// and calls receiverFunc for the responses that arrive within duration, unless
// ctx ends or the server shuts down first. Before it returns, it waits for
// receiverFunc calls in progress to return, so receiverFunc is never called
// after DiscoverFor returns. Its return may therefore come after duration and
// after ctx ends: receiverFunc must return promptly, must not wait for the
// caller of DiscoverFor and must not take locks the caller holds.
func (s *Server) DiscoverFor(ctx context.Context, duration time.Duration, address, path string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	if duration <= 0 {
		return errInvalidDiscoveryDuration
	}
	return s.discover(ctx, address, path, receiverFunc, discoveryWait{duration: duration}, opts...)
}

func (s *Server) discover(ctx context.Context, address, path string, receiverFunc func(cc *client.Conn, resp *pool.Message), wait discoveryWait, opts ...coapNet.MulticastOption) error {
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
	return s.discoveryRequest(req, address, receiverFunc, wait, opts...)
}

// DiscoveryRequest sends request to multicast/unicast address and wait for responses until request timeouts or server shutdown.
// For unicast there is a difference against the Dial. The Dial is connection-oriented and it means that, if you send a request to an address, the peer must send the response from the same
// address where was request sent. For Discover it allows the client to send a response from another address where was request send.
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
//
// DiscoveryRequest returns as soon as the request's context ends or the server
// shuts down. receiverFunc is not called for a response that arrives after
// that, but a call already in progress may still be running when
// DiscoveryRequest returns, so receiverFunc must not use anything the caller
// releases after DiscoveryRequest returns without synchronizing with it.
// DiscoveryRequestFor waits for such calls instead.
func (s *Server) DiscoveryRequest(req *pool.Message, address string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	return s.discoveryRequest(req, address, receiverFunc, discoveryWait{}, opts...)
}

// DiscoveryRequestFor sends req to a multicast or unicast address, as
// DiscoveryRequest does, and calls receiverFunc for the responses that arrive
// within duration, unless the request's context ends or the server shuts down
// first. Before it returns, it waits for receiverFunc calls in progress to
// return, so receiverFunc is never called after DiscoveryRequestFor returns.
// Its return may therefore come after duration and after the request's
// context ends: receiverFunc must return promptly, must not wait for the
// caller of DiscoveryRequestFor and must not take locks the caller holds.
func (s *Server) DiscoveryRequestFor(req *pool.Message, duration time.Duration, address string, receiverFunc func(cc *client.Conn, resp *pool.Message), opts ...coapNet.MulticastOption) error {
	if duration <= 0 {
		return errInvalidDiscoveryDuration
	}
	return s.discoveryRequest(req, address, receiverFunc, discoveryWait{duration: duration}, opts...)
}

var errInvalidDiscoveryDuration = errors.New("discovery duration must be positive")

// discoveryWait selects how a discovery ends: with a zero duration, when the
// request's context ends, without waiting for receiverFunc calls in progress;
// with a positive one, also once duration has elapsed, after those calls have
// returned.
type discoveryWait struct {
	duration time.Duration
}

func (s *Server) discoveryRequest(req *pool.Message, address string, receiverFunc func(cc *client.Conn, resp *pool.Message), wait discoveryWait, opts ...coapNet.MulticastOption) error {
	token := req.Token()
	if len(token) == 0 {
		return errors.New("invalid token")
	}
	listen := req.Context()
	if wait.duration > 0 {
		var cancel context.CancelFunc
		listen, cancel = context.WithTimeout(listen, wait.duration)
		defer cancel()
	}
	c, err := s.connWithin(listen)
	if err != nil {
		return err
	}
	addr, err := net.ResolveUDPAddr(c.Network(), address)
	if err != nil {
		return fmt.Errorf("cannot resolve address: %w", err)
	}

	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return fmt.Errorf("cannot marshal req: %w", err)
	}
	handler := &multicastResponseHandler{receiverFunc: receiverFunc, listen: listen, server: s.ctx}
	// Claim the token before publishing req, so a colliding discovery cannot
	// replace or remove the request of the discovery that owns the token.
	if _, loaded := s.multicastHandler.LoadOrStore(token.Hash(), handler); loaded {
		return pkgErrors.ErrKeyAlreadyExists
	}
	s.multicastRequests.Store(token.Hash(), req)
	defer func() {
		// No receiverFunc call starts once the handler is closed. A Block2
		// transfer still in progress may send follow-up requests until req is
		// removed below; its result is dropped.
		handler.close()
		if wait.duration > 0 {
			handler.wait()
		}
		s.multicastRequests.Delete(token.Hash())
		_, _ = s.multicastHandler.LoadAndDelete(token.Hash())
	}()

	writeCtx, cancelWrite := writecontext.New(listen, s.ctx, s.cfg.WriteTimeout)
	if addr.IP.IsMulticast() {
		err = c.WriteMulticast(writeCtx, addr, data, opts...)
	} else {
		err = c.WriteWithContext(writeCtx, addr, data)
	}
	cancelWrite()
	if err != nil {
		return err
	}

	select {
	case <-listen.Done():
		return nil
	case <-s.ctx.Done():
		return fmt.Errorf("server was closed: %w", s.ctx.Err())
	}
}

// connWithin waits for the server to start serving, as conn does, but returns
// an error once ctx ends first.
func (s *Server) connWithin(ctx context.Context) (*coapNet.UDPConn, error) {
	s.listenMutex.Lock()
	serverStartedChan := s.serverStartedChan
	s.listenMutex.Unlock()
	select {
	case <-serverStartedChan:
	case <-s.ctx.Done():
	case <-ctx.Done():
		return nil, fmt.Errorf("server doesn't serve connection: %w", ctx.Err())
	}
	if c := s.conn(); c != nil {
		return c, nil
	}
	return nil, errors.New("server doesn't serve connection")
}

// multicastResponseHandler dispatches the responses to one discovery to its
// receiverFunc until it is closed or the listen or server context ends. Its
// zero value, with a receiverFunc set, is open; a nil context never ends.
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
	if h.receiverFunc != nil {
		h.receiverFunc(w.Conn(), r)
	}
	return true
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
