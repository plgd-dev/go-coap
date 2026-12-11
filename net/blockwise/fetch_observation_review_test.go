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

func TestEndingAFetchObservationDoesNotHoldUpOtherLookups(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	observation := fetchObservation{endpoint: remote.String(), token: string(token)}
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
	reading := storeFetchObserveTransfer(t, bw, cc, remote, token, testKey(42))
	reading.matchingKey.Store(testKey(7))

	// A continuation holds the lock of the transfer while it reads the body.
	reading.mutex.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(reading.mutex.Unlock) }
	// Released also when an assertion fails, so the worker below can finish.
	t.Cleanup(unlock)
	ended := make(chan struct{})
	go func() {
		bw.endFetchObservation(observation)
		close(ended)
	}()
	require.Eventually(t, func() bool {
		bw.fetchObservationsMutex.Lock()
		defer bw.fetchObservationsMutex.Unlock()
		_, ok := bw.fetchObservations[observation]
		return !ok
	}, 5*time.Second, time.Millisecond)

	// A GET continuation of an unrelated transfer looks up transfers under
	// fetchNotificationsMutex; it is not held up by the read.
	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	handled := make(chan codes.Code, 1)
	go func() {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(message.Token{0x02})
		_ = req.SetPath("/other")
		req.SetOptionUint32(message.Block2, block2)
		resp := cc.AcquireMessage(t.Context())
		w := responsewriter.New(resp, cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("small")))
		})
		handled <- w.Message().Code()
	}()
	select {
	case code := <-handled:
		require.Equal(t, codes.Content, code)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the lookup waited for a continuation of the ended observation")
	}
	unlock()
	<-ended
	require.Nil(t, bw.sendingMessagesCache.Load(testKey(42)))
	require.True(t, reading.superseded.Load())
	require.Zero(t, reading.matchingKey.Load())
}

func TestGETWithBlock2NumZeroIsNotServedFromAFetchNotification(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
	// The notification is stored under the key of its token, as a GET
	// response with that token is.
	s.notify(token, clientA, 'X')

	// A GET with Block2 num 0 is a new request (RFC 7959 section 2.4), not a
	// continuation of the FETCH notification stored under its token.
	block2, err := EncodeBlockOption(SZX1024, 0, false)
	require.NoError(t, err)
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), clientA))
	req.SetOptionUint32(message.Block2, block2)
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	getCalls := 0
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		getCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('G'))))
	})
	require.Equal(t, 1, getCalls)
	require.Equal(t, codes.Content, w.Message().Code())
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('G')[:testBlock1Size], body)
}

func TestGETContinuationRechecksTheMethodOfItsTransfer(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	key := testKey(42)

	get := cc.AcquireMessage(t.Context())
	get.SetCode(codes.Content)
	get.SetToken(token)
	get.SetBody(bytes.NewReader(fetchObserveRepresentation('G')))
	getSending := newSendingMessage(get)
	getSending.requestCode = codes.GET
	getSending.endpoint = remote.String()
	storeIndexedSendingMessage(bw, key, cache.NewElement(getSending, time.Now().Add(time.Minute), nil))
	code, ok := bw.getSendingMessageCode(key, blockProtectionIdentity{}, codes.GET)
	require.True(t, ok)

	// Between the check and the read, the GET transfer is removed and a FETCH
	// notification with the same token takes its key.
	bw.sendingMessagesCache.Delete(key)
	storeFetchObserveTransfer(t, bw, cc, remote, token, key)

	block2, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	req := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/get"))
	req.SetOptionUint32(message.Block2, block2)
	resp := cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, cc)
	defer func() { cc.ReleaseMessage(w.Message()) }()
	getCalls := 0
	ctx := newIncomingMessageContext(SZX1024, 64*1024, remote,
		incomingExchangeKeys{exchange: key, sendingExchange: key, ownSendingExchange: key},
		blockProtectionIdentity{}, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			getCalls++
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('H'))))
		}, nil)
	more, element, continued, _ := bw.continueSendingMessageOrRegenerate(w, req, snapshotReceivedMessage(req), ctx, code, codes.GET)
	require.False(t, continued)
	require.False(t, more)
	require.Nil(t, element)
	// The GET regenerates its representation (RFC 7959 section 2.4) instead of
	// reading the body of the FETCH notification.
	require.Equal(t, 1, getCalls)
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('H')[testBlock1Size:2*testBlock1Size], body)
}

func TestInterimBlock1AcknowledgmentKeepsTheFetchObservation(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
	var stored *sendingMessage
	s.bw.sendingMessagesCache.Range(func(_ blockwiseKey, element *cache.Element[*sendingMessage]) bool {
		if sending := element.Data(); sending.observation && sending.observationToken == string(token) {
			stored = sending
		}
		return true
	})
	require.NotNil(t, stored)
	observation := fetchObservation{endpoint: stored.endpoint, token: string(token), identity: stored.identity}

	// The first block of a FETCH with the same token is acknowledged with
	// 2.31 Continue (RFC 7959 section 2.3); the handler has not seen the
	// request, so the observation is neither replaced nor ended yet.
	block1, err := EncodeBlockOption(SZX16, 0, true)
	require.NoError(t, err)
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), clientA))
	req.SetObserve(0)
	req.SetOptionUint32(message.Block1, block1)
	req.SetBody(bytes.NewReader([]byte("0123456789abcdef")))
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		require.FailNow(t, "the handler got an incomplete request")
	})
	require.Equal(t, codes.Continue, w.Message().Code())

	_, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok)
	found := false
	s.bw.sendingMessagesCache.Range(func(_ blockwiseKey, element *cache.Element[*sendingMessage]) bool {
		found = found || element.Data() == stored
		return true
	})
	require.True(t, found)
}
