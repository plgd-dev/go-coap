package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relayWithChangedToken forwards two requests with 8-byte tokens and their
// responses. The first response is not delivered, and firstArrived is called
// when the first request comes. The Block2 continuation of the second request
// goes to the server with the token of the first one, and its response back
// with the token the client expects.
func relayWithChangedToken(front net.PacketConn, back net.Conn, firstArrived func()) error {
	deadline := time.Now().Add(5 * time.Second)
	if err := front.SetReadDeadline(deadline); err != nil {
		return err
	}
	if err := back.SetReadDeadline(deadline); err != nil {
		return err
	}
	var peer net.Addr
	receive := func() ([]byte, error) {
		buf := make([]byte, 2048)
		n, from, err := front.ReadFrom(buf)
		peer = from
		return buf[:n], err
	}
	exchange := func(request []byte) ([]byte, error) {
		if _, err := back.Write(request); err != nil {
			return nil, err
		}
		buf := make([]byte, 2048)
		n, err := back.Read(buf)
		return buf[:n], err
	}
	token := func(datagram []byte) []byte { return datagram[4:12] }

	first, err := receive()
	if err != nil {
		return err
	}
	firstArrived()
	second, err := receive()
	if err != nil {
		return err
	}
	if _, err = exchange(first); err != nil {
		return err
	}
	response, err := exchange(second)
	if err != nil {
		return err
	}
	if _, err = front.WriteTo(response, peer); err != nil {
		return err
	}
	continuation, err := receive()
	if err != nil {
		return err
	}
	copy(token(continuation), token(first))
	response, err = exchange(continuation)
	if err != nil {
		return err
	}
	copy(token(response), token(second))
	_, err = front.WriteTo(response, peer)
	return err
}

// OSCORE does not protect the token. A Block2 continuation that reaches the
// server with the token of another request gets the block of its own response
// when the Request-Tag tells the requests apart. Otherwise, the ETag shows that
// the block belongs to another response, and the request fails.
func TestOSCOREUDPBlock2ContinuationWithChangedToken(t *testing.T) {
	tests := []struct {
		name       string
		code       codes.Code
		response   codes.Code
		requestTag []byte
		separate   bool
		wantErr    bool
	}{
		{name: "POST", code: codes.POST, response: codes.Changed},
		{name: "POST with an error response", code: codes.POST, response: codes.Forbidden},
		{name: "FETCH with an error response", code: codes.FETCH, response: codes.Forbidden},
		{name: "POST with one Request-Tag", code: codes.POST, response: codes.Changed, requestTag: []byte("app"), wantErr: true},
		{name: "POST answered by WriteMessage", code: codes.POST, response: codes.Changed, separate: true, wantErr: true},
		{name: "DELETE", code: codes.DELETE, response: codes.Deleted, wantErr: true},
		{name: "DELETE answered by WriteMessage", code: codes.DELETE, response: codes.Deleted, separate: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			var calls atomic.Int32
			server := udp.NewServer(
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
					body := bytes.NewReader(bytes.Repeat([]byte{'0' + byte(calls.Add(1))}, 2000))
					if !tt.separate {
						assert.NoError(t, w.SetResponse(tt.response, message.TextPlain, body))
						return
					}
					resp := w.Conn().AcquireMessage(req.Context())
					defer w.Conn().ReleaseMessage(resp)
					resp.SetCode(tt.response)
					resp.SetType(message.NonConfirmable)
					resp.SetToken(req.Token())
					resp.SetBody(body)
					assert.NoError(t, w.Conn().WriteMessage(resp))
				}),
			)
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-served)
			}()

			front, err := net.ListenPacket("udp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = front.Close() }()
			back, err := net.Dial("udp", listener.LocalAddr().String())
			require.NoError(t, err)
			defer func() { _ = back.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			firstCtx, cancelFirst := context.WithCancel(ctx)
			defer cancelFirst()
			relayed := make(chan error, 1)
			go func() { relayed <- relayWithChangedToken(front, back, cancelFirst) }()

			cc, err := udp.Dial(front.LocalAddr().String(),
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { _ = cc.Close() }()
			do := func(ctx context.Context) (*pool.Message, error) {
				req := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(req)
				token, errT := message.GetToken()
				require.NoError(t, errT)
				req.SetCode(tt.code)
				req.SetToken(token)
				// Without acknowledgements each request has one response.
				req.SetType(message.NonConfirmable)
				require.NoError(t, req.SetPath("/resource"))
				if tt.requestTag != nil {
					require.NoError(t, req.SetRequestTag(tt.requestTag))
				}
				if tt.code != codes.DELETE {
					req.SetBody(bytes.NewReader([]byte("request")))
				}
				return cc.Do(req)
			}
			_, err = do(firstCtx)
			require.ErrorIs(t, err, context.Canceled)

			resp, err := do(ctx)
			require.NoError(t, <-relayed)
			require.Equal(t, int32(2), calls.Load())
			if tt.wantErr {
				require.ErrorIs(t, err, blockwise.ErrBlock2ETagMismatch)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.response, resp.Code())
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{'2'}, 2000), body)
		})
	}
}
