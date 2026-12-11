package observation

import (
	"context"
	"testing"
	"time"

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

func TestUnprotectedErrorDoesNotChangeObservationState(t *testing.T) {
	o := &Observation[*ownershipClient]{}
	first := pool.NewMessage(context.Background())
	first.SetObserve(10)
	require.NoError(t, first.SetETag([]byte("valid")))
	require.True(t, o.wantBeNotified(first))

	// An unprotected OSCORE error is delivered, but its Observe and ETag
	// options do not count.
	unprotected := pool.NewMessage(oscore.ContextWithUnprotectedProcessingError(context.Background()))
	unprotected.SetCode(codes.Unauthorized)
	unprotected.SetObserve(1000)
	require.NoError(t, unprotected.SetETag([]byte("forged")))
	require.True(t, o.wantBeNotified(unprotected))
	require.Equal(t, []byte("valid"), o.etag())

	next := pool.NewMessage(context.Background())
	next.SetObserve(11)
	require.True(t, o.wantBeNotified(next), "a later notification is still fresh")
}
