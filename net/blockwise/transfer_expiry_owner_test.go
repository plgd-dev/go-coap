package blockwise

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// pendingDo starts a Do of a GET with token and ctx on bw, and returns once
// its request is sent. The Do waits until finish is called.
func pendingDo(ctx context.Context, t *testing.T, cc *testClient, bw *BlockWise[*testClient], token message.Token) (finish func()) {
	t.Helper()
	sent := make(chan struct{})
	release := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		_, _ = bw.Do(req, SZX16, 1024, nil, func(*pool.Message) (*pool.Message, error) {
			close(sent)
			<-release
			return nil, context.Canceled
		})
	}()
	<-sent
	return func() {
		close(release)
		<-returned
	}
}

// The first block of a response whose exchange was released starts a transfer
// after its request ended. A later Do reuses the token. When that transfer
// expires, the request of the Do is kept, so its response in blocks is still
// paired with it.
func TestExpiredTransferOfReleasedResponseKeepsLaterDo(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	var finish func()
	s.releasedBlockInFlight(0, func(store func()) {
		// Only a request sent with Do is known from now on.
		s.onlyDo = true
		finish = pendingDo(t.Context(), t, s.cc, s.bw, s.token)
		store()
	})
	defer finish()
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	s.first()
	s.last()
	require.Zero(t, s.unpaired, "the response of the later Do was not paired with it")
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
}

// A transfer that expires removes the entry of the continuation that fetches
// it, also when that entry would expire later.
func TestExpiredTransferRemovesItsOwnContinuation(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	s.decorate = func(_ int64, msg *pool.Message) { msg.SetObserve(2) }
	s.first()
	require.Equal(t, 1, s.bw.sendingMessagesCache.Length())
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	s.bw.receivingMessagesCache.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	require.Zero(t, s.bw.sendingMessagesCache.Length(), "the continuation of the expired transfer was left behind")
}

// Each endpoint chooses its own tokens, so a response that WriteMessage sends
// to the peer in blocks may have the token of an observation of this endpoint.
// The expiration of a transfer received for that observation does not remove
// the response, whose next blocks the peer may still request.
func TestExpiredTransferKeepsStoredResponseWithSameToken(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetCode(codes.Content)
	resp.SetToken(s.token)
	resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 40)))
	require.NoError(t, s.bw.WriteMessage(resp, SZX16, 1024, nil, func(*pool.Message) error { return nil }))
	stored := s.bw.sendingMessagesCache.Load(tokenExchangeKey(s.token))
	require.NotNil(t, stored)
	s.first()
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	s.bw.receivingMessagesCache.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	require.Same(t, stored, s.bw.sendingMessagesCache.Load(tokenExchangeKey(s.token)), "the response to the peer was removed")
}

// The entry of a Do expires with the context of its request, so a later Do
// may store its own under the token before the earlier one returns. The
// earlier one does not remove it as it returns.
func TestDoKeepsEntryThatReplacedItsExpiredOne(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	token := message.Token{1}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	finishFirst := pendingDo(ctx, t, cc, bw, token)
	require.Eventually(t, func() bool {
		return bw.sendingMessagesCache.Load(tokenExchangeKey(token)) == nil
	}, time.Second, time.Millisecond)
	defer pendingDo(t.Context(), t, cc, bw, token)()
	finishFirst()
	require.NotNil(t, bw.sendingMessagesCache.Load(tokenExchangeKey(token)), "the earlier Do removed the request of the later one")
}

// The transfer of a response may outlive the entry of its Do, which expires
// with the context of the request. When the transfer expires, it does not
// remove the entry that a later Do stored under the token since.
func TestExpiredTransferKeepsEntryThatReplacedItsOwn(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	// Only a request sent with Do is known.
	s.onlyDo = true
	key := tokenExchangeKey(s.token)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	defer pendingDo(ctx, t, s.cc, s.bw, s.token)()
	own := s.bw.sendingMessagesCache.Load(key)
	require.NotNil(t, own)
	s.first()
	require.Empty(t, s.errs)
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	own.ValidUntil.Store(time.Now().Add(-time.Second))
	require.Nil(t, s.bw.sendingMessagesCache.Load(key))
	defer pendingDo(t.Context(), t, s.cc, s.bw, s.token)()
	later := s.bw.sendingMessagesCache.Load(key)
	require.NotNil(t, later)
	require.NotSame(t, own, later)
	s.bw.receivingMessagesCache.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	require.Same(t, later, s.bw.sendingMessagesCache.Load(key), "the request of the later Do was removed")
}

// The entry of a Do expires with the context of its request, so a later Do may
// get the first block of its response before the earlier one returns. The
// earlier one does not remove that transfer as it returns, the later one does.
func TestDoKeepsTransferOfRequestThatReplacedItsExpiredOne(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	// Only a request sent with Do is known.
	s.onlyDo = true
	key := tokenExchangeKey(s.token)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	finishFirst := pendingDo(ctx, t, s.cc, s.bw, s.token)
	s.bw.sendingMessagesCache.Load(key).ValidUntil.Store(time.Now().Add(-time.Second))
	finishLater := pendingDo(t.Context(), t, s.cc, s.bw, s.token)
	s.first()
	require.Empty(t, s.errs)
	transfer := s.bw.receivingMessagesCache.Load(key)
	require.NotNil(t, transfer)
	finishFirst()
	require.Same(t, transfer, s.bw.receivingMessagesCache.Load(key), "the earlier Do removed the transfer of the later one")
	finishLater()
	require.Zero(t, s.bw.receivingMessagesCache.Length(), "the later Do left its transfer behind")
}
