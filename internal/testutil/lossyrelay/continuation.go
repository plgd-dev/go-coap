package lossyrelay

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bodySize is that of bodies that need several blocks.
const bodySize = 4000

// NewHandler returns the handler of the server for RunLostContinuation.
func NewHandler(t *testing.T) mux.Handler {
	return mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		if r.Code() == codes.GET {
			assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, bodySize))))
			return
		}
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	})
}

// RunLostContinuation loses the network, once the first block of a transfer
// was sent, on connections to the server at addr that dial opens to a relay
// with short retransmissions. Only the transfer must fail: the connection must
// work once the network is back.
func RunLostContinuation(t *testing.T, addr string, dial func(t *testing.T, addr string) *client.Conn) {
	upload := func(ctx context.Context, cc *client.Conn) error {
		resp, err := cc.Post(ctx, "/a", message.AppOctets, bytes.NewReader(make([]byte, bodySize)))
		if err == nil {
			cc.ReleaseMessage(resp)
		}
		return err
	}
	download := func(ctx context.Context, cc *client.Conn) error {
		resp, err := cc.Get(ctx, "/a")
		if err == nil {
			cc.ReleaseMessage(resp)
		}
		return err
	}
	for name, request := range map[string]func(context.Context, *client.Conn) error{"Block1": upload, "Block2": download} {
		t.Run(name, func(t *testing.T) {
			r := New(t, addr)
			cc := dial(t, r.Addr())
			// The deadline is only for a request that never fails.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// A DTLS handshake must have ended before.
			require.NoError(t, cc.Ping(ctx))
			r.LoseAfter(1)
			err := request(ctx, cc)
			r.Restore()
			require.ErrorIs(t, err, client.ErrMessageNotAcknowledged)
			require.NoError(t, ctx.Err())
			require.NoError(t, cc.Context().Err(), "the connection was closed")
			require.NoError(t, request(ctx, cc))
		})
	}
}
