package client

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// tcpOSCORERefreshPeer is a peer that has accepted a registration. notified
// gets the code of every response that reaches the application outside of Do
// and that is authenticated or not marked as an unprotected error.
type tcpOSCORERefreshPeer struct {
	// managed tells that DoObserve made the observation.
	managed bool
	*tcpOSCOREObservePeer
	notified chan codes.Code
}

// forTCPOSCOREObservers runs test twice: for an observation made by DoObserve,
// and for one registered with WriteMessage, which gets its notifications in
// the handler.
func forTCPOSCOREObservers(t *testing.T, test func(t *testing.T, p *tcpOSCORERefreshPeer)) {
	for name, managed := range map[string]bool{"DoObserve": true, "WriteMessage": false} {
		t.Run(name, func(t *testing.T) { test(t, newTCPOSCORERefreshPeer(t, managed)) })
	}
}

func newTCPOSCORERefreshPeer(t *testing.T, managed bool) *tcpOSCORERefreshPeer {
	t.Helper()
	p := &tcpOSCORERefreshPeer{managed: managed, notified: make(chan codes.Code, 16)}
	notify := func(r *pool.Message) {
		if !oscore.IsUnprotectedError(r.Context()) {
			p.notified <- r.Code()
		}
	}
	p.tcpOSCOREObservePeer = newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.Errors = func(error) {}
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) { notify(r) }
	})
	p.cc.peerBlockWiseTranferEnabled.Store(true)
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)
	req := p.registrationRequest(t)
	registered := make(chan error, 1)
	go func() {
		if !managed {
			registered <- p.cc.WriteMessage(req)
			return
		}
		_, err := p.cc.DoObserve(req, notify)
		registered <- err
	}()
	_, p.registration = p.request(t)
	p.deliver(p.notification(t, p.registration))
	require.NoError(t, <-registered)
	<-p.notified
	return p
}

// patience is a time without a notification after which the observation goes on.
func (p *tcpOSCORERefreshPeer) patience() time.Duration {
	if p.managed {
		return time.Hour
	}
	return tcpOSCOREObserveCancelBackstop - 10*time.Second
}

func (p *tcpOSCORERefreshPeer) registrationRequest(t *testing.T) *pool.Message {
	t.Helper()
	req, err := p.cc.NewObserveRequest(context.Background(), "/owned")
	require.NoError(t, err)
	return req
}

// refresh sends the registration once more with WriteMessage and returns the
// exchange of that request.
func (p *tcpOSCORERefreshPeer) refresh(t *testing.T) oscore.Exchange {
	t.Helper()
	require.NoError(t, p.cc.WriteMessage(p.registrationRequest(t)))
	_, exchange := p.request(t)
	return exchange
}

// do runs Do with req in the background. The returned channel gets the code
// of the response.
func (p *tcpOSCORERefreshPeer) do(req *pool.Message) <-chan codes.Code {
	responded := make(chan codes.Code, 1)
	go func() {
		if resp, err := p.cc.Do(req); err == nil {
			responded <- resp.Code()
		}
	}()
	return responded
}

// protect makes a response to exchange. Its Partial IV is above that of every
// response made earlier.
func (p *tcpOSCORERefreshPeer) protect(t *testing.T, exchange oscore.Exchange, code codes.Code, options ...message.Option) message.Message {
	t.Helper()
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: code, Token: p.token, Options: options, Payload: make([]byte, 16),
	}, exchange)
	require.NoError(t, err)
	return response
}

func (p *tcpOSCORERefreshPeer) notification(t *testing.T, exchange oscore.Exchange) message.Message {
	t.Helper()
	return p.protect(t, exchange, codes.Content, message.Option{ID: message.Observe})
}

func (p *tcpOSCORERefreshPeer) deliver(response message.Message) {
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	p.cc.ProcessReceivedMessage(msg)
}

func (p *tcpOSCORERefreshPeer) requireDelivered(t *testing.T, response message.Message) {
	t.Helper()
	p.deliver(response)
	require.Len(t, p.notified, 1, "the response was lost")
	<-p.notified
}

func (p *tcpOSCORERefreshPeer) requireRefused(t *testing.T, response message.Message) {
	t.Helper()
	p.deliver(response)
	require.Empty(t, p.notified, "the response was delivered")
}

