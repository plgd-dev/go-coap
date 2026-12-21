package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// TestOSCOREHookErrorResponseRetain: the response an IncomingRequestHook
// attaches with Retain is repeated to a retransmission of a Confirmable
// request without running the hook again, also when its first write failed,
// and a duplicate of a Non-confirmable request is ignored. When the response
// cache does not keep it, a retransmission gets none, and the hook does not
// run again. A response without Retain is not kept, so a retransmission runs
// the hook again.
func TestOSCOREHookErrorResponseRetain(t *testing.T) {
	for _, test := range []struct {
		name     string
		retain   bool
		typ      message.Type
		writeErr error
		cache    MessageCache
		// staleResponse is a response that another exchange left in the
		// cache under the Message ID of the request.
		staleResponse bool
		// replacedResponse is a response that another exchange stores
		// under the Message ID of the request after the cache dropped its
		// response, before the copy arrives.
		replacedResponse bool
		// groupCopy sends the copy of the request to a multicast address.
		groupCopy bool
		wantCalls int32
		// wantWritten is the number of responses written, the last of them
		// to the second request.
		wantWritten int
	}{
		{name: "retain", retain: true, typ: message.Confirmable, wantCalls: 1, wantWritten: 2},
		{name: "retain after a failed write", retain: true, typ: message.Confirmable, writeErr: errors.New("cannot write"), wantCalls: 1, wantWritten: 1},
		{name: "retain non-confirmable", retain: true, typ: message.NonConfirmable, wantCalls: 1, wantWritten: 1},
		{name: "retain not kept by the cache", retain: true, typ: message.Confirmable, cache: discardingResponseCache{}, wantCalls: 1, wantWritten: 1},
		{name: "retain with a response replaced in the cache", retain: true, typ: message.Confirmable, cache: newReplacingCache(), replacedResponse: true, wantCalls: 1, wantWritten: 1},
		{name: "retain with a cache that fails to load once", retain: true, typ: message.Confirmable, cache: newLoadFailingOnceCache(), wantCalls: 1, wantWritten: 2},
		{name: "retain with a copy sent to a group", retain: true, typ: message.Confirmable, groupCopy: true, wantCalls: 1, wantWritten: 1},
		{name: "retain with a stale cached response", retain: true, typ: message.Confirmable, staleResponse: true, wantCalls: 1, wantWritten: 1},
		{name: "retain with a cache that fails to store", retain: true, typ: message.Confirmable, cache: storeFailingCache{}, wantCalls: 1, wantWritten: 1},
		{name: "retain not kept by the cache after a failed write", retain: true, typ: message.Confirmable, writeErr: errors.New("cannot write"), cache: discardingResponseCache{}, wantCalls: 1, wantWritten: 0},
		{name: "no retain", typ: message.Confirmable, wantCalls: 2, wantWritten: 2},
		{name: "no retain after a failed write", typ: message.Confirmable, writeErr: errors.New("cannot write"), wantCalls: 2, wantWritten: 1},
		{name: "no retain non-confirmable", typ: message.NonConfirmable, wantCalls: 2, wantWritten: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				IncomingRequestHook: func(*oscore.Processor, message.Message) (message.Message, error) {
					calls.Add(1)
					return message.Message{}, oscore.WithErrorResponse(errors.New("rejected"), oscore.ErrorResponse{
						Code:    codes.BadRequest,
						Payload: []byte{0x01},
						Retain:  test.retain,
					})
				},
			})
			require.NoError(t, err)
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.Errors = func(error) {}
			var opts []Option
			if test.cache != nil {
				opts = append(opts, WithResponseMessageCache(test.cache))
			}
			cc := NewConnWithOpts(session, &cfg, opts...)
			defer cc.Close()
			if test.staleResponse {
				storeStaleResponse(t, cc, 0x2345)
			}

			value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: []byte{1}, SenderIDSet: true}.MarshalBinary()
			require.NoError(t, err)
			request := message.Message{
				Code: codes.POST, Type: test.typ, MessageID: 0x2345, Token: message.Token{0x48},
				Options: message.Options{{ID: message.OSCORE, Value: value}},
				Payload: []byte{0xaa, 0xbb},
			}
			wire := pool.NewMessage(context.Background())
			wire.SetMessage(request)
			datagram, err := wire.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			process := func(dst net.IP) {
				t.Helper()
				req := cc.AcquireMessage(context.Background())
				req.SetMessage(request)
				if dst != nil {
					req.SetControlMessage(&coapNet.ControlMessage{Dst: dst})
				}
				handled, _ := cc.processIncomingOSCORERequest(req, datagram)
				cc.ReleaseMessage(req)
				require.True(t, handled)
			}

			session.setWriteError(test.writeErr)
			process(nil)
			session.setWriteError(nil)
			if test.replacedResponse {
				storeStaleResponse(t, cc, 0x2345)
			}
			var copyDst net.IP
			if test.groupCopy {
				copyDst = net.IPv4(224, 0, 1, 187)
			}
			process(copyDst)
			require.Equal(t, test.wantCalls, calls.Load())
			require.Equal(t, test.wantWritten, session.writtenCount())
			if test.wantWritten == 0 {
				return
			}
			response := session.lastWritten()
			require.NotNil(t, response)
			require.Equal(t, codes.BadRequest, response.Code())
			if test.typ == message.Confirmable {
				require.Equal(t, message.Acknowledgement, response.Type())
				require.Equal(t, int32(0x2345), response.MessageID())
			} else {
				require.Equal(t, message.NonConfirmable, response.Type())
			}
		})
	}
}

