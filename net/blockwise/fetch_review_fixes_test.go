package blockwise

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A FETCH registration with the token of an observation replaces it (RFC 7641
// section 4.1), also when it asks for block 0 with Block2: the handler gets
// it, and it is not served the stored notification of the observation.
func TestFetchReregistrationWithBlock2NumZeroReachesTheHandler(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	block0, err := EncodeBlockOption(SZX1024, 0, false)
	require.NoError(t, err)
	for _, notify := range []bool{false, true} {
		s := newFetchObserveScope(t)
		require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
		if notify {
			s.notify(token, clientA, 'X')
		}

		again := s.fetchQuery(token, &block0, clientA, "query")
		require.Equal(t, codes.Content, again.code)
		require.Equal(t, 2, s.handlerCalls, "after a notification: %v", notify)
		require.Equal(t, fetchObserveRepresentation('B')[:testBlock1Size], again.payload)
	}
}

// A FETCH that asks for block 0 with another payload than the stored transfer
// of its token answered selects another representation (RFC 8132 section 2):
// the handler gets it. Neither request carries Observe, which would reach the
// handler anyway, and both have the same token and options: only the payload
// differs.
func TestFetchWithBlock2NumZeroAndAnotherPayloadReachesTheHandler(t *testing.T) {
	token := message.Token{0x01}
	block0, err := EncodeBlockOption(SZX1024, 0, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	first := s.fetchWithoutObserve(token, &block0, "query")
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, fetchObserveRepresentation('A')[:testBlock1Size], first.payload)

	other := s.fetchWithoutObserve(token, &block0, "other")
	require.Equal(t, codes.Content, other.code)
	require.Equal(t, 2, s.handlerCalls)
	require.Equal(t, fetchObserveRepresentation('B')[:testBlock1Size], other.payload)
}

// fetchWithoutObserve sends a FETCH without Observe with the payload query.
// The n-th request the handler gets is answered with the n-th representation.
func (s *fetchObserveScope) fetchWithoutObserve(token message.Token, block2 *uint32, query string) block1Block2Exchange {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader([]byte(query)))
	req.SetOptionUint32(message.Block2, *block2)
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		s.handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(fetchObserveRepresentation(byte('A'+s.handlerCalls-1)))))
	})
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	return block1Block2Exchange{code: w.Message().Code(), payload: body}
}

// storeTrackedRequest stores a request sent with Do to remote under its token,
// as Do does.
func storeTrackedRequest(t *testing.T, s *fetchObserveScope, token message.Token, code codes.Code) {
	req := s.cc.AcquireMessage(t.Context())
	t.Cleanup(func() { s.cc.ReleaseMessage(req) })
	req.SetCode(code)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/local"))
	if code == codes.POST {
		req.SetBody(bytes.NewReader([]byte("local request body")))
	}
	sending := newSendingMessage(req)
	sending.trackedRequest = true
	sending.peerEndpoint = s.remote.String()
	_, loaded, err := s.bw.storeSendingMessage(tokenExchangeKey(token), sending, time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.False(t, loaded)
}

// A request that this endpoint sent with Do is not a response transfer: a
// request of the peer with the same token is not served from it, whatever its
// method.
func TestIncomingRequestIsNotServedFromATrackedRequest(t *testing.T) {
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	for _, local := range []codes.Code{codes.GET, codes.POST} {
		t.Run("FETCH continuation/"+local.String(), func(t *testing.T) {
			s := newFetchObserveScope(t)
			storeTrackedRequest(t, s, token, local)
			require.Equal(t, codes.Content, s.fetch(token, nil, oscore.RequestInfo{}).code)
			s.notify(token, oscore.RequestInfo{}, 'X')
			resumed := s.fetch(token, &block1, oscore.RequestInfo{})
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], resumed.payload)
			require.Equal(t, 1, s.handlerCalls)
		})
		t.Run("GET continuation/"+local.String(), func(t *testing.T) {
			s := newFetchObserveScope(t)
			storeTrackedRequest(t, s, token, local)
			req := s.cc.AcquireMessage(t.Context())
			defer s.cc.ReleaseMessage(req)
			req.SetCode(codes.GET)
			req.SetType(message.Confirmable)
			req.SetToken(token)
			require.NoError(t, req.SetPath("/get"))
			req.SetOptionUint32(message.Block2, block1)
			resp := s.cc.AcquireMessage(t.Context())
			resp.SetToken(token)
			w := responsewriter.New(resp, s.cc)
			defer func() { s.cc.ReleaseMessage(w.Message()) }()
			calls := 0
			s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
				calls++
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('G'))))
			})
			require.Equal(t, 1, calls)
			body, err := w.Message().ReadBody()
			require.NoError(t, err)
			require.True(t, bytes.Equal(fetchObserveRepresentation('G')[testBlock1Size:2*testBlock1Size], body), "code %v body %d bytes", w.Message().Code(), len(body))
			require.NotNil(t, s.bw.sendingMessagesCache.Load(tokenExchangeKey(token)), "the tracked request is kept")
		})
	}
}

