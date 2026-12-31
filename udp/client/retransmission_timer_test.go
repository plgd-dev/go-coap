package client

import (
	"context"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// timedConn is a connection whose session records when each message is
// written. It must be used in a synctest bubble, whose clock is the time.
type timedConn struct {
	*Conn
	session *recordingSession
	// onClose holds the callbacks that a session runs when it ends.
	onClose []EventFunc

	mu   sync.Mutex
	sent []time.Time
}

// onCloseSession is a recordingSession that keeps the OnClose callbacks.
type onCloseSession struct {
	*recordingSession
	add func(EventFunc)
}

func (s onCloseSession) AddOnClose(f EventFunc) { s.add(f) }

// newTimedConn returns a connection with the default transmission parameters.
// With periodic, the default periodic runner checks its expirations, as
// udp.Client does.
func newTimedConn(periodic bool) *timedConn {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	c := &timedConn{session: session}
	c.Conn = NewConnWithOpts(onCloseSession{
		recordingSession: session,
		add:              func(f EventFunc) { c.onClose = append(c.onClose, f) },
	}, &cfg)
	session.writeHook = func(*pool.Message) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.sent = append(c.sent, time.Now())
	}
	if periodic {
		cfg.PeriodicRunner(func(now time.Time) bool {
			c.CheckExpirations(now)
			return c.Context().Err() == nil
		})
	}
	return c
}

func (c *timedConn) sentAt() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.sent...)
}

// newConfirmable returns a confirmable GET with message ID 1.
func (c *timedConn) newConfirmable() *pool.Message {
	req := c.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(1)
	req.SetToken(message.Token{1})
	return req
}

// close ends the connection and lets the periodic runner see that.
func (c *timedConn) close(t *testing.T) {
	t.Helper()
	require.NoError(t, c.Close())
	time.Sleep(5 * time.Second)
}

// requireBackOff checks the transmission times of a message that was never
// acknowledged: the first gap is the random initial timeout and each next one
// is twice the one before (RFC 7252 §4.2).
func requireBackOff(t *testing.T, sent []time.Time) {
	t.Helper()
	const tolerance = time.Millisecond
	require.Len(t, sent, 5, "one transmission and MAX_RETRANSMIT retransmissions")
	first := sent[1].Sub(sent[0])
	require.GreaterOrEqual(t, first, 2*time.Second, "ACK_TIMEOUT")
	require.LessOrEqual(t, first, 3*time.Second+tolerance, "ACK_TIMEOUT * ACK_RANDOM_FACTOR")
	for i := 2; i < len(sent); i++ {
		require.InDelta(t, first<<(i-1), sent[i].Sub(sent[i-1]), float64(tolerance), "gap %d", i)
	}
}

// A confirmable message is retransmitted when its ACK timeout ends, not at the
// next tick of the periodic runner, and fails when the timeout of its last
// retransmission ends.
func TestRetransmissionFollowsAcknowledgeTimeout(t *testing.T) {
	for name, periodic := range map[string]bool{
		"default periodic runner": true,
		"no periodic runner":      false,
	} {
		t.Run(name, func(t *testing.T) {
			// The initial timeout is random, so try a few.
			for range 20 {
				synctest.Test(t, func(t *testing.T) {
					c := newTimedConn(periodic)
					defer c.close(t)
					req := c.newConfirmable()
					defer c.ReleaseMessage(req)

					err := c.writeMessage(req)
					failedAt := time.Now()
					require.ErrorIs(t, err, ErrMessageNotAcknowledged)
					sent := c.sentAt()
					requireBackOff(t, sent)
					first := sent[1].Sub(sent[0])
					require.InDelta(t, 16*first, failedAt.Sub(sent[4]), float64(time.Millisecond))
					require.Zero(t, midHandlerCount(c.Conn))

					time.Sleep(5 * time.Minute)
					require.Len(t, c.sentAt(), 5, "nothing is sent after the exchange has ended")
				})
			}
		})
	}
}

// A CoAP ping is a confirmable message too.
func TestPingRetransmissionFollowsAcknowledgeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTimedConn(true)
		defer c.close(t)
		_, err := c.AsyncPing(func() {})
		require.NoError(t, err)
		time.Sleep(5 * time.Minute)
		requireBackOff(t, c.sentAt())
		require.Zero(t, midHandlerCount(c.Conn))
	})
}

