package dtls_test

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// DTLS drops a duplicated record, but a server that got a block and its
// retransmission sends the ACK twice, each in a record of its own. The second
// one does not send the next Block1 block again.
func TestClientDuplicateACKSendsEachBlock1Once(t *testing.T) {
	peerSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peerSocket.Close() })
	clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientSocket.Close() })
	psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
	identity := piondtls.WithPSKIdentityHint([]byte("identity"))
	cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
	peerConn, err := piondtls.ServerWithOptions(peerSocket, clientSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	t.Cleanup(func() { _ = peerConn.Close() })
	clientConn, err := piondtls.ClientWithOptions(clientSocket, peerSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handshake := make(chan error, 1)
	go func() { handshake <- peerConn.HandshakeContext(ctx) }()
	require.NoError(t, clientConn.HandshakeContext(ctx))
	require.NoError(t, <-handshake)

	cc := dtls.Client(clientConn,
		options.WithBlockwise(true, blockwise.SZX16, 10*time.Second),
		options.WithTransmission(2, 5*time.Second, 4),
	)
	t.Cleanup(func() { _ = cc.Close() })

	// read returns the number of the next Block1 block that is not a
	// retransmission, or false when none comes in timeout.
	seen := make(map[int32]struct{})
	read := func(timeout time.Duration) (*pool.Message, int64, bool) {
		require.NoError(t, peerConn.SetReadDeadline(time.Now().Add(timeout)))
		buf := make([]byte, 2048)
		for {
			n, errR := peerConn.Read(buf)
			if errR != nil {
				return nil, 0, false
			}
			req := pool.NewMessage(ctx)
			_, errU := req.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
			require.NoError(t, errU)
			if _, ok := seen[req.MessageID()]; ok {
				continue
			}
			seen[req.MessageID()] = struct{}{}
			value, errB := req.GetOptionUint32(message.Block1)
			require.NoError(t, errB)
			_, num, _, errD := blockwise.DecodeBlockOption(value)
			require.NoError(t, errD)
			return req, num, true
		}
	}
	acknowledge := func(req *pool.Message, code codes.Code, num int64) {
		ack := pool.NewMessage(ctx)
		ack.SetType(message.Acknowledgement)
		ack.SetCode(code)
		ack.SetMessageID(req.MessageID())
		ack.SetToken(req.Token())
		block, errE := blockwise.EncodeBlockOption(blockwise.SZX16, num, code == codes.Continue)
		require.NoError(t, errE)
		ack.SetOptionUint32(message.Block1, block)
		data, errM := ack.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		_, errW := peerConn.Write(data)
		require.NoError(t, errW)
	}

	type result struct {
		code codes.Code
		err  error
	}
	posted := make(chan result, 1)
	go func() {
		resp, errP := cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 64)))
		if errP != nil {
			posted <- result{err: errP}
			return
		}
		posted <- result{code: resp.Code()}
	}()
	const last = 3
	var previous *pool.Message
	for num := range int64(last + 1) {
		req, got, ok := read(5 * time.Second)
		require.True(t, ok, "block %d was not sent", num)
		require.Equal(t, num, got)
		if previous != nil {
			// The late copy, once the next block was sent.
			acknowledge(previous, codes.Continue, num-1)
		}
		if num < last {
			acknowledge(req, codes.Continue, num)
			previous = req
			continue
		}
		_, got, ok = read(200 * time.Millisecond)
		require.False(t, ok, "block %d was sent again", got)
		acknowledge(req, codes.Changed, num)
	}
	r := <-posted
	require.NoError(t, r.err)
	require.Equal(t, codes.Changed, r.code)
}
