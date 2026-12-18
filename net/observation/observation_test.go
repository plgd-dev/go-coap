package observation

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidSequenceNumber(t *testing.T) {
	type args struct {
		old             uint32
		new             uint32
		lastEventOccurs time.Time
		now             time.Time
	}

	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "(1 << 25)-1, 0, now-1s, now",
			args: args{
				old:             (1 << 25) - 1,
				new:             0,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: true,
		},
		{
			name: "0, 1, 0, now",
			args: args{
				new: 1,
				now: time.Now(),
			},
			want: true,
		},
		{
			name: "1582, 1583, now-1s, now",
			args: args{
				old:             1582,
				new:             1583,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: true,
		},
		{
			name: "1582, 1, now-129s, now",
			args: args{
				old:             1582,
				new:             1,
				lastEventOccurs: time.Now().Add(-time.Second * 129),
				now:             time.Now(),
			},
			want: true,
		},
		{
			name: "1582, 1, now-125s, now",
			args: args{
				old:             1582,
				new:             1,
				lastEventOccurs: time.Now().Add(-time.Second * 125),
				now:             time.Now(),
			},
			want: false,
		},
		{
			name: "1 << 23, 0, now-1s, now",
			args: args{
				old:             1 << 23,
				new:             0,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: false,
		},
		{
			name: "0, 1 << 23+1, now-1s, now",
			args: args{
				old:             0,
				new:             1<<23 + 1,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: false,
		},
		{
			name: "(1 << 24)+2, 1, now-1s, now",
			args: args{
				old:             1<<24 + 2,
				new:             1,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: false,
		},
		{
			name: "(1 << 24)-1, 1 << 24, now-1s, now",
			args: args{
				old:             1<<24 - 1,
				new:             1 << 24,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: true,
		},
		{
			name: "5, (1 << 24)+5, now-1s, now",
			args: args{
				old:             5,
				new:             1<<24 + 5,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: false,
		},
		{
			name: "1582, 1582, now-1s, now",
			args: args{
				old:             1582,
				new:             1582,
				lastEventOccurs: time.Now().Add(-time.Second),
				now:             time.Now(),
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ValidSequenceNumber(tt.args.old, tt.args.new, tt.args.lastEventOccurs, tt.args.now)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAuthenticatedSequenceNumberUsesFullValue(t *testing.T) {
	o := &Observation[*ownershipClient]{}
	for _, test := range []struct {
		sequence uint64
		observe  uint32
		want     bool
	}{
		{sequence: 0x800000, observe: 0x800000, want: true},
		{sequence: 0x1000000, observe: 0, want: true},
		{sequence: 0x800001, observe: 1, want: false},
	} {
		response := pool.NewMessage(context.Background())
		response.SetObserve(test.observe)
		SetAuthenticatedSequenceNumber(response, test.sequence)
		assert.Equal(t, test.want, o.wantBeNotified(response))
	}

	unprotected := &Observation[*ownershipClient]{}
	first := pool.NewMessage(context.Background())
	first.SetObserve(0x800000)
	require.True(t, unprotected.wantBeNotified(first))
	wrapped := pool.NewMessage(context.Background())
	wrapped.SetObserve(0)
	require.False(t, unprotected.wantBeNotified(wrapped), "unprotected Observe keeps 24-bit serial ordering")

	got, ok := AuthenticatedSequenceNumber(context.Background())
	require.False(t, ok)
	require.Zero(t, got)
}

func TestNewerAuthenticatedSequence(t *testing.T) {
	tests := []struct {
		name                   string
		next                   uint64
		hasNext                bool
		previous               uint64
		hasPrevious            bool
		wantNewer, wantOrdered bool
	}{
		{name: "both, newer", next: 2, hasNext: true, previous: 1, hasPrevious: true, wantNewer: true, wantOrdered: true},
		{name: "both, older", next: 1, hasNext: true, previous: 2, hasPrevious: true, wantOrdered: true},
		{name: "both, equal", next: 1, hasNext: true, previous: 1, hasPrevious: true, wantOrdered: true},
		{name: "Partial IV 0 after none", next: 0, hasNext: true, wantNewer: true, wantOrdered: true},
		{name: "none after Partial IV 0", hasPrevious: true, wantOrdered: true},
		{name: "neither"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newer, ordered := NewerAuthenticatedSequence(tt.next, tt.hasNext, tt.previous, tt.hasPrevious)
			require.Equal(t, tt.wantNewer, newer)
			require.Equal(t, tt.wantOrdered, ordered)
		})
	}
}

type observationState struct {
	obsSequence              uint32
	lastEvent                time.Time
	authenticatedSequence    uint64
	hasAuthenticatedSequence bool
	etag                     []byte
}

func (o *Observation[C]) state() observationState {
	o.private.mutex.Lock()
	defer o.private.mutex.Unlock()
	return observationState{
		obsSequence:              o.private.obsSequence,
		lastEvent:                o.private.lastEvent,
		authenticatedSequence:    o.private.authenticatedSequence,
		hasAuthenticatedSequence: o.private.hasAuthenticatedSequence,
		etag:                     append([]byte(nil), o.private.etag...),
	}
}

// newNotification returns a notification for the observation of
// newObserveRequest. A non-zero authenticatedSequence marks it as protected by
// OSCORE with that Partial IV.
func newNotification(observe uint32, etag string, authenticatedSequence uint64) *pool.Message {
	r := pool.NewMessage(context.Background())
	r.SetCode(codes.Content)
	r.SetToken(message.Token("observe"))
	r.SetObserve(observe)
	if etag != "" {
		_ = r.SetETag([]byte(etag))
	}
	if authenticatedSequence != 0 {
		SetAuthenticatedSequenceNumber(r, authenticatedSequence)
	}
	return r
}

func TestUnprotectedErrorIsNotDeliveredToActiveObservation(t *testing.T) {
	unprotectedErrors := []struct {
		name string
		ctx  func(context.Context) context.Context
		code codes.Code
	}{
		{name: "processing error", ctx: oscore.ContextWithUnprotectedProcessingError, code: codes.Unauthorized},
		{name: "proxy error", ctx: oscore.ContextWithUnprotectedProxyError, code: codes.BadGateway},
	}
	for _, authenticated := range []bool{false, true} {
		for _, unprotectedError := range unprotectedErrors {
			for _, withObserve := range []bool{false, true} {
				name := fmt.Sprintf("%s/authenticated=%t/observe=%t", unprotectedError.name, authenticated, withObserve)
				t.Run(name, func(t *testing.T) {
					sequence := func(s uint64) uint64 {
						if authenticated {
							return s
						}
						return 0
					}
					cc := &deregisterClient{ctx: context.Background()}
					handler, sent := newDeregisterHandler(cc)
					cc.onWrite = func() {
						require.True(t, handler.HandleNotification(newNotification(10, "valid", sequence(100))))
					}
					var delivered []uint32
					o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(r *pool.Message) {
						observe, err := r.Observe()
						require.NoError(t, err)
						delivered = append(delivered, observe)
					})
					require.NoError(t, err)
					require.NotNil(t, o)
					require.Equal(t, []uint32{10}, delivered)
					before := o.state()

					// Anyone on the path could have sent it: it is matched, so
					// not passed on, but neither delivered nor acted on.
					unprotected := pool.NewMessage(unprotectedError.ctx(context.Background()))
					unprotected.SetCode(unprotectedError.code)
					unprotected.SetToken(message.Token("observe"))
					if withObserve {
						unprotected.SetObserve(1000)
						require.NoError(t, unprotected.SetETag([]byte("forged")))
					}
					require.True(t, handler.HandleNotification(unprotected))
					require.Equal(t, []uint32{10}, delivered, "an unprotected error must not reach the callback")
					require.False(t, o.Canceled(), "an unprotected error must not end the observation")
					require.Equal(t, before, o.state(), "an unprotected error must not change the observation state")
					require.Equal(t, []byte("valid"), o.etag())
					requireNotDeregistered(t, sent)

					require.True(t, handler.HandleNotification(newNotification(11, "next", sequence(101))))
					require.Equal(t, []uint32{10, 11}, delivered, "the next notification is still fresh")
					require.Equal(t, []byte("next"), o.etag())
					require.False(t, o.Canceled())
				})
			}
		}
	}
}