// A FETCH Observe registration whose query was sent in blocks carries the
// Request-Tag of that upload (RFC 9175 section 3.4). The continuations of its
// notifications are sent without a body and without that tag, and still find
// the notification.
func TestFetchNotificationOfARegistrationSentInBlocksIsContinuedWithoutItsRequestTag(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	query := bytes.Repeat([]byte{'q'}, 24)
	notification := bytes.Repeat([]byte{'N'}, 40)
	request := func(token message.Token, setup func(r *pool.Message)) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetType(message.Confirmable)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/fetch"))
		r.SetContentFormat(message.AppJSON)
		setup(r)
		return r
	}
	handle := func(r *pool.Message) *pool.Message {
		resp := cc.AcquireMessage(t.Context())
		resp.SetToken(r.Token())
		w := responsewriter.New(resp, cc)
		t.Cleanup(func() { cc.ReleaseMessage(w.Message()) })
		bw.Handle(w, r, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("small"))))
			w.Message().SetObserve(2)
		})
		return w.Message()
	}
	for num, payload := range [][]byte{query[:16], query[16:]} {
		block, err := EncodeBlockOption(SZX16, int64(num), num == 0)
		require.NoError(t, err)
		resp := handle(request(token, func(r *pool.Message) {
			r.SetObserve(0)
			require.NoError(t, r.SetRequestTag([]byte("tag")))
			r.SetOptionUint32(message.Block1, block)
			r.SetBody(bytes.NewReader(payload))
		}))
		if num == 0 {
			require.Equal(t, codes.Continue, resp.Code())
		} else {
			require.Equal(t, codes.Content, resp.Code())
		}
	}

	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(3)
	msg.SetBody(bytes.NewReader(notification))
	require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
		cc.ReleaseMessage(m)
		return nil
	}))

	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	resp := handle(request(message.Token{0x02}, func(r *pool.Message) {
		r.SetOptionUint32(message.Block2, block2)
	}))
	require.Equal(t, codes.Content, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, notification[16:32], body)
	_, err = resp.Options().Observe()
	require.Error(t, err, "a continuation response is not a notification")
}

// observationTransfers returns the stored transfers of the observation.
func observationTransfers(bw *BlockWise[*testClient], observation fetchObservation) map[blockwiseKey]*sendingMessage {
	bw.fetchObservationsMutex.Lock()
	defer bw.fetchObservationsMutex.Unlock()
	transfers := make(map[blockwiseKey]*sendingMessage)
	for key, element := range bw.fetchObservationTransfers[observation] {
		transfers[key] = element.Data()
	}
	return transfers
}