// requirePlaintextRefused sends the unprotected errors that any party on the
// path can make up, and checks that no unprotected response gets through
// because of them.
func (p *tcpOSCORERefreshPeer) requirePlaintextRefused(t *testing.T) {
	t.Helper()
	for _, code := range []codes.Code{codes.Unauthorized, codes.Unauthorized, codes.Content, codes.NotFound} {
		p.requireRefused(t, message.Message{Code: code, Token: p.token})
	}
}

// Unprotected errors, which any party on the path can send, and time do not
// end an observation while a refresh of it (RFC 7641 section 3.3.1) waits for
// its response.
func TestTCPOSCORERefreshKeepsObservation(t *testing.T) {
	forTCPOSCOREObservers(t, func(t *testing.T, p *tcpOSCORERefreshPeer) {
		for range 2 {
			refresh := p.refresh(t)
			p.requirePlaintextRefused(t)
			p.cc.CheckExpirations(time.Now().Add(p.patience()))
			p.requirePlaintextRefused(t)
			p.requireDelivered(t, p.notification(t, refresh))
			p.requireDelivered(t, p.notification(t, refresh))
		}
		// One that is not answered may be sent again.
		p.refresh(t)
		p.requirePlaintextRefused(t)
		refresh := p.refresh(t)
		p.requirePlaintextRefused(t)
		p.requireDelivered(t, p.notification(t, refresh))
		p.requireDelivered(t, p.protect(t, refresh, codes.NotFound))
		_, ok := p.exchange(t)
		require.False(t, ok, "the exchange outlived the observation")
	})
}

func TestTCPOSCORERefreshWithDoKeepsObservation(t *testing.T) {
	forTCPOSCOREObservers(t, func(t *testing.T, p *tcpOSCORERefreshPeer) {
		// This one gives up.
		ctx, cancel := context.WithCancel(context.Background())
		req := p.registrationRequest(t)
		req.SetContext(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := p.cc.Do(req)
			done <- err
		}()
		_, refresh := p.request(t)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		p.requirePlaintextRefused(t)
		p.requireDelivered(t, p.notification(t, refresh))

		responded := p.do(p.registrationRequest(t))
		_, refresh = p.request(t)
		p.deliver(p.notification(t, refresh))
		select {
		case code := <-responded:
			require.Equal(t, codes.Content, code)
		case <-time.After(3 * time.Second):
			t.Fatal("the refresh did not get its response")
		}
		p.requireDelivered(t, p.notification(t, refresh))
	})
}

func TestTCPOSCOREUnsentRefreshKeepsObservation(t *testing.T) {
	forTCPOSCOREObservers(t, func(t *testing.T, p *tcpOSCORERefreshPeer) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := p.registrationRequest(t)
		req.SetContext(ctx)
		require.Error(t, p.cc.WriteMessage(req))
		p.requirePlaintextRefused(t)
		p.requireDelivered(t, p.notification(t, p.registration))
	})
}

// The end of an observation ends it also while a refresh waits.
func TestTCPOSCORERefreshOfReleasedObservationExpires(t *testing.T) {
	p := newTCPOSCORERefreshPeer(t, true)
	p.refresh(t)
	p.cc.CancelObservation(p.token)
	p.cc.CheckExpirations(time.Now().Add(time.Hour))
	_, ok := p.exchange(t)
	require.False(t, ok, "the exchange outlived the observation")
}

// A refresh whose write fails does not bring back an observation that ended
// meanwhile.
func TestTCPOSCOREUnsentRefreshOfReleasedObservation(t *testing.T) {
	p := newTCPOSCORERefreshPeer(t, true)
	previous, ok := p.exchange(t)
	require.True(t, ok)
	p.refresh(t)
	current, ok := p.exchange(t)
	require.True(t, ok)
	p.cc.CancelObservation(p.token)
	p.cc.rollbackTCPOSCOREWrite(string(p.token), current.exchange, current, previous, true)
	restored, ok := p.exchange(t)
	require.True(t, ok)
	require.False(t, restored.activeObservation())
	require.True(t, restored.registration.released.Load(), "late notifications still answer a request")
	p.cc.CheckExpirations(time.Now().Add(time.Hour))
	_, ok = p.exchange(t)
	require.False(t, ok, "the exchange outlived the observation")
}

