package client

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qRouteContextSession struct {
	qContextSession
}

func (s qRouteContextSession) Done() <-chan struct{} { return s.Context().Done() }

func newQRouteContextConn(t *testing.T) *Conn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cc := &Conn{session: qRouteContextSession{qContextSession{ctx: ctx}}, messagePool: pool.New(0, 0)}
	cc.Client = netclient.New[*Conn](cc, nil, message.GetToken, nil)
	cc.receivedMessageReader = netclient.NewReceivedMessageReader(cc, 1)
	return cc
}

// expiringContext is a context whose deadline the test expires explicitly, so
// the work before the expiry does not race a wall-clock timer. Its deadline is
// an hour ahead until expire moves it to the time of the expiry, so Deadline
// agrees with Err, and nothing that arms a timer from it fires early.
type expiringContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	mu       sync.Mutex
	err      error
}

func newExpiringContext() *expiringContext {
	return &expiringContext{
		Context:  context.Background(),
		deadline: time.Now().Add(time.Hour),
		done:     make(chan struct{}),
	}
}

func (c *expiringContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline, true
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) String() string { return "expiringContext" }

func (c *expiringContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *expiringContext) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.deadline = time.Now()
		c.err = context.DeadlineExceeded
		close(c.done)
	}
}

func TestQBlockExchangeCancellationReleasesRoutes(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "deadline"}[deadline], func(t *testing.T) {
			before := qBlockRetainedTokens.Load()
			cc := newQRouteContextConn(t)
			var ctx context.Context
			var cancel func()
			wantErr := context.Canceled
			if deadline {
				expiring := newExpiringContext()
				ctx, cancel = expiring, expiring.expire
				wantErr = context.DeadlineExceeded
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			exchange, err := cc.OpenQBlockExchange(ctx, []byte("context"))
			require.NoError(t, err)
			defer exchange.Close()
			_, err = exchange.NewToken()
			require.NoError(t, err)
			queued := cc.AcquireMessage(context.Background())
			queued.SetCode(codes.Content)
			queued.SetToken([]byte("context"))
			require.True(t, cc.routeQBlockResponse(queued))
			cc.ReleaseMessage(queued)
			cancel()
			<-ctx.Done()
			// NewToken reports context.Canceled for an expired deadline too, unlike
			// Receive, which returns ctx.Err().
			_, err = exchange.NewToken()
			require.ErrorIs(t, err, context.Canceled)
			// The exchange observes ctx through context.AfterFunc, whose callback
			// runs on its own goroutine after Done is closed; for a context that
			// is not from the context package, it starts after one more goroutine
			// sees Done closed. Wait until it has closed the route before
			// checking what the close released.
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				cc.qRoutesMu.Lock()
				defer cc.qRoutesMu.Unlock()
				assert.Empty(c, cc.qRoutes)
				assert.Zero(c, cc.qActiveRoutes)
				assert.Equal(c, before, qBlockRetainedTokens.Load())
			}, 5*time.Second, time.Millisecond)
			_, err = exchange.Receive(context.Background())
			require.ErrorIs(t, err, wantErr)
		})
	}
}

func TestQBlockRouteFailureReleasesTokensAndReturnsError(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	cc := newQRouteContextConn(t)
	token := message.Token("tracking-limit")
	exchange, err := cc.OpenQBlockExchange(context.Background(), token)
	require.NoError(t, err)
	wantErr := errors.New("replay tracking limit")

	cc.failQBlockRoute(token, wantErr)
	_, err = exchange.Receive(context.Background())
	require.ErrorIs(t, err, wantErr)
	require.Empty(t, cc.qRoutes)
	require.Zero(t, cc.qActiveRoutes)
	require.Equal(t, before, qBlockRetainedTokens.Load())
	exchange.Close()
}

func TestQBlockExchangeResponseUsesReceiveContext(t *testing.T) {
	cc := newQRouteContextConn(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("context"))
	require.NoError(t, err)
	defer exchange.Close()
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		response := cc.AcquireMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetToken([]byte("context"))
		require.True(t, cc.routeQBlockResponse(response))
		cc.ReleaseMessage(response)
		got, receiveErr := exchange.Receive(ctx)
		require.NoError(t, receiveErr)
		require.Same(t, ctx, got.Context())
		cc.ReleaseMessage(got)
		cancel()
	}
}

func TestQBlockExchangePreservesAuthenticatedSequenceAndReceiveContext(t *testing.T) {
	cc := newQRouteContextConn(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("authenticated"))
	require.NoError(t, err)
	defer exchange.Close()

	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken([]byte("authenticated"))
	observation.SetAuthenticatedSequenceNumber(response, 0x1000000)
	require.True(t, cc.routeQBlockResponse(response))
	cc.ReleaseMessage(response)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received, err := exchange.Receive(ctx)
	require.NoError(t, err)
	defer cc.ReleaseMessage(received)
	require.NoError(t, received.Context().Err(), "the receive context must remain active")
	sequence, ok := observation.AuthenticatedSequenceNumber(received.Context())
	require.True(t, ok)
	require.Equal(t, uint64(0x1000000), sequence)

	cancel()
	require.ErrorIs(t, received.Context().Err(), context.Canceled,
		"preserving metadata must not replace receive cancellation")
}
