package blockwise

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A request for the next block that fails ends its transfer. The
// registration of an observation that waits for the response fails, unless the
// response may not be authentic: the next one may complete the registration.
func TestEndContinuationEndsTransfer(t *testing.T) {
	errFailed := errors.New("failed")
	for _, tc := range []struct {
		name         string
		notification bool
		unverified   bool
		fails        bool
	}{
		{name: "response without Observe", fails: true},
		{name: "unverified response without Observe", unverified: true},
		{name: "rest of a notification", notification: true, fails: true},
		{name: "unverified notification", notification: true, unverified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObservationInstanceClient(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := inBackground(c.startObservation(ctx))
			sending := c.bw.sendingMessagesCache.Length()
			block := blockOf(t, c.body, c.token, 0)
			if tc.notification {
				block = c.notification()
			}
			if tc.unverified {
				block.SetContext(unverifiedresponse.With(block.Context()))
			}
			next := c.receive(block)
			require.NotNil(t, next)
			require.Equal(t, 1, c.bw.receivingMessagesCache.Length())

			requireGoesOn := registrationGoesOn(t, c)
			EndContinuation(next.Context(), nil)
			requireGoesOn()
			require.Equal(t, 1, c.bw.receivingMessagesCache.Length(), "nothing failed")
			EndContinuation(next.Context(), errFailed)
			require.Zero(t, c.bw.receivingMessagesCache.Length())
			require.Equal(t, sending, c.bw.sendingMessagesCache.Length())
			if tc.fails {
				require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)
				return
			}
			req, ok := c.handler.GetObservationRequest(c.token)
			require.True(t, ok)
			defer c.bw.cc.ReleaseMessage(req)
			require.NotNil(t, observationinstance.RegistrationOf(req.Context()))
			requireGoesOn()
			cancel()
			require.ErrorIs(t, requireRegistrationResult(t, done).err, context.Canceled)
		})
	}
	// Any other request continues nothing.
	EndContinuation(context.Background(), errFailed)
}

// A request for the next block that fails after its transfer went on, as the
// block came in reply to another one, does not end the transfer.
func TestEndContinuationKeepsTransferThatWentOn(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	c.body = bytes.Repeat([]byte("0123456789abcdef"), 3)
	done := inBackground(c.startObservation(t.Context()))
	first := c.receive(blockOf(t, c.body, c.token, 0))
	second := c.receive(blockOf(t, c.body, c.token, 1))
	requireGoesOn := registrationGoesOn(t, c)
	EndContinuation(first.Context(), errFailed)
	requireGoesOn()
	require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
	EndContinuation(second.Context(), errFailed)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
	require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)
}

// Either a block goes on with its transfer, or the failed request for it ends
// the transfer, also when both come at once: here the block comes after the
// failure was decided, but before the transfer is removed.
func TestBlockOfTransferThatFailedRequestEnds(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	c.body = bytes.Repeat([]byte("0123456789abcdef"), 3)
	done := inBackground(c.startObservation(t.Context()))
	first := c.receive(blockOf(t, c.body, c.token, 0))
	end, ok := first.Context().Value(continuationEndKey{}).(continuationEnd)
	require.True(t, ok)
	require.True(t, end.request.failed(errFailed))

	var reported error
	c.bw.errors = func(err error) { reported = err }
	require.Nil(t, c.receive(blockOf(t, c.body, c.token, 1)))
	require.ErrorIs(t, reported, ErrRequestEntityIncomplete)
	// No other transfer was started, for which the failure would be ignored.
	require.Zero(t, c.bw.receivingMessagesCache.Length())
	FailContinuation(first.Context(), errFailed)
	require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)
}

// The same with two blocks at that moment: the second one finds no transfer, and
// starts one that is about to be refused. It does not take the place of the
// failed one before a request continues it.
func TestEndContinuationWhileBlockIsRefused(t *testing.T) {
	errFailed := errors.New("failed")
	for _, continued := range []bool{false, true} {
		t.Run(map[bool]string{false: "not continued", true: "continued"}[continued], func(t *testing.T) {
			c := newObservationInstanceClient(t)
			done := inBackground(c.startObservation(t.Context()))
			first := c.receive(blockOf(t, c.body, c.token, 0))
			require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
			other := &messageGuard{}
			if continued {
				other.requests.add(t.Context(), 16)
				// Its next block came, and the request for the one after that
				// is not counted yet.
				require.True(t, other.requests.advance())
			}
			c.bw.receivingMessagesCache.Range(func(key blockwiseKey, _ *cache.Element[*messageGuard]) bool {
				c.bw.receivingMessagesCache.Delete(key)
				c.bw.receivingMessagesCache.Store(key, cache.NewElement(other, time.Now().Add(time.Minute), nil))
				return false
			})
			EndContinuation(first.Context(), errFailed)
			want := errFailed
			if continued {
				// The registration still waits, so it returns this error.
				want = errors.New("closed")
				FailContinuation(first.Context(), want)
			}
			require.ErrorIs(t, requireRegistrationResult(t, done).err, want)
		})
	}
}

