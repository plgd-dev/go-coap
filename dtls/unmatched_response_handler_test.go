package dtls_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// The UnmatchedResponseHandler of a server claims a notification that its
// connection does not know: it is acknowledged, and one that the handler does
// not claim is reset.
func TestServerUnmatchedResponseHandler(t *testing.T) {
	b := newBlockedHandlerServer(t, options.WithUnmatchedResponseHandler(
		func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) bool {
			return bytes.Equal(r.Token(), []byte{0x01})
		}))
	for _, test := range []struct {
		token byte
		want  []byte
	}{
		{token: 0x01, want: []byte{0x60, 0x00, 0x12, 0x01}},
		{token: 0x02, want: []byte{0x70, 0x00, 0x12, 0x02}},
	} {
		require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
		// CON 2.05, Observe 2, payload "x".
		_, err := b.clientSide.Write([]byte{0x41, 0x45, 0x12, test.token, test.token, 0x61, 0x02, 0xff, 'x'})
		require.NoError(t, err)
		select {
		case datagram := <-b.received:
			require.Equal(t, test.want, datagram)
		case <-time.After(Timeout):
			t.Fatal("no reply to the notification")
		}
	}
}
