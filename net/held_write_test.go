package net

import (
	"context"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/stretchr/testify/require"
)

// A write whose exchange ended while it waited for its turn is not sent,
// although the held cancel keeps its context alive: only a write already
// sending its message is protected from the end of the exchange.
func TestWriteNotSentAfterHeldCancelRequested(t *testing.T) {
	for _, transport := range []string{"stream", udpNetwork} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := writecontext.WithHeldCancel(context.Background())
			release := writecontext.HoldCancel(ctx) // the write holds the cancel from its start
			defer release()
			cancel() // the exchange ends while the write waits for its turn
			require.NoError(t, ctx.Err())

			var write func() error
			switch transport {
			case "stream":
				raw, peer := net.Pipe()
				defer peer.Close()
				go func() {
					buf := make([]byte, 64)
					for {
						if _, err := peer.Read(buf); err != nil {
							return
						}
					}
				}()
				conn := NewConn(raw)
				defer conn.Close()
				write = func() error { return conn.WriteWithContext(ctx, []byte("frame")) }
			case udpNetwork:
				conn, err := NewListenUDP("udp4", "127.0.0.1:0")
				require.NoError(t, err)
				defer conn.Close()
				addr := conn.LocalAddr().(*net.UDPAddr)
				write = func() error { return conn.WriteWithContext(ctx, addr, []byte("frame")) }
			}
			err := write()
			require.ErrorIs(t, err, context.Canceled)
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
		})
	}
}
