package observation

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

var errRefusedFirstResponse = errors.New("first response refused")

// registrationFailer returns the observation with the token of
// newObserveRequest and the function that the block-wise layer finds, in the
// request of the observation, to end the wait of its registration, or nil.
func registrationFailer(t *testing.T, handler *Handler[*deregisterClient]) (*Observation[*deregisterClient], func(error)) {
	t.Helper()
	o, ok := handler.observations.Load(string(message.Token("observe")))
	require.True(t, ok)
	req, ok := handler.GetObservationRequest(message.Token("observe"))
	require.True(t, ok)
	defer handler.cc.ReleaseMessage(req)
	registration := observationinstance.RegistrationOf(req.Context())
	if registration == nil {
		return o, nil
	}
	return o, registration.Fail
}

// registrationOf returns the registration that the block-wise layer finds in
// the request of the observation with the token of newObserveRequest.
func registrationOf(t *testing.T, handler *Handler[*deregisterClient]) observationinstance.Registration {
	t.Helper()
	req, ok := handler.GetObservationRequest(message.Token("observe"))
	require.True(t, ok)
	defer handler.cc.ReleaseMessage(req)
	registration := observationinstance.RegistrationOf(req.Context())
	require.NotNil(t, registration)
	return registration
}

// newFirstResponse returns a 2.05 (Content) response with Observe on the
// token of newObserveRequest.
func newFirstResponse() *pool.Message {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetToken(message.Token("observe"))
	resp.SetObserve(2)
	return resp
}

// requireReturns fails unless f returns within a second: a failer that sent
// on the channel of a registration whose wait ended would block.
func requireReturns(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.Fail(t, "the call did not return")
	}
}

// TestFailRegistrationBeforeResponse checks that a refusal of the first
// response that comes before any response ends the registration with its
// error, and the observation at the server with exactly one deregistration,
// and that a response that comes after it is matched but not delivered.
func TestFailRegistrationBeforeResponse(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	var matched bool
	cc.onWrite = func() {
		o, fail := registrationFailer(t, handler)
		require.NotNil(t, fail)
		fail(errRefusedFirstResponse)
		// A second refusal changes nothing.
		requireReturns(t, func() { fail(errRefusedFirstResponse) })
		matched = o.handle(newFirstResponse())
	}

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {
		require.Fail(t, "a refused registration has no callback")
	})
	require.ErrorIs(t, err, errRefusedFirstResponse)
	require.Nil(t, o)
	require.True(t, matched, "the response after the refusal is matched to the observation")
	requireDeregistered(t, sent)
	requireNotDeregistered(t, sent)
}

// TestFailRegistrationAfterResponse checks that a refusal that comes after
// the first response decided the registration changes nothing: the
// registration succeeds with that response, the observation goes on, and
// nothing is deregistered. Once the registration is decided, the request of
// the observation carries no failer.
func TestFailRegistrationAfterResponse(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	var fail func(error)
	cc.onWrite = func() {
		var o *Observation[*deregisterClient]
		o, fail = registrationFailer(t, handler)
		require.NotNil(t, fail)
		require.True(t, o.handle(newFirstResponse()))
		requireReturns(t, func() { fail(errRefusedFirstResponse) })
	}
	delivered := make(chan uint32, 4)
	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(n *pool.Message) {
		observe, _ := n.Observe()
		delivered <- observe
	})
	require.NoError(t, err)
	require.NotNil(t, o)
	require.Equal(t, uint32(2), <-delivered)
	requireReturns(t, func() { fail(errRefusedFirstResponse) })
	require.False(t, o.Canceled())
	_, later := registrationFailer(t, handler)
	require.Nil(t, later, "a decided registration has no failer")

	next := newFirstResponse()
	next.SetObserve(3)
	require.True(t, handler.HandleNotification(next))
	require.Equal(t, uint32(3), <-delivered)
	requireNotDeregistered(t, sent)
}

// TestFailRegistrationAfterWaitEnded checks that a refusal that comes after
// the wait for the first response ended, here with the context of the
// request, changes nothing: the registration ends with the error of the
// context and one deregistration.
func TestFailRegistrationAfterWaitEnded(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var fail func(error)
	cc.onWrite = func() {
		_, fail = registrationFailer(t, handler)
		require.NotNil(t, fail)
		cancel()
	}

	o, err := handler.NewObservation(newObserveRequest(ctx, t), func(*pool.Message) {
		require.Fail(t, "a registration that gave up has no callback")
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, o)
	requireReturns(t, func() { fail(errRefusedFirstResponse) })
	requireDeregistered(t, sent)
	requireNotDeregistered(t, sent)
}

// TestFailRegistrationWithoutError checks that a refusal without an error
// leaves the registration waiting for its response.
func TestFailRegistrationWithoutError(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	cc.onWrite = func() {
		o, fail := registrationFailer(t, handler)
		require.NotNil(t, fail)
		requireReturns(t, func() { fail(nil) })
		require.True(t, o.handle(newFirstResponse()))
	}
	delivered := make(chan struct{}, 1)
	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {
		delivered <- struct{}{}
	})
	require.NoError(t, err)
	require.NotNil(t, o)
	<-delivered
	requireNotDeregistered(t, sent)
}

