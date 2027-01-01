package limitparallelrequests

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"golang.org/x/sync/semaphore"
)

// ErrTokenlessObserve indicates that a tokenless request cannot register an observation.
var ErrTokenlessObserve = errors.New("tokenless requests cannot register an observation")

type (
	DoFunc        = func(req *pool.Message) (*pool.Message, error)
	DoObserveFunc = func(req *pool.Message, observeFunc func(req *pool.Message)) (Observation, error)
)

type Observation = interface {
	Cancel(ctx context.Context, opts ...message.Option) error
	Canceled() bool
}

type endpointQueue struct {
	processedCounter int64
	// waiters holds the *endpointWaiter of requests waiting for a slot, in order.
	waiters list.List
}

// endpointWaiter is a request waiting for an endpoint slot. Its fields are
// guarded by the endpointQueues lock: they are accessed only inside its
// callbacks.
type endpointWaiter struct {
	ready   chan struct{}
	element *list.Element
	granted bool
}

func (w *endpointWaiter) grant() {
	w.granted = true
	close(w.ready)
}

// LimitParallelRequests limits how many requests a connection runs at once, in
// total and per target (see endpointKey). It is a limit chosen by the
// application, not the congestion control of RFC 7252 §4.7: it counts
// requests by the target resource they address, not by the peer, and does
// not implement NSTART.
type LimitParallelRequests struct {
	endpointLimit int64
	limit         *semaphore.Weighted
	do            DoFunc
	doObserve     DoObserveFunc
	destination   func() net.Addr
	beforeWait    func() (afterWait func())
	// requests of each target, at most endpointLimit of them processed at once
	endpointQueues *coapSync.Map[string, *endpointQueue]
}

// Option configures LimitParallelRequests.
type Option func(*LimitParallelRequests)

// WithDestination sets the function that returns the destination address of
// the requests, i.e. the remote address of the connection. An absent Uri-Host
// or Uri-Port means the destination IP address or port (RFC 7252 §5.10.1), so
// with it a Uri-Host or Uri-Port equal to the destination counts as absent.
func WithDestination(destination func() net.Addr) Option {
	return func(c *LimitParallelRequests) {
		c.destination = destination
	}
}

// WithBeforeWait sets a function that is called before a request waits for
// a slot of a limit, once per request and only when no slot is free. The
// afterWait function it returns is called once the request stops waiting.
// A request sent from a callback of a received message, such as a handler or
// an Observe callback, may wait there for a request whose response that
// callback holds up, so beforeWait is meant to hand the reading of received
// messages over to another goroutine first.
func WithBeforeWait(beforeWait func() (afterWait func())) Option {
	return func(c *LimitParallelRequests) {
		c.beforeWait = beforeWait
	}
}

// waitHandOff calls beforeWait before the first wait of a request and its
// afterWait once the request stops waiting.
type waitHandOff struct {
	beforeWait func() (afterWait func())
	afterWait  func()
}

func (h *waitHandOff) wait() {
	if h.beforeWait == nil || h.afterWait != nil {
		return
	}
	h.afterWait = h.beforeWait()
	if h.afterWait == nil {
		h.afterWait = func() {
			// No hand-off happened, so there is nothing to undo after the wait;
			// the non-nil value marks the wait as already handled.
		}
	}
}

func (h *waitHandOff) done() {
	if h.afterWait != nil {
		h.afterWait()
		h.beforeWait = nil
	}
}

// acquire gets an endpoint slot for endpointLimitKey and a slot of the
// limit. On success the caller must release both.
func (c *LimitParallelRequests) acquire(ctx context.Context, endpointLimitKey string) (endpointErr, limitErr error) {
	h := waitHandOff{beforeWait: c.beforeWait}
	defer h.done()
	if err := c.acquireEndpoint(ctx, endpointLimitKey, h.wait); err != nil {
		return err, nil
	}
	// As Acquire does, fail a done context even when a slot is free.
	if err := ctx.Err(); err != nil {
		c.releaseEndpoint(endpointLimitKey)
		return nil, err
	}
	if !c.limit.TryAcquire(1) {
		h.wait()
		if err := c.limit.Acquire(ctx, 1); err != nil {
			c.releaseEndpoint(endpointLimitKey)
			return nil, err
		}
	}
	return nil, nil
}

