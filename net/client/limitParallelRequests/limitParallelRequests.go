package limitparallelrequests

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
// total and per endpoint (see endpointKey). It is a limit chosen by the
// application, not the congestion control of RFC 7252 §4.7: it counts
// requests by the resource endpoint they address, not by the peer, and does
// not implement NSTART.
type LimitParallelRequests struct {
	endpointLimit int64
	limit         *semaphore.Weighted
	do            DoFunc
	doObserve     DoObserveFunc
	// only one request can be processed by one endpoint
	endpointQueues *coapSync.Map[string, *endpointQueue]
}

// New creates new LimitParallelRequests. When limit, endpointLimit == 0, then limit is not used.
func New(limit, endpointLimit int64, do DoFunc, doObserve DoObserveFunc) *LimitParallelRequests {
	if limit <= 0 {
		limit = math.MaxInt64
	}
	if endpointLimit <= 0 {
		endpointLimit = math.MaxInt64
	}
	return &LimitParallelRequests{
		limit:          semaphore.NewWeighted(limit),
		endpointLimit:  endpointLimit,
		do:             do,
		doObserve:      doObserve,
		endpointQueues: coapSync.NewMap[string, *endpointQueue](),
	}
}

const (
	// defaultCoAPPort is the default port of the coap scheme (RFC 7252 §6.1).
	defaultCoAPPort = 5683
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

// canonicalProxyURI returns the Proxy-Uri without its query and fragment,
// i.e. everything from the first '?' or '#' on is dropped (RFC 3986 §3.4,
// §3.5): the query and fragment do not identify the endpoint.
func canonicalProxyURI(value []byte) []byte {
	if i := bytes.IndexAny(value, "?#"); i >= 0 {
		return value[:i]
	}
	return value
}

// endpointKey returns the key under which the per-endpoint parallel request
// limit is counted. It is built from the Uri-Host, Uri-Port, Uri-Path,
// Proxy-Uri and Proxy-Scheme options in the order they occur in opts (other
// options, including Uri-Query, are ignored). Each option is encoded as
// [2-byte option id][8-byte length][value], so distinct option sequences can
// never produce the same key.
//
// The values are canonicalized so that requests to the same endpoint share
// one key:
//   - Uri-Host is lowercased (ASCII only), because the host is
//     case-insensitive (RFC 3986 §3.2.2, RFC 7252 §6.4). IP literals are
//     unaffected.
//   - A valid Uri-Port (at most 2 bytes, RFC 7252 §5.10) is encoded as
//     a tag byte followed by the 2-byte big-endian port, so different
//     encodings of the same number (e.g. leading zeros) are equal. A Uri-Port
//     equal to the default coap port 5683 is treated as absent, because an
//     omitted Uri-Port means the default port (RFC 7252 §5.10.1, §6.4). The
//     coaps default port 5684 is not treated specially, because the scheme
//     is not known here.
//   - An invalid Uri-Port (longer than 2 bytes) is encoded as its raw bytes
//     behind a different tag byte, so it never collides with a valid port nor
//     with another invalid value.
//   - The query and fragment of Proxy-Uri are dropped, so requests that
//     differ only in the query share the endpoint key.
func endpointKey(opts message.Options) string {
	var key []byte
	for _, opt := range opts {
		switch opt.ID {
		case message.URIPort:
			port, _, err := message.DecodeUint32(opt.Value)
			if err != nil || len(opt.Value) > maxURIPortLen || port > math.MaxUint16 {
				key = appendEndpointKeyPart(key, opt.ID, []byte{uriPortInvalid}, opt.Value)
				continue
			}
			if port == defaultCoAPPort {
				continue
			}
			var canonicalPort [2]byte
			binary.BigEndian.PutUint16(canonicalPort[:], uint16(port))
			key = appendEndpointKeyPart(key, opt.ID, []byte{uriPortValid}, canonicalPort[:])
		case message.URIHost:
			key = appendEndpointKeyPart(key, opt.ID, asciiToLower(opt.Value))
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
	endpointLimitKey := endpointKey(req.Options())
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
	endpointLimitKey := endpointKey(req.Options())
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