// TestRefusedRegistration checks that a refusal ends the registration at once
// when no other response is fetched, and otherwise with the last EndFetch,
// with the first refusal kept and one deregistration.
func TestRefusedRegistration(t *testing.T) {
	for _, fetching := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(fetching), func(t *testing.T) {
			cc := &deregisterClient{ctx: context.Background()}
			handler, sent := newDeregisterHandler(cc)
			cc.onWrite = func() {
				o, _ := registrationFailer(t, handler)
				registration := registrationOf(t, handler)
				// A fetch that ends without a refusal does nothing.
				require.True(t, registration.BeginFetch(false))
				requireReturns(t, registration.EndFetch)
				for range fetching {
					require.True(t, registration.BeginFetch(false))
				}
				var kept, keptLater bool
				requireReturns(t, func() { kept = registration.Refuse(errRefusedFirstResponse) })
				requireReturns(t, func() { keptLater = registration.Refuse(errors.New("later refusal")) })
				require.Equal(t, fetching > 0, kept)
				require.False(t, keptLater, "only the first refusal is kept")
				for range fetching {
					require.Equal(t, registrationPending, o.registrationState.Load())
					requireReturns(t, registration.EndFetch)
				}
				require.Equal(t, registrationFailed, o.registrationState.Load())
			}
			o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {
				require.Fail(t, "a refused registration has no callback")
			})
			require.ErrorIs(t, err, errRefusedFirstResponse)
			require.Nil(t, o)
			requireDeregistered(t, sent)
			requireNotDeregistered(t, sent)
		})
	}
}

// TestRefusedRegistrationAfterResponse checks that a kept refusal does not end
// a registration that the response fetched meanwhile decided.
func TestRefusedRegistrationAfterResponse(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	var registration observationinstance.Registration
	cc.onWrite = func() {
		registration = registrationOf(t, handler)
		require.True(t, registration.BeginFetch(false))
		registration.Refuse(errRefusedFirstResponse)
		o, _ := registrationFailer(t, handler)
		require.True(t, o.handle(newFirstResponse()))
		requireReturns(t, registration.EndFetch)
	}
	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.NoError(t, err)
	require.NotNil(t, o)
	requireReturns(t, func() { registration.Refuse(errRefusedFirstResponse) })
	require.False(t, o.Canceled())
	requireNotDeregistered(t, sent)
}

// TestKeptRefusalWhenContextEnds checks that a registration whose context ends
// while the rest of another response is fetched reports the kept refusal along
// with the error of the context.
func TestKeptRefusalWhenContextEnds(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var registration observationinstance.Registration
	cc.onWrite = func() {
		registration = registrationOf(t, handler)
		require.True(t, registration.BeginFetch(false))
		registration.Refuse(errRefusedFirstResponse)
		cancel()
	}
	o, err := handler.NewObservation(newObserveRequest(ctx, t), func(*pool.Message) {})
	require.ErrorIs(t, err, errRefusedFirstResponse)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, o)
	requireReturns(t, registration.EndFetch)
	requireDeregistered(t, sent)
	requireNotDeregistered(t, sent)
}

// TestNoFetchBeginsOnceRegistrationFailed checks that a refusal and the fetch
// of another response are decided in one step: a fetch that is counted keeps
// the registration waiting until it ends.
func TestNoFetchBeginsOnceRegistrationFailed(t *testing.T) {
	for name, fail := range map[string]func(observationinstance.Registration){
		"Refuse":   func(r observationinstance.Registration) { r.Refuse(errRefusedFirstResponse) },
		"EndFetch": observationinstance.Registration.EndFetch,
	} {
		t.Run(name, func(t *testing.T) {
			for i := range 5000 {
				// Room for a second report, which would be an error.
				reports := make(chan respObservationMessage, 2)
				o := newObservation(message.Message{}, &Handler[*deregisterClient]{}, nil, reports)
				registration := registrationWait[*deregisterClient]{o: o}
				if name == "EndFetch" {
					require.True(t, registration.BeginFetch(false))
					require.True(t, registration.Refuse(errRefusedFirstResponse))
				}
				failed := make(chan struct{})
				var started atomic.Bool
				go func() {
					defer close(failed)
					started.Store(true)
					fail(registration)
				}()
				// Overlap the two: wait until the other goroutine runs, then a
				// varying moment. Yielding each time would miss the overlap,
				// never yielding would be slow on a single CPU.
				for n := 1; !started.Load(); n++ {
					if n%10000 == 0 {
						runtime.Gosched()
					}
				}
				for range i % 64 {
					started.Load()
				}
				counted := registration.BeginFetch(false)
				<-failed
				if counted {
					require.Equal(t, registrationPending, o.registrationState.Load(), "the registration failed while a response is fetched")
					registration.EndFetch()
				}
				require.Equal(t, registrationFailed, o.registrationState.Load())
				require.False(t, registration.BeginFetch(false), "nothing is fetched for a registration that failed")
				require.Len(t, reports, 1, "the failure is reported once")
				require.ErrorIs(t, (<-reports).err, errRefusedFirstResponse)
			}
		})
	}
}