// New creates new LimitParallelRequests. When limit or endpointLimit is <= 0,
// that limit is not used.
func New(limit, endpointLimit int64, do DoFunc, doObserve DoObserveFunc, opts ...Option) *LimitParallelRequests {
	if limit <= 0 {
		limit = math.MaxInt64
	}
	if endpointLimit <= 0 {
		endpointLimit = math.MaxInt64
	}
	c := &LimitParallelRequests{
		limit:          semaphore.NewWeighted(limit),
		endpointLimit:  endpointLimit,
		do:             do,
		doObserve:      doObserve,
		endpointQueues: coapSync.NewMap[string, *endpointQueue](),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

const (
	// maxURIPortLen is the maximal length of the Uri-Port option value (RFC 7252 §5.10).
	maxURIPortLen = 2

	uriPortValid   byte = 0
	uriPortInvalid byte = 1
)

func appendEndpointKeyPart(key []byte, id message.OptionID, value ...[]byte) []byte {
	var header [10]byte
	var length int
	for _, v := range value {
		length += len(v)
	}
	binary.BigEndian.PutUint16(header[:2], uint16(id))
	binary.BigEndian.PutUint64(header[2:], uint64(length))
	key = append(key, header[:]...)
	for _, v := range value {
		key = append(key, v...)
	}
	return key
}

// asciiToLower returns a copy of value with ASCII upper-case letters mapped to
// lower case. Other bytes, including non-ASCII UTF-8 sequences, are kept as is.
func asciiToLower(value []byte) []byte {
	lower := make([]byte, len(value))
	for i, c := range value {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	return lower
}

// parseIPHost returns the IP address of a host that is an IPv4 address or an
// IP-literal in brackets (RFC 3986 §3.2.2). The zone of an IPv6 address
// (RFC 6874) is kept as it is: it names an interface, and its case matters.
func parseIPHost(host string) (netip.Addr, bool) {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	if addr.Zone() != "" {
		return addr, true
	}
	return addr.Unmap(), true
}

// canonicalHost returns host in lower case and an IP host in its text form of
// RFC 5952, as RFC 7252 §6.3 recommends.
func canonicalHost(host []byte) []byte {
	if addr, ok := parseIPHost(string(host)); ok {
		return []byte(addr.String())
	}
	return asciiToLower(host)
}

// defaultSchemePorts are the default ports of the CoAP URI schemes (RFC 7252
// §6.1, §6.2, RFC 8323 §8).
var defaultSchemePorts = map[string]string{
	"coap":      "5683",
	"coaps":     "5684",
	"coap+tcp":  "5683",
	"coaps+tcp": "5684",
	"coap+ws":   "80",
	"coaps+ws":  "443",
}

// canonicalProxyURI returns the Proxy-Uri normalized as RFC 7252 §6.3 says:
// the scheme and host in lower case, an IP host in the form of RFC 5952,
// the port without leading zeros and omitted when it is the default port of
// the scheme, the percent-encodings of the path in upper case and "/" for an
// empty path. A path with characters that a URI does not allow, such as
// non-ASCII ones, gets the key of its percent-encoded form. The query is
// dropped, as Uri-Query is, so the limit counts
// requests by the resource path; a fragment is dropped as well, because an
// absolute-URI has none (RFC 7252 §5.10.2). A value that is not an absolute
// URI, or one with an IPvFuture host that url.Parse rejects, is only stripped
// of its query and fragment.
//
// The normalization is not complete, so a request can still get another key
// than an equivalent one: percent-encoded unreserved characters and dot
// segments of the path are kept (RFC 3986 §6.2.2.2, §6.2.2.3), and a Proxy-Uri
// is not decomposed into the Proxy-Scheme and Uri-* options of the same
// target (RFC 7252 §6.4).
func canonicalProxyURI(value []byte) []byte {
	if i := bytes.IndexAny(value, "?#"); i >= 0 {
		value = value[:i]
	}
	u, err := url.Parse(string(value))
	if err != nil || u.Scheme == "" || u.Opaque != "" || u.User != nil {
		return value
	}
	scheme := u.Scheme // url.Parse returns the scheme in lower case
	port := u.Port()
	if n, err := strconv.ParseUint(port, 10, 16); err == nil {
		port = strconv.FormatUint(n, 10)
	}
	if port == defaultSchemePorts[scheme] {
		port = ""
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() == "" {
			// An IPv4-mapped address with a zone stays an IPv6 address.
			addr = addr.Unmap()
		}
		host = addr.String()
		if addr.Is6() {
			// An IPv6 address, with its zone if any (RFC 6874).
			host = "[" + strings.ReplaceAll(host, "%", "%25") + "]"
		}
	} else {
		host = strings.ToLower(host)
	}
	if port != "" {
		host += ":" + port
	}
	path := upperPercentEncoding(escapedPath(u))
	if path == "" {
		path = "/"
	}
	return []byte(scheme + "://" + host + path)
}

// escapedPath returns the path of u as received, with the characters that a
// URI does not allow percent-encoded. With such a character u.EscapedPath
// encodes the decoded path again, and a %2F becomes a separator.
func escapedPath(u *url.URL) string {
	if u.RawPath == "" {
		return u.EscapedPath()
	}
	path := make([]byte, 0, len(u.RawPath))
	for _, c := range []byte(u.RawPath) {
		if c >= 0x80 || strings.IndexByte(" \"<>[\\]^`{|}", c) >= 0 {
			path = fmt.Appendf(path, "%%%02X", c)
		} else {
			path = append(path, c)
		}
	}
	return string(path)
}

// upperPercentEncoding returns path with the hexadecimal digits of its
// percent-encodings in upper case (RFC 3986 §6.2.2.1).
func upperPercentEncoding(path string) string {
	b := []byte(path)
	for i := 0; i+2 < len(b); i++ {
		if b[i] != '%' {
			continue
		}
		for j := i + 1; j <= i+2; j++ {
			if 'a' <= b[j] && b[j] <= 'f' {
				b[j] -= 'a' - 'A'
			}
		}
		i += 2
	}
	return string(b)
}

// destinationAddrPort returns the IP address and port of the request
// destination, or false when they are not known.
func (c *LimitParallelRequests) destinationAddrPort() (netip.AddrPort, bool) {
	if c.destination == nil {
		return netip.AddrPort{}, false
	}
	var addrPort netip.AddrPort
	switch addr := c.destination().(type) {
	case *net.UDPAddr:
		addrPort = addr.AddrPort()
	case *net.TCPAddr:
		addrPort = addr.AddrPort()
	case nil:
		return netip.AddrPort{}, false
	default:
		var err error
		if addrPort, err = netip.ParseAddrPort(addr.String()); err != nil {
			return netip.AddrPort{}, false
		}
	}
	if !addrPort.IsValid() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addrPort.Addr().Unmap().WithZone(""), addrPort.Port()), true
}

func (c *LimitParallelRequests) endpointKey(opts message.Options) string {
	destination, _ := c.destinationAddrPort()
	return endpointKey(opts, destination)
}

// endpointKey returns the key under which the per-target parallel request
// limit is counted. It is built from the Uri-Host, Uri-Port, Uri-Path,
// Proxy-Uri and Proxy-Scheme options in the order they occur in opts (other
// options, including Uri-Query, are ignored). Each option is encoded as
// [2-byte option id][8-byte length][value], so distinct option sequences can
// never produce the same key.
//
// The values are canonicalized so that requests to the same target share
// one key:
//   - Uri-Host is lowercased (ASCII only), because the host is
//     case-insensitive (RFC 7252 §6.3), and an IP host is written in the form
//     of RFC 5952. A Uri-Host equal to the destination IP address is treated
//     as absent, because that is its default value (RFC 7252 §5.10.1).
//   - A valid Uri-Port (at most 2 bytes, RFC 7252 §5.10) is encoded as
//     a tag byte followed by the 2-byte big-endian port, so different
//     encodings of the same number (e.g. leading zeros) are equal. A Uri-Port
//     equal to the destination port is treated as absent, because that is its
//     default value (RFC 7252 §5.10.1).
//   - An invalid Uri-Port (longer than 2 bytes) is encoded as its raw bytes
//     behind a different tag byte, so it never collides with a valid port nor
//     with another invalid value.
//   - Proxy-Scheme is lowercased (ASCII only).
//   - Proxy-Uri is normalized by canonicalProxyURI.
//
// A zero destination is not known, so no Uri-Host or Uri-Port is treated as
// absent.
func endpointKey(opts message.Options, destination netip.AddrPort) string {
	var key []byte
	for _, opt := range opts {
		switch opt.ID {
		case message.URIPort:
			key = appendURIPortKey(key, opt, destination)
		case message.URIHost:
			key = appendURIHostKey(key, opt, destination)
		case message.ProxyURI:
			key = appendEndpointKeyPart(key, opt.ID, canonicalProxyURI(opt.Value))
		case message.ProxyScheme:
			// The scheme is case-insensitive (RFC 3986 §3.1).
			key = appendEndpointKeyPart(key, opt.ID, asciiToLower(opt.Value))
		case message.URIPath:
			key = appendEndpointKeyPart(key, opt.ID, opt.Value)
		}
	}
	return string(key)
}

func appendURIPortKey(key []byte, opt message.Option, destination netip.AddrPort) []byte {
	value, _, err := message.DecodeUint32(opt.Value)
	var port uint16
	if err == nil && len(opt.Value) <= maxURIPortLen {
		port, err = coapMath.SafeCastTo[uint16](value)
	}
	if err != nil || len(opt.Value) > maxURIPortLen {
		return appendEndpointKeyPart(key, opt.ID, []byte{uriPortInvalid}, opt.Value)
	}
	if destination.IsValid() && port == destination.Port() {
		return key
	}
	var canonicalPort [2]byte
	binary.BigEndian.PutUint16(canonicalPort[:], port)
	return appendEndpointKeyPart(key, opt.ID, []byte{uriPortValid}, canonicalPort[:])
}

func appendURIHostKey(key []byte, opt message.Option, destination netip.AddrPort) []byte {
	if addr, ok := parseIPHost(string(opt.Value)); ok && destination.IsValid() && addr == destination.Addr() {
		return key
	}
	return appendEndpointKeyPart(key, opt.ID, canonicalHost(opt.Value))
}

func (c *LimitParallelRequests) acquireEndpoint(ctx context.Context, endpointLimitKey string, beforeWait func()) error {
	waiter := &endpointWaiter{ready: make(chan struct{})} // ready is closed when the request gets a slot
	_, _ = c.endpointQueues.LoadOrStoreWithFunc(endpointLimitKey, func(value *endpointQueue) *endpointQueue {
		if value.processedCounter < c.endpointLimit {
			value.processedCounter++
			waiter.grant()
			return value
		}
		waiter.element = value.waiters.PushBack(waiter)
		return value
	}, func() *endpointQueue {
		waiter.grant()
		return &endpointQueue{
			processedCounter: 1,
		}
	})
	select {
	case <-waiter.ready:
	default:
		// only a request that has to wait hands the reader over
		beforeWait()
	}
	select {
	case <-ctx.Done():
		if !c.dequeueEndpoint(endpointLimitKey, waiter) {
			c.releaseEndpoint(endpointLimitKey)
		}
		return ctx.Err()
	case <-waiter.ready:
		return nil
	}
}

// dequeueEndpoint removes a waiter that has not got a slot yet and reports
// whether it did. It returns false when the waiter already holds a slot,
// granted at once or by releaseEndpoint; the caller must then release it.
func (c *LimitParallelRequests) dequeueEndpoint(endpointLimitKey string, waiter *endpointWaiter) bool {
	dequeued := false
	_, _ = c.endpointQueues.ReplaceWithFunc(endpointLimitKey, func(oldValue *endpointQueue, oldLoaded bool) (newValue *endpointQueue, doDelete bool) {
		if !oldLoaded {
			return nil, true
		}
		if !waiter.granted {
			oldValue.waiters.Remove(waiter.element)
			waiter.element = nil
			dequeued = true
		}
		return oldValue, false
	})
	return dequeued
}

func (c *LimitParallelRequests) releaseEndpoint(endpointLimitKey string) {
	_, _ = c.endpointQueues.ReplaceWithFunc(endpointLimitKey, func(oldValue *endpointQueue, oldLoaded bool) (newValue *endpointQueue, doDelete bool) {
		if !oldLoaded {
			return nil, true
		}
		for front := oldValue.waiters.Front(); front != nil; front = oldValue.waiters.Front() {
			oldValue.waiters.Remove(front)
			if waiter, ok := front.Value.(*endpointWaiter); ok {
				// The slot passes to the first waiter; processedCounter stays.
				waiter.element = nil
				waiter.grant()
				return oldValue, false
			}
		}
		oldValue.processedCounter--
		if oldValue.processedCounter == 0 {
			return nil, true
		}
		return oldValue, false
	})
}

// Do sends a request and returns its response. Set the request token to nil to
// send a tokenless request. Only one such request can be outstanding per
// connection because its response cannot be correlated by token.
// If a tokenless request may have been sent but fails without a response,
// further tokenless requests are blocked to prevent late-response miscorrelation. Recreate the connection
// to unblock tokenless requests; token-based requests remain usable.
// A tokenless request cannot register an observation (ErrTokenlessObserve):
// set a token, or use DoObserve, which requires one.
func (c *LimitParallelRequests) Do(req *pool.Message) (*pool.Message, error) {
	if err := ValidateTokenlessObserve(req); err != nil {
		return nil, err
	}
	endpointLimitKey := c.endpointKey(req.Options())
	if endpointErr, limitErr := c.acquire(req.Context(), endpointLimitKey); endpointErr != nil {
		return nil, fmt.Errorf("cannot process request %v for client endpoint limit: %w", req, endpointErr)
	} else if limitErr != nil {
		return nil, fmt.Errorf("cannot process request %v for client limit: %w", req, limitErr)
	}
	defer c.releaseEndpoint(endpointLimitKey)
	defer c.limit.Release(1)
	return c.do(req)
}

// ValidateTokenlessObserve returns ErrTokenlessObserve when req has no token
// and an Observe option other than a single deregistration (Observe 1, RFC 7641
// section 3.6). The response to such a request could not be told apart from a
// notification of the observation it registers.
func ValidateTokenlessObserve(req *pool.Message) error {
	if len(req.Token()) != 0 {
		return nil
	}
	options := req.Options()
	first, last, err := options.Find(message.Observe)
	if errors.Is(err, message.ErrOptionNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTokenlessObserve, err)
	}
	if last-first != 1 {
		return fmt.Errorf("%w: more than one Observe option", ErrTokenlessObserve)
	}
	if len(options[first].Value) > 3 {
		return fmt.Errorf("%w: invalid Observe option", ErrTokenlessObserve)
	}
	observe, _, err := message.DecodeUint32(options[first].Value)
	if err != nil {
		return fmt.Errorf("%w: invalid Observe option: %w", ErrTokenlessObserve, err)
	}
	if observe != 1 {
		return fmt.Errorf("%w: Observe %v", ErrTokenlessObserve, observe)
	}
	return nil
}

func (c *LimitParallelRequests) DoObserve(req *pool.Message, observeFunc func(req *pool.Message)) (Observation, error) {
	if len(req.Token()) == 0 {
		return nil, ErrTokenlessObserve
	}
	endpointLimitKey := c.endpointKey(req.Options())
	if endpointErr, limitErr := c.acquire(req.Context(), endpointLimitKey); endpointErr != nil {
		return nil, fmt.Errorf("cannot process observe request %v for client endpoint limit: %w", req, endpointErr)
	} else if limitErr != nil {
		return nil, fmt.Errorf("cannot process observe request %v for client limit: %w", req, limitErr)
	}
	defer c.releaseEndpoint(endpointLimitKey)
	defer c.limit.Release(1)
	return c.doObserve(req, observeFunc)
}
