package blockwise

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A Do that registers an observation waits for the first notification, whose
// rest a continuation fetches under a token of its own (RFC 7959 section
// 2.6). When the server answers the continuation with an error, as a server
// does that replaced the representation meanwhile, the representation will
// not come: Do returns an error at once rather than waiting for its context,
// whether the error comes with Block2 or without it.
func TestObserveBlock2ContinuationErrorFailsDo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		block2 bool
	}{
		{name: "without Block2"},
		{name: "with Block2", block2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			body := bytes.Repeat([]byte("0123456789abcdef"), 2)
			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(message.Token("observe-continuation-error"))
			require.NoError(t, request.SetPath("/resource"))
			request.SetObserve(0)

			receive := func(resp *pool.Message) *pool.Message {
				w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
				bw.HandleWithResult(w, resp, SZX16, 1152, remote,
					func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
						t.Error("nothing may be delivered for a notification whose continuation failed")
					})
				return w.Message()
			}
			errNoResponse := errors.New("no response")
			received, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
				first := blockOf(t, body, request.Token(), 0)
				first.SetObserve(2)
				next := receive(first)
				defer cc.ReleaseMessage(next)
				require.Equal(t, codes.GET, next.Code(), "the rest of the notification is fetched")
				require.Equal(t, int64(1), requestedBlock(t, next))

				reply := continuationReply(next.Token(), codes.RequestEntityIncomplete, []byte("replaced"))
				if tc.block2 {
					block, errE := EncodeBlockOption(SZX16, 1, false)
					require.NoError(t, errE)
					reply.SetOptionUint32(message.Block2, block)
				}
				cc.ReleaseMessage(receive(reply))
				// A client waits for the response or for ResponseFailed.
				select {
				case <-ResponseFailed(req.Context()):
					return nil, ResponseError(req.Context())
				default:
					return nil, errNoResponse
				}
			})
			require.ErrorIs(t, err, ErrRequestEntityIncomplete, "the wait of Do ends with the failed continuation")
			require.Nil(t, received)
			require.Zero(t, bw.sendingMessagesCache.Length())
			require.Zero(t, bw.receivingMessagesCache.Length())
		})
	}
}

// When the first block of a notification cannot get a transfer because the
// receive cache is full, the next block is not requested. The continuation
// stored for it ends, rather than hold an entry of the sending cache until it
// expires, and a Do waiting for the first notification returns at once.
func TestObserveBlock2ContinuationEndsWhenReceiveCacheIsFull(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	bw.SetReceivingMessagesCacheMaxEntries(1)
	_, loaded := bw.receivingMessagesCache.LoadOrStore(testKey(1), cache.NewElement[*messageGuard](nil, time.Now().Add(time.Minute), nil))
	require.False(t, loaded)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe-receive-cache-full"))
	require.NoError(t, request.SetPath("/resource"))
	request.SetObserve(0)

	errNoResponse := errors.New("no response")
	received, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		first := blockOf(t, body, request.Token(), 0)
		first.SetObserve(2)
		w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		bw.HandleWithResult(w, first, SZX16, 1152, remote,
			func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
				t.Error("nothing may be delivered for a notification without a transfer")
			})
		require.NotEqual(t, codes.GET, w.Message().Code(), "no further block may be requested")
		cc.ReleaseMessage(w.Message())
		select {
		case <-ResponseFailed(req.Context()):
			return nil, ResponseError(req.Context())
		default:
			return nil, errNoResponse
		}
	})
	require.ErrorIs(t, err, errReceivingMessagesCacheFull, "the wait of Do ends with the failed continuation")
	require.Nil(t, received)
	require.Zero(t, bw.sendingMessagesCache.Length(), "the continuation must not keep its entry")
	require.Equal(t, 1, bw.receivingMessagesCache.Length())
}
