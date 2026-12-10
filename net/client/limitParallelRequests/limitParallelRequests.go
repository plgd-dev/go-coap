package limitparallelrequests

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"golang.org/x/sync/semaphore"
)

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
	orderedRequest   []chan struct{}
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
// IP-literal in brackets (RFC 3986 §3.2.2).
func parseIPHost(host string) (netip.Addr, bool) {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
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
// the scheme and host in lower case, without the default port of the scheme
// and with "/" for an empty path. The query is dropped, as Uri-Query is, so the
// limit counts requests by the resource path; a fragment is dropped as well,
// because an absolute-URI has none (RFC 7252 §5.10.2). A value that is not an
// absolute URI is only stripped of its query and fragment.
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
	if port == defaultSchemePorts[scheme] {
		port = ""
	}
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		host = addr.Unmap().String()
		if addr.Is6() && !addr.Is4In6() {
			host = "[" + host + "]"
		}
	}
	if port != "" {
		host += ":" + port
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return []byte(scheme + "://" + host + path)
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
//   - Proxy-Uri is normalized by canonicalProxyURI.
//
// A zero destination is not known, so no Uri-Host or Uri-Port is treated as
// absent.
func endpointKey(opts message.Options, destination netip.AddrPort) string {
	var key []byte
	for _, opt := range opts {
		switch opt.ID {
		case message.URIPort:
			value, _, err := message.DecodeUint32(opt.Value)
			var port uint16
			if err == nil && len(opt.Value) <= maxURIPortLen {
				port, err = coapMath.SafeCastTo[uint16](value)
			}
			if err != nil || len(opt.Value) > maxURIPortLen {
				key = appendEndpointKeyPart(key, opt.ID, []byte{uriPortInvalid}, opt.Value)
				continue
			}
			if destination.IsValid() && port == destination.Port() {
				continue
			}
			var canonicalPort [2]byte
			binary.BigEndian.PutUint16(canonicalPort[:], port)
			key = appendEndpointKeyPart(key, opt.ID, []byte{uriPortValid}, canonicalPort[:])
		case message.URIHost:
			if addr, ok := parseIPHost(string(opt.Value)); ok && destination.IsValid() && addr == destination.Addr() {
				continue
			}
			key = appendEndpointKeyPart(key, opt.ID, canonicalHost(opt.Value))
		case message.ProxyURI:
			key = appendEndpointKeyPart(key, opt.ID, canonicalProxyURI(opt.Value))
		case message.URIPath, message.ProxyScheme:
			key = appendEndpointKeyPart(key, opt.ID, opt.Value)
		}
	}
	return string(key)
}

func (c *LimitParallelRequests) acquireEndpoint(ctx context.Context, endpointLimitKey string) error {
	reqChan := make(chan struct{}) // channel is closed when request can be processed by releaseEndpoint
	_, _ = c.endpointQueues.LoadOrStoreWithFunc(endpointLimitKey, func(value *endpointQueue) *endpointQueue {
		if value.processedCounter < c.endpointLimit {
			close(reqChan)
			value.processedCounter++
			return value
		}
		value.orderedRequest = append(value.orderedRequest, reqChan)
		return value
	}, func() *endpointQueue {
		close(reqChan)
		return &endpointQueue{
			processedCounter: 1,
		}
	})
	select {
	case <-ctx.Done():
		c.releaseEndpoint(endpointLimitKey)
		return ctx.Err()
	case <-reqChan:
		return nil
	}
}

func (c *LimitParallelRequests) releaseEndpoint(endpointLimitKey string) {
	_, _ = c.endpointQueues.ReplaceWithFunc(endpointLimitKey, func(oldValue *endpointQueue, oldLoaded bool) (newValue *endpointQueue, doDelete bool) {
		if oldLoaded {
			if len(oldValue.orderedRequest) > 0 {
				reqChan := oldValue.orderedRequest[0]
				oldValue.orderedRequest = oldValue.orderedRequest[1:]
				close(reqChan)
			} else {
				oldValue.processedCounter--
				if oldValue.processedCounter == 0 {
					return nil, true
				}
			}
			return oldValue, false
		}
		return nil, true
	})
}

// Do sends a request and returns its response. Set the request token to nil to
// send a tokenless request. Only one such request can be outstanding per
// connection because its response cannot be correlated by token.
// If a tokenless request may have been sent but fails without a response,
// further tokenless requests are blocked to prevent late-response miscorrelation. Recreate the connection
// to unblock tokenless requests; token-based requests remain usable.
func (c *LimitParallelRequests) Do(req *pool.Message) (*pool.Message, error) {
	endpointLimitKey := c.endpointKey(req.Options())
	if err := c.acquireEndpoint(req.Context(), endpointLimitKey); err != nil {
		return nil, fmt.Errorf("cannot process request %v for client endpoint limit: %w", req, err)
	}
	defer c.releaseEndpoint(endpointLimitKey)
	if err := c.limit.Acquire(req.Context(), 1); err != nil {
		return nil, fmt.Errorf("cannot process request %v for client limit: %w", req, err)
	}
	defer c.limit.Release(1)
	return c.do(req)
}

func (c *LimitParallelRequests) DoObserve(req *pool.Message, observeFunc func(req *pool.Message)) (Observation, error) {
	endpointLimitKey := c.endpointKey(req.Options())
	if err := c.acquireEndpoint(req.Context(), endpointLimitKey); err != nil {
		return nil, fmt.Errorf("cannot process observe request %v for client endpoint limit: %w", req, err)
	}
	defer c.releaseEndpoint(endpointLimitKey)
	err := c.limit.Acquire(req.Context(), 1)
	if err != nil {
		return nil, fmt.Errorf("cannot process observe request %v for client limit: %w", req, err)
	}
	defer c.limit.Release(1)
	return c.doObserve(req, observeFunc)
}
