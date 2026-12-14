package blockwise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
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
		{name: withoutBlock2},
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

// When the continuation for the first block of a notification cannot be
// stored because the sending cache is full, the next block is not requested
// and the notification is dropped as handled. A Do waiting for the first
// notification returns the error at once rather than waiting for its context.
func TestObserveBlock2SendingCacheFullFailsDo(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	bw.SetSendingMessagesCacheMaxEntries(1)
	fillSendingMessagesCache(t, bw, testKey(1))
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe-sending-cache-full"))
	require.NoError(t, request.SetPath("/resource"))
	request.SetObserve(0)

	errNoResponse := errors.New("no response")
	received, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		first := blockOf(t, body, request.Token(), 0)
		first.SetObserve(2)
		w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		bw.HandleWithResult(w, first, SZX16, 1152, remote,
			func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
				t.Error("nothing may be delivered for a notification without a continuation")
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
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull, "the wait of Do ends with the dropped notification")
	require.Nil(t, received)
	require.Equal(t, 1, bw.sendingMessagesCache.Length(), "only the filler entry is kept")
}

// A notification of an observation that no Do waits for is still dropped as
// handled when its continuation cannot be stored: nothing fails, and the
// notification is acknowledged, not reset.
func TestObserveBlock2SendingCacheFullWithoutDo(t *testing.T) {
	cc := newTestClient()
	token := message.Token("observation-sending-cache-full")
	bw := New(cc, time.Minute, func(error) {}, func(tk message.Token) (*pool.Message, bool) {
		if !bytes.Equal(tk, token) {
			return nil, false
		}
		req := cc.AcquireMessage(context.Background())
		req.SetCode(codes.GET)
		req.SetToken(token)
		return req, true
	})
	bw.SetSendingMessagesCacheMaxEntries(1)
	fillSendingMessagesCache(t, bw, testKey(1))
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	first := blockOf(t, body, token, 0)
	first.SetObserve(3)
	w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(w.Message())
	handled := bw.HandleWithResult(w, first, SZX16, 1152, remote,
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
			t.Error("nothing may be delivered for a notification without a continuation")
		})
	require.True(t, handled, "the notification is handled, so it is acknowledged")
	require.NotEqual(t, codes.GET, w.Message().Code(), "no further block may be requested")
	require.NotEqual(t, message.Reset, w.Message().Type(), "the notification is not reset")
	require.Equal(t, 1, bw.sendingMessagesCache.Length(), "only the filler entry is kept")
}

// A Do with Observe, such as a deregistration, returns before the rest of its
// response, which a continuation fetches under a token of its own, arrives.
// The reply that completes the continuation then answers no request: it is
// dropped as handled rather than delivered by the token of the Do, which a
// later request or observation may reuse, whether it completes the response
// in one message, restarts it in one block or is its last block.
func TestObserveBlock2ContinuationOfReturnedDoIsDropped(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tc := range []struct {
		name  string
		reply func(continuation message.Token) *pool.Message
	}{
		{name: withoutBlock2, reply: func(continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, body)
		}},
		{name: "restarted in one block", reply: func(continuation message.Token) *pool.Message {
			return blockOf(t, []byte(shortBody), continuation, 0)
		}},
		{name: lastBlockReply, reply: func(continuation message.Token) *pool.Message {
			return blockOf(t, body, continuation, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(message.Token("returned-do"))
			require.NoError(t, request.SetPath("/resource"))
			request.SetObserve(1)

			var delivered []*pool.Message
			receive := func(resp *pool.Message) (*pool.Message, bool) {
				w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
				handled := bw.HandleWithResult(w, resp, SZX16, 1152, remote,
					func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
						delivered = append(delivered, r)
					})
				return w.Message(), handled
			}
			errNoResponse := errors.New("no response")
			var continuation message.Token
			_, err := bw.Do(request, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
				first := blockOf(t, body, request.Token(), 0)
				first.SetObserve(5)
				// The piggybacked response to the request.
				first.SetMatchedByMessageID(true)
				next, _ := receive(first)
				defer cc.ReleaseMessage(next)
				require.Equal(t, codes.GET, next.Code(), "the rest of the response is fetched")
				continuation = append(message.Token(nil), next.Token()...)
				return nil, errNoResponse
			})
			require.ErrorIs(t, err, errNoResponse)
			require.NotNil(t, continuation)

			next, handled := receive(tc.reply(continuation))
			cc.ReleaseMessage(next)
			require.True(t, handled, "the reply answers the continuation, so a confirmable one is acknowledged")
			require.Empty(t, delivered, "the rest of the response of a Do that returned must not be delivered")
			require.Zero(t, bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
			require.Zero(t, bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
		})
	}
}