// A notification replaces the transfers of its observation in the step that
// stores it: until then a continuation still finds the older transfer, never
// neither of them (RFC 7959 section 2.6). A notification sent in one message
// drops them.
func TestNotificationReplacesTheTransfersOfItsObservationInOneStep(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	identity := blockProtectionIdentityFromRequestInfo(clientA)
	token := message.Token{0x01}
	for _, inOneMessage := range []bool{false, true} {
		s := newFetchObserveScope(t)
		observation := newFetchObservation(s.remote.String(), token, identity)
		require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
		before := observationTransfers(s.bw, observation)
		require.Len(t, before, 1)

		// Writing the notification looks up its registration; the transfer
		// of the registration response is still stored and selectable.
		notification := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
		notification.SetCode(codes.Content)
		notification.SetToken(token)
		notification.SetObserve(2)
		match := s.bw.trackWrittenResponse(notification, s.remote.String(), identity)
		s.cc.ReleaseMessage(notification)
		require.True(t, match.supersedesObservation)
		require.Equal(t, before, observationTransfers(s.bw, observation))
		for _, sending := range before {
			require.False(t, sending.superseded.Load())
		}

		if inOneMessage {
			small := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
			small.SetCode(codes.Content)
			small.SetToken(token)
			small.SetObserve(3)
			small.SetBody(bytes.NewReader([]byte("small")))
			require.NoError(t, s.bw.WriteMessage(small, SZX1024, 64*1024, s.remote, func(m *pool.Message) error {
				s.cc.ReleaseMessage(m)
				return nil
			}))
			s.cc.ReleaseMessage(small)
			require.Empty(t, observationTransfers(s.bw, observation))
		} else {
			s.notify(token, clientA, 'X')
			after := observationTransfers(s.bw, observation)
			require.Len(t, after, 1)
			for key := range before {
				require.Nil(t, s.bw.sendingMessagesCache.Load(key))
			}
		}
		for _, sending := range before {
			_, found, _ := s.bw.block2Transfers.findAccepted(nil, block2PositionOf(sending))
			require.NotSame(t, sending, found)
		}
	}
}

// A Block2 continuation with a changed token selects its transfer without
// waiting for a continuation that reads the body of that transfer, so a slow
// body does not hold up lookups, nor the registration changes and
// notifications that wait for them.
func TestBlock2LookupDoesNotWaitForABodyBeingRead(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	continuation := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(continuation)
	continuation.SetCode(codes.GET)
	continuation.SetToken(message.Token{0x02})
	require.NoError(t, continuation.SetPath("/get"))
	continuation.SetOptionUint32(message.Block2, block1)

	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(message.Token{0x01})
	msg.SetBody(bytes.NewReader(fetchObserveRepresentation('A')))
	sending := newSendingMessage(msg)
	sending.requestCode = codes.GET
	sending.endpoint = remote.String()
	sending.matchingKey.Store(getRequestMatchingKey(continuation, remote))
	key := testKey(42)
	storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))

	// The simulated reader holds the lock of the transfer. On every exit,
	// also when the test fails, the lock is released and the lookup joined
	// before the deferred releases return continuation and msg to the pool.
	sending.mutex.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(sending.mutex.Unlock) }
	type lookup struct {
		key blockwiseKey
		err error
	}
	resolved := make(chan lookup, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		k, _, errR := bw.resolveBlock2ExchangeKey(continuation, remote, testKey(7))
		resolved <- lookup{key: k, err: errR}
	}()
	defer func() {
		unlock()
		<-done
	}()
	select {
	case got := <-resolved:
		require.NoError(t, got.err)
		require.Equal(t, key, got.key)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the lookup waited for the body being read")
	}
}

// Ending the observation of a token that has none, as every handled GET and
// FETCH without Observe does, does not take fetchNotificationsMutex.
func TestEndingAnUnknownFetchObservationTakesNoLock(t *testing.T) {
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	observation := newFetchObservation("192.0.2.1:5683", message.Token{0x01}, blockProtectionIdentity{})
	bw.fetchNotificationsMutex.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(bw.fetchNotificationsMutex.Unlock) }
	t.Cleanup(unlock)
	done := make(chan bool, 1)
	go func() {
		_, ok := bw.endFetchObservation(observation)
		done <- ok
	}()
	select {
	case ok := <-done:
		require.False(t, ok)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ending an unknown observation waited for fetchNotificationsMutex")
	}
	unlock()
}