// A retransmission that is lost locally backs off as one that was sent.
func TestLostRetransmissionFollowsAcknowledgeTimeout(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	synctest.Test(t, func(t *testing.T) {
		c := newTimedConn(true)
		defer c.close(t)
		c.session.setWriteError(os.NewSyscallError("sendmsg", errTransientSend))
		req := c.newConfirmable()
		defer c.ReleaseMessage(req)
		require.ErrorIs(t, c.writeMessage(req), ErrMessageNotAcknowledged)
		requireBackOff(t, c.sentAt())
	})
}

// A retransmission whose write fails for another reason is retried by the
// periodic runner, not in a loop by the timer, whose timeout has ended.
func TestFailedRetransmissionIsLeftToPeriodicRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTimedConn(false)
		defer c.close(t)
		req := c.newConfirmable()
		defer c.ReleaseMessage(req)
		require.NoError(t, c.writeMessageAsync(req))
		c.session.setWriteError(context.DeadlineExceeded)
		time.Sleep(time.Minute)
		require.Len(t, c.sentAt(), 2)

		c.session.setWriteError(nil)
		c.CheckExpirations(time.Now())
		require.Len(t, c.sentAt(), 3)
		time.Sleep(7 * time.Second)
		require.Len(t, c.sentAt(), 4, "the timer runs again after the write succeeded")
	})
}

// Without an ACK timeout the periodic runner spaces the retransmissions; a
// timer would send them all at once.
func TestRetransmissionWithoutAcknowledgeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTimedConn(false)
		defer c.close(t)
		c.Transmission().SetTransmissionAcknowledgeTimeout(0)
		req := c.newConfirmable()
		defer c.ReleaseMessage(req)
		require.NoError(t, c.writeMessageAsync(req))
		time.Sleep(time.Minute)
		require.Len(t, c.sentAt(), 1)
		c.CheckExpirations(time.Now())
		require.Len(t, c.sentAt(), 2)
	})
}

// An ACK, a Reset, a cancellation and the end of the connection each stop the
// retransmissions and the timer. synctest.Test also fails if a goroutine is
// left when the test ends.
func TestRetransmissionTimerStops(t *testing.T) {
	answer := func(typ message.Type) func(*testing.T, *timedConn, context.CancelFunc) {
		return func(_ *testing.T, c *timedConn, _ context.CancelFunc) {
			msg := c.AcquireMessage(context.Background())
			defer c.ReleaseMessage(msg)
			msg.SetType(typ)
			msg.SetCode(codes.Empty)
			msg.SetMessageID(1)
			c.handleSpecialMessages(msg)
		}
	}
	for name, end := range map[string]func(*testing.T, *timedConn, context.CancelFunc){
		"ACK":              answer(message.Acknowledgement),
		"Reset":            answer(message.Reset),
		"context canceled": func(_ *testing.T, _ *timedConn, cancel context.CancelFunc) { cancel() },
		"close":            func(t *testing.T, c *timedConn, _ context.CancelFunc) { require.NoError(t, c.Close()) },
		// The session ends by itself, e.g. as its read loop failed.
		"session end": func(t *testing.T, c *timedConn, _ context.CancelFunc) {
			require.NoError(t, c.session.Close())
			for _, f := range c.onClose {
				f()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newTimedConn(true)
				defer c.close(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				req := c.newConfirmable()
				defer c.ReleaseMessage(req)
				req.SetContext(ctx)
				written := make(chan error, 1)
				go func() { written <- c.writeMessage(req) }()

				// After the first retransmission, before the second.
				time.Sleep(5 * time.Second)
				require.Len(t, c.sentAt(), 2)
				element, ok := c.midHandlerContainer.Load(1)
				require.True(t, ok)
				end(t, c, cancel)
				err := <-written
				if name == "ACK" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}

				require.True(t, element.isRetransmitTimerStopped())
				require.False(t, element.retransmitTimer.Stop(), "the timer must not be pending")
				time.Sleep(5 * time.Minute)
				require.Len(t, c.sentAt(), 2)
			})
		})
	}
}

// The timer of an exchange that ended while its message was being written is
// not started.
func TestRetransmissionTimerDoesNotStartAfterExchangeEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTimedConn(false)
		defer c.close(t)
		req := c.newConfirmable()
		defer c.ReleaseMessage(req)
		_, firstWriteEnded, err := c.prepareWriteMessage(req, nil, nil, nil)
		require.NoError(t, err)
		element, ok := c.midHandlerContainer.Load(1)
		require.True(t, ok)
		require.True(t, c.removeMidHandlerIfCurrent(1, element))
		firstWriteEnded()
		require.Nil(t, element.retransmitTimer)
	})
}