// The rest of the response to a Do with Observe, such as a deregistration,
// passes the check that the Do waits for it, and the Do returns before the
// rest is dispatched by its token, and a later Do registers a handler for the
// same token. The rest is bound to the Do whose request it answers: the
// dispatch by the token does not take the handler of the later Do for it.
func TestObserveBlock2ContinuationOfDoReturnedBeforeDispatch(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tc := range []struct {
		name  string
		reply func(continuation message.Token) *pool.Message
	}{
		{name: withoutBlock2, reply: func(continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, body)
		}},
		{name: lastBlockReply, reply: func(continuation message.Token) *pool.Message {
			return blockOf(t, body, continuation, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			token := message.Token("dispatch-later")
			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(token)
			require.NoError(t, request.SetPath("/resource"))
			request.SetObserve(1)

			// The context of the rest, as the blockwise layer passes it on to
			// be dispatched by its token.
			var passedOn context.Context
			receive := func(resp *pool.Message) *pool.Message {
				w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
				bw.HandleWithResult(w, resp, SZX16, 1152, remote,
					func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
						passedOn = r.Context()
					})
				return w.Message()
			}
			errNoResponse := errors.New("no response")
			_, err := bw.Do(request, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
				first := blockOf(t, body, token, 0)
				first.SetObserve(5)
				first.SetMatchedByMessageID(true)
				next := receive(first)
				defer cc.ReleaseMessage(next)
				require.Equal(t, codes.GET, next.Code(), "the rest of the response is fetched")
				cc.ReleaseMessage(receive(tc.reply(next.Token())))
				require.NotNil(t, passedOn, "the rest is passed on while the Do waits for it")
				return nil, errNoResponse
			})
			require.ErrorIs(t, err, errNoResponse)

			// The Do returned; a later Do registers its handler for the token.
			handlers := coapSync.NewMap[string, string]()
			handlers.Store(string(token), "later Do")
			rest := cc.AcquireMessage(passedOn)
			defer cc.ReleaseMessage(rest)
			rest.SetCode(codes.Content)
			rest.SetToken(token)
			_, ok := deregistration.LoadResponseHandler(deregistration.NewTracker(), handlers, rest, true)
			require.False(t, ok, "the rest of the response to a Do that returned must not go to a later Do with its token")
			_, ok = handlers.Load(string(token))
			require.True(t, ok, "the later Do keeps its handler")
		})
	}
}

// When the continuation for the first block of a notification cannot be
// stored because the sending cache is full, only the Do that sent the request
// the block answers learns of it, and only while it waits. That Do may return
// after its request was looked up, and a later Do may take its token: the
// later Do, whose entry is under the key now, is not failed.
func TestObserveBlock2SendingCacheFullFailsOnlyTheDoOfTheRequest(t *testing.T) {
	for _, earlierReturned := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlierReturned=%t", earlierReturned), func(t *testing.T) {
			testObserveBlock2SendingCacheFullFailsOnlyTheDoOfTheRequest(t, earlierReturned)
		})
	}
}

func testObserveBlock2SendingCacheFullFailsOnlyTheDoOfTheRequest(t *testing.T, earlierReturned bool) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	token := message.Token("reused-token")
	key := testKey(2)
	newRequest := func(failure *responseFailure) *pool.Message {
		r := bw.cc.AcquireMessage(withResponseFailure(context.Background(), failure))
		r.SetCode(codes.GET)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/resource"))
		return r
	}

	earlier := newResponseFailure()
	sentRequest := newRequest(earlier)
	defer bw.cc.ReleaseMessage(sentRequest)
	if earlierReturned {
		earlier.finish()
	}
	// The later Do stores its entry under the key, as Do does.
	later := newResponseFailure()
	laterRequest := newRequest(later)
	defer bw.cc.ReleaseMessage(laterRequest)
	sending := newSendingMessage(laterRequest)
	sending.trackedRequest = true
	sending.fail = later.fail
	sending.local = true
	_, loaded, err := bw.storeSendingTransfer(key, sending, time.Now().Add(time.Minute), sendingMatch{local: true})
	require.NoError(t, err)
	require.False(t, loaded)

	first := blockOf(t, bytes.Repeat([]byte("0123456789abcdef"), 2), token, 0)
	first.SetObserve(2)
	block := receivedBlock{
		exchangeKey: key, sendingKey: key, token: token,
		blockType: message.Block2, sizeType: message.Size2,
		szx: SZX16, reqSzx: SZX16, maxSzx: SZX16, more: true,
	}
	validUntil := time.Now().Add(time.Minute)
	started, err := bw.startNotificationContinuation(first, &block, sentRequest, &validUntil)
	require.NoError(t, err)
	require.False(t, started)

	select {
	case <-later.failed:
		require.Failf(t, "the later Do failed for a block that answers the earlier Do", "err=%v", later.err)
	default:
	}
	if earlierReturned {
		return
	}
	select {
	case <-earlier.failed:
		require.ErrorIs(t, earlier.err, ErrSendingMessagesCacheFull)
	default:
		require.Fail(t, "the earlier Do, still waiting, did not learn that the notification was dropped")
	}
}