// TestOSCORECombinedRequestFailureRetained: when the OSCORE processing of a
// request fails after the IncomingRequestHook processed its EDHOC option, a
// retransmission of a Confirmable request gets the same response, or none as
// the first or when the response cache does not keep it, and a duplicate of a
// Non-confirmable request is ignored, without running the hook again. A
// request without the EDHOC option runs it again.
func TestOSCORECombinedRequestFailureRetained(t *testing.T) {
	for _, test := range []struct {
		name           string
		typ            message.Type
		edhocOption    bool
		errorResponses bool
		cache          MessageCache
		// staleResponse is a response that another exchange left in the
		// cache under the Message ID of the request.
		staleResponse bool
		// groupCopy sends the copy of the request to a multicast address.
		groupCopy   bool
		wantCalls   int32
		wantWritten int
	}{
		{name: "confirmable with a copy sent to a group", typ: message.Confirmable, edhocOption: true, errorResponses: true, groupCopy: true, wantCalls: 1, wantWritten: 2},
		{name: "confirmable without a response and a stale cached one", typ: message.Confirmable, edhocOption: true, staleResponse: true, wantCalls: 1, wantWritten: 0},
		{name: "confirmable", typ: message.Confirmable, edhocOption: true, errorResponses: true, wantCalls: 1, wantWritten: 2},
		{name: "confirmable not kept by the cache", typ: message.Confirmable, edhocOption: true, errorResponses: true, cache: discardingResponseCache{}, wantCalls: 1, wantWritten: 1},
		{name: "confirmable without a response", typ: message.Confirmable, edhocOption: true, wantCalls: 1, wantWritten: 0},
		{name: "non-confirmable", typ: message.NonConfirmable, edhocOption: true, errorResponses: true, wantCalls: 1, wantWritten: 0},
		{name: "without the EDHOC option", typ: message.Confirmable, errorResponses: true, wantCalls: 2, wantWritten: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				IncomingRequestHook: func(_ *oscore.Processor, request message.Message) (message.Message, error) {
					calls.Add(1)
					request.Options = request.Options.Remove(message.EDHOC)
					return request, nil
				},
			})
			require.NoError(t, err)
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.OSCOREErrorResponses = test.errorResponses
			cfg.Errors = func(error) {}
			var opts []Option
			if test.cache != nil {
				opts = append(opts, WithResponseMessageCache(test.cache))
			}
			cc := NewConnWithOpts(session, &cfg, opts...)
			defer cc.Close()
			if test.staleResponse {
				storeStaleResponse(t, cc, 0x2346)
			}

			value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: []byte{1}, SenderIDSet: true}.MarshalBinary()
			require.NoError(t, err)
			options := message.Options{{ID: message.OSCORE, Value: value}}
			if test.edhocOption {
				options = append(options, message.Option{ID: message.EDHOC})
			}
			request := message.Message{
				Code: codes.POST, Type: test.typ, MessageID: 0x2346, Token: message.Token{0x49},
				Options: options, Payload: []byte{0xaa, 0xbb},
			}
			wire := pool.NewMessage(context.Background())
			wire.SetMessage(request)
			datagram, err := wire.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			for i := range 2 {
				req := cc.AcquireMessage(context.Background())
				req.SetMessage(request)
				if i == 1 && test.groupCopy {
					req.SetControlMessage(&coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187)})
				}
				_, _ = cc.processIncomingOSCORERequest(req, datagram)
				cc.ReleaseMessage(req)
			}
			require.Equal(t, test.wantCalls, calls.Load())
			require.Equal(t, test.wantWritten, session.writtenCount())
			if test.wantWritten > 0 {
				require.Equal(t, codes.Unauthorized, session.lastWritten().Code())
			}
		})
	}
}

// storeFailingCache fails to store any response.
type storeFailingCache struct{}

func (storeFailingCache) Load(string, *pool.Message) (bool, error) { return false, nil }

func (storeFailingCache) Store(string, *pool.Message) error { return errors.New("cannot store") }

func (storeFailingCache) CheckExpirations(time.Time) {}

// loadFailingOnceCache fails to read its first response back, as a cache
// that cannot be reached for a moment does.
type loadFailingOnceCache struct {
	*replacingCache
	failed atomic.Bool
}

func newLoadFailingOnceCache() *loadFailingOnceCache {
	return &loadFailingOnceCache{replacingCache: newReplacingCache()}
}

func (c *loadFailingOnceCache) Load(key string, msg *pool.Message) (bool, error) {
	if !c.failed.Swap(true) {
		return false, errors.New("cannot load")
	}
	return c.replacingCache.Load(key, msg)
}

// storeStaleResponse stores in the response cache of cc a response that
// another exchange left under the Message ID mid.
func storeStaleResponse(t *testing.T, cc *Conn, mid int32) {
	t.Helper()
	stale := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(stale)
	stale.SetCode(codes.Content)
	stale.SetType(message.Acknowledgement)
	stale.SetMessageID(mid)
	stale.SetToken(message.Token{0x01})
	require.NoError(t, cc.addResponseToCache(mid, stale))
}

// replacingCache keeps the last response stored under a key, as a cache
// whose entry expired and was stored again does.
type replacingCache struct {
	mu      sync.Mutex
	entries map[string][]byte
}

func newReplacingCache() *replacingCache {
	return &replacingCache{entries: make(map[string][]byte)}
}

func (c *replacingCache) Load(key string, msg *pool.Message) (bool, error) {
	c.mu.Lock()
	data, ok := c.entries[key]
	c.mu.Unlock()
	if !ok {
		return false, nil
	}
	_, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	return err == nil, err
}

func (c *replacingCache) Store(key string, msg *pool.Message) error {
	data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.entries[key] = data
	c.mu.Unlock()
	return nil
}

func (c *replacingCache) CheckExpirations(time.Time) {}
