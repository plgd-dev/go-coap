package server_test

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// The UDP server passes its response cache limit to the connections it
// creates.
func TestServerResponseCacheLimitReachesConn(t *testing.T) {
	for _, maxEntries := range []uint32{1, 2} {
		t.Run(strconv.Itoa(int(maxEntries)), func(t *testing.T) {
			responseCacheLimitScenario(t, maxEntries, func(opts ...server.Option) (func([]byte), func(time.Duration) (*pool.Message, error)) {
				listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
				require.NoError(t, err)
				s := server.New(opts...)
				served := make(chan error, 1)
				go func() { served <- s.Serve(listener) }()
				t.Cleanup(func() {
					s.Stop()
					require.NoError(t, <-served)
					_ = listener.Close()
				})
				conn, err := net.Dial("udp4", listener.LocalAddr().String())
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				send := func(data []byte) {
					_, err := conn.Write(data)
					require.NoError(t, err)
				}
				return send, func(timeout time.Duration) (*pool.Message, error) { return readMessage(conn, timeout) }
			})
		})
	}
}

func readMessage(conn net.Conn, timeout time.Duration) (*pool.Message, error) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	msg := pool.NewMessage(context.Background())
	if _, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err != nil {
		return nil, err
	}
	return msg, nil
}

// responseCacheLimitScenario sends confirmable POST requests with message IDs
// 1 and 2, then a duplicate of 1, through a server whose response cache holds
// maxEntries responses. The handler runs once per message ID either way. With
// room for both responses, the duplicate is answered from the cache; with one,
// the response to 1 was evicted and the duplicate is ignored.
func responseCacheLimitScenario(t *testing.T, maxEntries uint32, serve func(opts ...server.Option) (send func([]byte), read func(time.Duration) (*pool.Message, error))) {
	var handled atomic.Int32
	send, read := serve(
		options.WithResponseMessageCacheMaxEntries(maxEntries),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			_ = w.SetResponse(codes.Changed, message.TextPlain, nil)
		}),
	)
	request := func(mid int32) []byte {
		req := pool.NewMessage(context.Background())
		req.SetType(message.Confirmable)
		req.SetCode(codes.POST)
		req.SetMessageID(mid)
		req.SetToken(message.Token{byte(mid)})
		data, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		return data
	}
	for _, mid := range []int32{1, 2} {
		send(request(mid))
		resp, err := read(2 * time.Second)
		require.NoError(t, err)
		require.Equal(t, mid, resp.MessageID())
		require.Equal(t, message.Acknowledgement, resp.Type())
	}
	send(request(1))
	resp, err := read(300 * time.Millisecond)
	if maxEntries >= 2 {
		require.NoError(t, err, "the duplicate was not answered from the cache")
		require.Equal(t, int32(1), resp.MessageID())
		require.Equal(t, codes.Changed, resp.Code())
	} else {
		require.Error(t, err, "the duplicate was answered after its response was evicted")
	}
	require.Equal(t, int32(2), handled.Load(), "the duplicate was processed again")
}