// A cancellation sent while a refresh is written stays when the write of the
// refresh fails, and the registration before the refresh stays when the write of
// that cancellation fails as well.
func TestTCPOSCOREUnsentRefreshWithCancellation(t *testing.T) {
	// accepted refreshes came before the one that is not sent.
	start := func(t *testing.T, accepted int) (p *tcpOSCORERefreshPeer, cancellation oscore.Exchange, rollbackCancellation func()) {
		p = newTCPOSCORERefreshPeer(t, false)
		for range accepted {
			p.registration = p.refresh(t)
			p.requireDelivered(t, p.notification(t, p.registration))
		}
		registered, ok := p.exchange(t)
		require.True(t, ok)
		p.refresh(t)
		refreshed, ok := p.exchange(t)
		require.True(t, ok)
		req := p.registrationRequest(t)
		req.SetObserve(1)
		require.NoError(t, p.cc.WriteMessage(req))
		_, cancellation = p.request(t)
		canceled, ok := p.exchange(t)
		require.True(t, ok)
		require.NotNil(t, canceled.cancelContext)
		p.cc.rollbackTCPOSCOREWrite(string(p.token), refreshed.exchange, refreshed, registered, true)
		return p, cancellation, func() {
			p.cc.rollbackTCPOSCOREWrite(string(p.token), canceled.cancelExchange, canceled, refreshed, true)
		}
	}
	for accepted := range 2 {
		t.Run(fmt.Sprintf("sent, %d accepted", accepted), func(t *testing.T) {
			p, cancellation, _ := start(t, accepted)
			p.requirePlaintextRefused(t)
			p.requireDelivered(t, p.notification(t, p.registration))
			p.requireDelivered(t, p.protect(t, cancellation, codes.Content))
			_, ok := p.exchange(t)
			require.False(t, ok, "the exchange outlived the observation")
		})
		t.Run(fmt.Sprintf("not sent, %d accepted", accepted), func(t *testing.T) {
			p, _, rollbackCancellation := start(t, accepted)
			rollbackCancellation()
			current, ok := p.exchange(t)
			require.True(t, ok)
			require.Nil(t, current.cancelContext)
			p.requirePlaintextRefused(t)
			p.requireDelivered(t, p.notification(t, p.registration))
		})
	}
}

// The writes of refreshes may overlap. When some fail, in any order, the last
// one that was sent stays, or the registration before them.
func TestTCPOSCOREUnsentOverlappingRefreshes(t *testing.T) {
	for _, failed := range [][]int{{0, 1}, {1, 0}, {0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}, {1, 2}, {2, 1}, {0, 2}, {2, 0}} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			p := newTCPOSCORERefreshPeer(t, false)
			registered, ok := p.exchange(t)
			require.True(t, ok)
			entries := []tcpOSCOREExchange{registered}
			exchanges := []oscore.Exchange{p.registration}
			for range slices.Max(failed) + 1 {
				exchanges = append(exchanges, p.refresh(t))
				entry, exists := p.exchange(t)
				require.True(t, exists)
				entries = append(entries, entry)
			}
			for _, i := range failed {
				p.cc.rollbackTCPOSCOREWrite(string(p.token), entries[i+1].exchange, entries[i+1], entries[i], true)
			}
			sent := len(entries) - 1
			for slices.Contains(failed, sent-1) {
				sent--
			}
			current, ok := p.exchange(t)
			require.True(t, ok)
			require.Equal(t, entries[sent].exchange, current.exchange)
			p.requirePlaintextRefused(t)
			p.requireDelivered(t, p.notification(t, exchanges[sent]))
		})
	}
}

