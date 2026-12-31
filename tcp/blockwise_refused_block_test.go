package tcp

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// readSignal returns once the signal code is received.
func (c *rawTCPClient) readSignal(ctx context.Context, code codes.Code) {
	c.t.Helper()
	for {
		m := pool.NewMessage(ctx)
		n, err := m.UnmarshalWithDecoder(coder.DefaultCoder, c.buf)
		if err == nil {
			c.buf = c.buf[n:]
			if m.Code() == code {
				return
			}
			continue
		}
		require.ErrorIs(c.t, err, message.ErrShortRead)
		chunk := make([]byte, 1024)
		require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, err = c.conn.Read(chunk)
		require.NoError(c.t, err)
		c.buf = append(c.buf, chunk[:n]...)
	}
}

// A POST answered with a Block2 block 0 whose rest is not fetched is not sent
// again; see the UDP tests in udp/client/blockwise_refused_block_test.go.
func TestPostIsNotRepeatedForBlock2Response(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("unprotected error with Block2"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	for _, tt := range []struct {
		name    string
		opts    []Option
		code    codes.Code
		payload int
		wantErr error
	}{
		{name: "short block 0", code: codes.Changed, payload: 15, wantErr: blockwise.ErrRequestEntityIncomplete},
		{name: "unprotected OSCORE error", opts: []Option{options.WithOSCORE(processor)}, code: codes.Unauthorized, payload: 16},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			l, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer l.Close()
			cc, err := Dial(l.Addr().String(), append(tt.opts, options.WithBlockwise(true, blockwise.SZX16, time.Minute))...)
			require.NoError(t, err)
			defer cc.Close()
			conn, err := l.Accept()
			require.NoError(t, err)
			defer conn.Close()
			peer := &rawTCPClient{t: t, conn: conn}
			csm := pool.NewMessage(ctx)
			csm.SetCode(codes.CSM)
			csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
			peer.write(csm)
			// The CSM is handled once the client answers the ping after it.
			ping := pool.NewMessage(ctx)
			ping.SetCode(codes.Ping)
			ping.SetToken(message.Token{1})
			peer.write(ping)
			peer.readSignal(ctx, codes.Pong)

			type result struct {
				code codes.Code
				mark bool
				err  error
			}
			done := make(chan result, 1)
			go func() {
				resp, errP := cc.Post(ctx, "/apply", message.TextPlain, bytes.NewReader([]byte("once")))
				if errP != nil {
					done <- result{err: errP}
					return
				}
				defer cc.ReleaseMessage(resp)
				done <- result{code: resp.Code(), mark: oscore.IsUnprotectedProcessingError(resp.Context())}
			}()
			req := peer.read(ctx)
			block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
			require.NoError(t, err)
			resp := pool.NewMessage(ctx)
			resp.SetCode(tt.code)
			resp.SetToken(req.Token())
			resp.SetOptionUint32(message.Block2, block)
			resp.SetBody(bytes.NewReader(make([]byte, tt.payload)))
			peer.write(resp)

			got := <-done
			require.NoError(t, ctx.Err(), "Post must not wait for its context")
			if tt.wantErr != nil {
				require.ErrorIs(t, got.err, tt.wantErr)
			} else {
				require.NoError(t, got.err)
				require.Equal(t, tt.code, got.code)
				require.True(t, got.mark)
			}
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
			n, err := conn.Read(make([]byte, 1))
			require.Error(t, err)
			require.Zero(t, n, "the request went out again")
		})
	}
}
