package mux_test

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// A handler of a router can discard its response.
func TestHandlerDiscardsResponse(t *testing.T) {
	handler := mux.ToHandler[*client.Conn](mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		discarder, ok := w.(mux.Discarder)
		require.True(t, ok)
		discarder.Discard()
	}))
	var cc *client.Conn
	w := responsewriter.New(pool.NewMessage(context.Background()), cc)
	handler(w, pool.NewMessage(context.Background()))
	code, _, discarded := w.Discarded()
	require.True(t, discarded)
	require.Equal(t, codes.Content, code)
}