// A block of a Block2 response that the representation check rejects, e.g.
// as its ETag changed, ends the wait of the Do whose request it was validated
// against. When that Do returned, as its context expired, and a later Do with
// the same token stored its entry under the key, the later Do must not fail
// for a block that answers the earlier one: only the earlier Do fails, and
// neither once the earlier Do returned.
func TestBlock2RejectedBlockFailsOnlyTheDoOfTheRequest(t *testing.T) {
	for _, earlierReturned := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlierReturned=%t", earlierReturned), func(t *testing.T) {
			testBlock2RejectedBlockFailsOnlyTheDoOfTheRequest(t, earlierReturned)
		})
	}
}

func testBlock2RejectedBlockFailsOnlyTheDoOfTheRequest(t *testing.T, earlierReturned bool) {
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	token := message.Token("reused-token")
	key := testKey(2)
	newRequest := func(failure *responseFailure) *pool.Message {
		r := bw.cc.AcquireMessage(withResponseFailure(context.Background(), failure))
		r.SetCode(codes.POST)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/resource"))
		return r
	}

	earlier := newResponseFailure()
	sentRequest := newRequest(earlier)
	defer bw.cc.ReleaseMessage(sentRequest)
	if earlierReturned {
		earlier.finish()
	}
	// The later Do stores its entry under the key, as Do does.
	later := newResponseFailure()
	laterRequest := newRequest(later)
	defer bw.cc.ReleaseMessage(laterRequest)
	sending := newSendingMessage(laterRequest)
	sending.trackedRequest = true
	sending.fail = later.fail
	sending.local = true
	_, loaded, err := bw.storeSendingTransfer(key, sending, time.Now().Add(time.Minute), sendingMatch{local: true})
	require.NoError(t, err)
	require.False(t, loaded)

	// The transfer of the earlier Do holds block 0 with one ETag, and block
	// 1 comes with another one.
	cached := pool.NewMessage(context.Background())
	cached.SetCode(codes.Changed)
	cached.SetOptionBytes(message.ETag, []byte("v1"))
	cached.SetBody(memfile.New([]byte("0123456789abcdef")))
	mg := &messageGuard{Message: cached}
	r := pool.NewMessage(context.Background())
	r.SetCode(codes.Changed)
	r.SetToken(token)
	r.SetOptionBytes(message.ETag, []byte("v2"))
	block := receivedBlock{
		exchangeKey: key, sendingKey: key, token: token,
		blockType: message.Block2, sizeType: message.Size2,
		num: 1, szx: SZX16, reqSzx: SZX16, maxSzx: SZX16, more: true,
	}
	err = bw.processCachedReceivedBlock(nil, r, mg, nil, block, sentRequest)
	require.ErrorIs(t, err, ErrBlock2ETagMismatch)

	select {
	case <-later.failed:
		require.Failf(t, "the later Do failed for a block that answers the earlier Do", "err=%v", later.err)
	default:
	}
	if earlierReturned {
		select {
		case <-earlier.failed:
			require.Fail(t, "the earlier Do failed after it returned")
		default:
		}
		return
	}
	select {
	case <-earlier.failed:
		require.ErrorIs(t, earlier.err, ErrBlock2ETagMismatch)
	default:
		require.Fail(t, "the earlier Do, still waiting, did not learn that the block was rejected")
	}
}

// endedObservation is an observation instance (see observationinstance) that
// has ended.
type endedObservation struct{}

func (*endedObservation) Canceled() bool { return true }

// An observation that ended frees its token, and a Do may reuse it before the
// end of the observation releases the continuations of its notifications.
// The first response to that Do may carry Observe and come in Block2 blocks:
// the continuation that fetches the rest of it belongs to the Do, not to the
// ended observation, so the end of the observation keeps it, and the Do gets
// the whole response.
func TestObserveBlock2EndOfObservationKeepsContinuationOfDo(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	token := message.Token("reused-observation-token")
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(token)
	require.NoError(t, request.SetPath("/resource"))

	var response *pool.Message
	receive := func(resp *pool.Message) *pool.Message {
		w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		bw.HandleWithResult(w, resp, SZX16, 1152, remote,
			func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				response = cc.AcquireMessage(context.Background())
				require.NoError(t, r.Clone(response))
			})
		return w.Message()
	}
	received, err := bw.Do(request, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
		first := blockOf(t, body, token, 0)
		first.SetObserve(2)
		next := receive(first)
		defer cc.ReleaseMessage(next)
		require.Equal(t, codes.GET, next.Code(), "the rest of the response is fetched")

		// The end of an earlier observation with the token is released now.
		stored := bw.sendingMessagesCache.Length()
		bw.CancelNotificationContinuations(token, &endedObservation{})
		require.Equal(t, stored, bw.sendingMessagesCache.Length(), "the continuation of the Do must be kept")

		cc.ReleaseMessage(receive(blockOf(t, body, next.Token(), 1)))
		if response == nil {
			return nil, errors.New("the rest of the response was not delivered")
		}
		return response, nil
	})
	require.NoError(t, err)
	defer cc.ReleaseMessage(received)
	got, err := received.ReadBody()
	require.NoError(t, err)
	require.Equal(t, body, got)
	require.Zero(t, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.receivingMessagesCache.Length())
}