// The response to a deregistration takes the place of the final response to
// the registration, with the same token: a failed request for the next block of
// the latter does not end the wait for the former.
func TestEndContinuationOfReplacedTransfer(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	req := pool.NewMessage(t.Context())
	req.SetCode(codes.GET)
	req.SetToken(c.token)
	_, err := c.bw.Do(req, SZX16, 1024, c.remote, func(sent *pool.Message) (*pool.Message, error) {
		ofRegistration := blockOf(t, c.body, c.token, 0)
		ofRegistration.SetContext(observationinstance.WithRegistrationAnswer(ofRegistration.Context()))
		replaced := c.receive(ofRegistration)
		require.NotNil(t, replaced)
		next := c.receive(blockOf(t, c.body, c.token, 0))
		require.NotNil(t, next)
		require.True(t, ContinuationReplaced(replaced.Context()))

		EndContinuation(replaced.Context(), errFailed)
		require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
		require.NoError(t, ResponseError(sent.Context()))
		EndContinuation(next.Context(), errFailed)
		require.Zero(t, c.bw.receivingMessagesCache.Length())
		return nil, ResponseError(sent.Context())
	})
	require.ErrorIs(t, err, errFailed)
}

// Once the response is complete, no failed request for one of its blocks ends
// the wait for it, nor does one for a block of the response it replaced.
func TestEndContinuationOfCompleteTransfer(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	req := pool.NewMessage(t.Context())
	req.SetCode(codes.GET)
	req.SetToken(c.token)
	_, err := c.bw.Do(req, SZX16, 1024, c.remote, func(sent *pool.Message) (*pool.Message, error) {
		ofRegistration := blockOf(t, c.body, c.token, 0)
		ofRegistration.SetContext(observationinstance.WithRegistrationAnswer(ofRegistration.Context()))
		replaced := c.receive(ofRegistration)
		next := c.receive(blockOf(t, c.body, c.token, 0))
		require.Nil(t, c.receive(blockOf(t, c.body, c.token, 1)))
		require.Zero(t, c.bw.receivingMessagesCache.Length())
		EndContinuation(replaced.Context(), errFailed)
		require.NoError(t, ResponseError(sent.Context()))
		EndContinuation(next.Context(), errFailed)
		return nil, ResponseError(sent.Context())
	})
	require.NoError(t, err)
}

// A failure told twice counts once: the other request for the block may still
// be answered.
func TestEndContinuationTwice(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	done := inBackground(c.startObservation(t.Context()))
	first := c.receive(blockOf(t, c.body, c.token, 0))
	second := c.receive(blockOf(t, c.body, c.token, 0))
	requireGoesOn := registrationGoesOn(t, c)
	EndContinuation(first.Context(), errFailed)
	EndContinuation(first.Context(), errFailed)
	requireGoesOn()
	require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
	EndContinuation(second.Context(), errFailed)
	require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)
}

// Replacing a request never ends the transfer, also when no other request for
// the block is counted: the one that takes its place may be for another block.
func TestReplaceOnlyContinuation(t *testing.T) {
	c := newObservationInstanceClient(t)
	done := inBackground(c.startObservation(t.Context()))
	next := c.receive(blockOf(t, c.body, c.token, 0))
	requireGoesOn := registrationGoesOn(t, c)
	ReplaceContinuation(next.Context())
	requireGoesOn()
	require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
	require.Nil(t, c.receive(blockOf(t, c.body, c.token, 1)))
	require.NoError(t, requireRegistrationResult(t, done).err)
}

// A replaced request no longer counts, so that the failure of the other one
// ends the transfer.
func TestReplaceContinuation(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	done := inBackground(c.startObservation(t.Context()))
	first := c.receive(blockOf(t, c.body, c.token, 0))
	second := c.receive(blockOf(t, c.body, c.token, 0))
	requireGoesOn := registrationGoesOn(t, c)
	ReplaceContinuation(first.Context())
	ReplaceContinuation(first.Context())
	requireGoesOn()
	EndContinuation(second.Context(), errFailed)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
	require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)

	// Any other request continues nothing.
	ReplaceContinuation(context.Background())
}

