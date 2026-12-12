package server_test

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// The DTLS server passes its response cache limit to the connections it
// creates.
func TestServerResponseCacheLimitReachesConn(t *testing.T) {
	for _, maxEntries := range []uint32{1, 2} {
		t.Run(strconv.Itoa(int(maxEntries)), func(t *testing.T) {
			responseCacheLimitScenario(t, maxEntries, func(opts ...server.Option) (func([]byte), func(time.Duration) (*pool.Message, error)) {
				return serveDTLS(t, opts...)
			})
		})
	}
}

// serveDTLS serves a DTLS server with opts over a single PSK session and
// returns functions to send a datagram to it and to read its reply.
func serveDTLS(t *testing.T, opts ...server.Option) (func([]byte), func(time.Duration) (*pool.Message, error)) {
	t.Helper()
	serverSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSocket.Close() })
	clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientSocket.Close() })
	psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
	identity := piondtls.WithPSKIdentityHint([]byte("identity"))
	cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
	serverConn, err := piondtls.ServerWithOptions(serverSocket, clientSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	clientConn, err := piondtls.ClientWithOptions(clientSocket, serverSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientConn.Close() })
	listener := &singleConnListener{conn: serverConn, closed: make(chan struct{})}
	s := server.New(opts...)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, clientConn.HandshakeContext(ctx))
	send := func(data []byte) {
		_, err := clientConn.Write(data)
		require.NoError(t, err)
	}
	return send, func(timeout time.Duration) (*pool.Message, error) { return readMessage(clientConn, timeout) }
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

// The DTLS server passes WithLegacyACKBlock2Continuation to the connections it
// creates: an ACK carrying a next-block request reaches the handler only with
// the option (RFC 7252 §4.2).
func TestServerLegacyACKBlock2ContinuationReachesConn(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run("legacy="+strconv.FormatBool(legacy), func(t *testing.T) {
			var handled atomic.Int32
			opts := []server.Option{
				options.WithBlockwise(false, blockwise.SZX1024, time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					handled.Add(1)
					_ = w.SetResponse(codes.Content, message.TextPlain, nil)
				}),
			}
			if legacy {
				opts = append(opts, options.WithLegacyACKBlock2Continuation())
			}
			send, read := serveDTLS(t, opts...)
			req := pool.NewMessage(context.Background())
			req.SetType(message.Acknowledgement)
			req.SetCode(codes.GET)
			req.SetMessageID(1)
			req.SetToken(message.Token{0x01})
			req.SetOptionUint32(message.Block2, 0x16) // NUM=1, SZX=6
			data, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			send(data)
			resp, err := read(500 * time.Millisecond)
			if !legacy {
				require.Error(t, err, "an ACK carrying a request must be ignored")
				require.Zero(t, handled.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, codes.Content, resp.Code())
			require.Equal(t, int32(1), handled.Load())
		})
	}
}