// A cancellation of a refresh that is replaced before its write fails stays with
// the registration before it.
func TestTCPOSCOREUnsentOverlappingRefreshesWithCancellation(t *testing.T) {
	p := newTCPOSCORERefreshPeer(t, false)
	registered, ok := p.exchange(t)
	require.True(t, ok)
	p.refresh(t)
	first, ok := p.exchange(t)
	require.True(t, ok)
	req := p.registrationRequest(t)
	req.SetObserve(1)
	require.NoError(t, p.cc.WriteMessage(req))
	_, cancellation := p.request(t)
	canceled, ok := p.exchange(t)
	require.True(t, ok)
	require.NotNil(t, canceled.cancelContext)
	p.refresh(t)
	second, ok := p.exchange(t)
	require.True(t, ok)

	p.cc.rollbackTCPOSCOREWrite(string(p.token), first.exchange, first, registered, true)
	p.cc.rollbackTCPOSCOREWrite(string(p.token), second.exchange, second, canceled, true)
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, registered.exchange, current.exchange)
	require.Equal(t, canceled.cancelExchange, current.cancelExchange)
	p.requireDelivered(t, p.notification(t, p.registration))
	p.requireDelivered(t, p.protect(t, cancellation, codes.Content))
}

// An observation stays active after a time without a notification, unless it was
// not made with DoObserve: then each notification extends the time, and it
// expires after the last one.
func TestTCPOSCOREObservationWithoutNotification(t *testing.T) {
	forTCPOSCOREObservers(t, func(t *testing.T, p *tcpOSCORERefreshPeer) {
		clock := time.Now()
		p.cc.oscoreNow = func() time.Time { return clock }
		pass := func(d time.Duration) {
			clock = clock.Add(d)
			p.cc.CheckExpirations(clock)
			p.requirePlaintextRefused(t)
		}
		for range 3 {
			pass(p.patience())
			p.requireDelivered(t, p.notification(t, p.registration))
		}
		pass(tcpOSCOREObserveCancelBackstop)
		if p.managed {
			p.requireDelivered(t, p.notification(t, p.registration))
			return
		}
		p.requireNoOSCOREState(t)
		p.requireRefused(t, p.notification(t, p.registration))
	})
}

// A registration that is sent again and never answered expires too, if it was not
// made with DoObserve.
func TestTCPOSCOREUnansweredRefreshExpires(t *testing.T) {
	p := newTCPOSCORERefreshPeer(t, false)
	refresh := p.refresh(t)
	p.cc.CheckExpirations(time.Now().Add(tcpOSCOREObserveCancelBackstop + time.Second))
	_, ok := p.exchange(t)
	require.False(t, ok)
	p.requireRefused(t, p.notification(t, refresh))
}

// A refresh does not expire before the observation, also when nothing checks the
// expirations.
func TestTCPOSCORELateResponseToRefresh(t *testing.T) {
	forTCPOSCOREObservers(t, func(t *testing.T, p *tcpOSCORERefreshPeer) {
		refresh := p.refresh(t)
		p.cc.oscoreMu.Lock()
		p.cc.oscoreNow = func() time.Time { return time.Now().Add(p.patience()) }
		p.cc.oscoreMu.Unlock()
		p.requireDelivered(t, p.notification(t, refresh))
	})
}

// A registration refreshes nothing when another observer registered the one it
// replaces, or when that one has ended or never got a response.
func TestTCPOSCORERegistrationThatRefreshesNothing(t *testing.T) {
	t.Run("another observer", func(t *testing.T) {
		p := newTCPOSCORERefreshPeer(t, false)
		req := p.registrationRequest(t)
		go func() { _, _ = p.cc.DoObserve(req, func(*pool.Message) {}) }()
		p.request(t)
		exchange, ok := p.exchange(t)
		require.True(t, ok)
		require.False(t, exchange.activeObservation())
	})
	for name, end := range map[string]func(*tcpOSCOREExchange){
		"ended":          func(e *tcpOSCOREExchange) { e.answered = true },
		"never answered": func(e *tcpOSCOREExchange) { e.notified = false },
	} {
		t.Run(name, func(t *testing.T) {
			p := newTCPOSCORERefreshPeer(t, false)
			p.cc.oscoreMu.Lock()
			previous := p.cc.oscoreExchanges[string(p.token)]
			end(&previous)
			p.cc.oscoreExchanges[string(p.token)] = previous
			p.cc.oscoreMu.Unlock()
			p.refresh(t)
			exchange, ok := p.exchange(t)
			require.True(t, ok)
			require.False(t, exchange.activeObservation())
		})
	}
}