// A request for the next block that was not sent ends the transfer although
// another one for the block has not failed, but one for a block before does not.
func TestEndContinuationNotSent(t *testing.T) {
	errNotSent := &requestnotsent.Error{Err: errors.New("not sent")}
	c := newObservationInstanceClient(t)
	c.body = bytes.Repeat([]byte("0123456789abcdef"), 3)
	done := inBackground(c.startObservation(t.Context()))
	earlier := c.receive(blockOf(t, c.body, c.token, 0))
	require.NotNil(t, c.receive(blockOf(t, c.body, c.token, 1)))
	second := c.receive(blockOf(t, c.body, c.token, 1))
	requireGoesOn := registrationGoesOn(t, c)
	EndContinuation(earlier.Context(), errNotSent)
	requireGoesOn()
	require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
	EndContinuation(second.Context(), errNotSent)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
	err := requireRegistrationResult(t, done).err
	require.ErrorIs(t, err, errNotSent)
	var notSent *requestnotsent.Error
	require.NotErrorAs(t, err, &notSent, "the registration was sent")
}

// The registration goes on while the rest of another notification is fetched:
// it fails once that ends too.
func TestEndContinuationWhileAnotherNotificationIsFetched(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	done := inBackground(c.startObservation(t.Context()))
	first := c.receive(c.notification())
	newer := c.notification()
	newer.SetObserve(8)
	second := c.receive(newer)
	require.NotNil(t, second)
	requireGoesOn := registrationGoesOn(t, c)
	EndContinuation(first.Context(), errFailed)
	requireGoesOn()
	EndContinuation(second.Context(), errFailed)
	require.ErrorIs(t, requireRegistrationResult(t, done).err, errFailed)
}

// Without a transfer, each last block of a notification makes the client ask
// for its first block again. The continuation ends once these requests all
// failed, or were answered so that another one was sent.
func TestEndContinuationWithoutTransfer(t *testing.T) {
	errFailed := errors.New("failed")
	c := newObservationInstanceClient(t)
	c.observe(1)
	stored := c.bw.sendingMessagesCache.Length()
	continuation := c.receive(c.notification()).Token()
	require.Equal(t, stored+1, c.bw.sendingMessagesCache.Length())
	c.bw.deleteReceivedMessage(tokenExchangeKey(continuation))
	require.Zero(t, c.bw.receivingMessagesCache.Length())
	last := func() *pool.Message { return blockOf(t, c.body, continuation, 1) }

	first := c.receive(last())
	second := c.receive(last())
	answer := last()
	answer.SetContext(WithAnsweredRequest(answer.Context(), second.Context()))
	third := c.receive(answer)
	EndContinuation(first.Context(), errFailed)
	require.Equal(t, stored+1, c.bw.sendingMessagesCache.Length())
	EndContinuation(third.Context(), errFailed)
	require.Equal(t, stored, c.bw.sendingMessagesCache.Length())
}

// A context is marked only for the answer to a request that continues a
// transfer.
func TestWithAnsweredRequestOfOtherRequest(t *testing.T) {
	ctx := t.Context()
	require.Equal(t, ctx, WithAnsweredRequest(ctx, context.Background()))
}

// When the connection is closed as the request for the next block failed, the
// registration of an observation returns the reason, also when the response is
// not verified: no other one will come. Neither a response that comes after
// all nor the end of the connection gives it another result.
func TestFailContinuationEndsRegistration(t *testing.T) {
	errFailed := errors.New("failed")
	for _, tc := range []struct {
		name         string
		notification bool
		unverified   bool
	}{
		{name: "response without Observe"},
		{name: "unverified response without Observe", unverified: true},
		{name: "response with Observe", notification: true},
		{name: "unverified response with Observe", notification: true, unverified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObservationInstanceClient(t)
			ctx, closeConn := context.WithCancel(t.Context())
			defer closeConn()
			c.conn.ctx = ctx
			done := inBackground(c.startObservation(t.Context()))
			block := blockOf(t, c.body, c.token, 0)
			if tc.notification {
				block = c.notification()
			}
			if tc.unverified {
				block.SetContext(unverifiedresponse.With(block.Context()))
			}
			next := c.receive(block)
			require.NotNil(t, next)

			FailContinuation(next.Context(), nil)
			FailContinuation(next.Context(), errFailed)
			FailContinuation(next.Context(), errors.New("failed again"))
			verified := pool.NewMessage(context.Background())
			verified.SetCode(codes.Content)
			verified.SetToken(c.token)
			verified.SetObserve(8)
			c.handler.HandleNotificationOrNext(responsewriter.New(c.bw.cc.AcquireMessage(context.Background()), c.conn), verified)
			closeConn()
			result := requireRegistrationResult(t, done)
			require.Equal(t, errFailed, result.err)
			require.Nil(t, result.o)
			c.mutex.Lock()
			defer c.mutex.Unlock()
			require.Empty(t, *c.started[0], "the response was delivered")
		})
	}
}

// registrationGoesOn returns a check that the registration that now waits for
// its response has not failed.
func registrationGoesOn(t *testing.T, c *observationInstanceClient) func() {
	t.Helper()
	end := c.handler.RegistrationEnd(c.token)
	require.NotNil(t, end.Done(), "no registration")
	return func() {
		t.Helper()
		require.NoError(t, context.Cause(end), "the registration ended")
	}
}
