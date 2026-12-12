// Package legacyack is a helper package for tests of
// options.WithLegacyACKBlock2Continuation; it must not be used in production
// code.
package legacyack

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
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// Payload is the body of the separate response Handler sends: three blocks
// of 1024 bytes.
var Payload = bytes.Repeat([]byte{'x'}, 3000)

// AckTimeout and MaxRetransmit are the transmission parameters the endpoint
// under test must use (options.WithTransmission(1, AckTimeout, MaxRetransmit)),
// so that the scenario sees retransmissions quickly, and TransferTimeout its
// blockwise transfer timeout, which must outlast them.
const (
	AckTimeout      = 300 * time.Millisecond
	MaxRetransmit   = 6
	TransferTimeout = time.Minute
)

var token = message.Token{0xa1, 0xb2}

// Handler answers a request with an Empty ACK and then sends Payload as a
// separate Confirmable 2.05 response, which blockwise splits into Confirmable
// Block2 blocks.
func Handler(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
	cc := w.Conn()
	tok := append(message.Token(nil), r.Token()...)
	go func() {
		msg := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(msg)
		msg.SetType(message.Confirmable)
		msg.SetCode(codes.Content)
		msg.SetToken(tok)
		msg.SetContentFormat(message.TextPlain)
		msg.SetBody(bytes.NewReader(Payload))
		// The error is expected when the transfer is not acknowledged, and
		// the goroutine may outlive the test, so it cannot report it there;
		// Run checks what the peer receives instead.
		_ = cc.WriteMessage(msg)
	}()
}

// Peer is the raw side of the scenario: it sends datagrams to the endpoint
// under test and reads its messages.
type Peer struct {
	Send func([]byte)
	Read func(time.Duration) (*pool.Message, error)
}

func encode(t *testing.T, typ message.Type, code codes.Code, mid int32, tok message.Token, block2 *uint32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(code)
	m.SetMessageID(mid)
	m.SetToken(tok)
	if block2 != nil {
		m.SetOptionUint32(message.Block2, *block2)
	}
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

func nextBlockRequest(t *testing.T, mid int32, tok message.Token, num int64) []byte {
	t.Helper()
	// As go-coap v3.9.1 sends it: the original request code, Block2 asking for
	// block num with the M bit of the block received, in the ACK of that block.
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, num, true)
	require.NoError(t, err)
	return encode(t, message.Acknowledgement, codes.GET, mid, tok, &block)
}

type block struct {
	mid  int32
	typ  message.Type
	num  int64
	more bool
}

// readBlock reads messages until a 2.05 block with the token, skipping the
// Empty ACK and retransmissions of the block with message ID skip.
func (p Peer) readBlock(t *testing.T, skip int32) block {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, err := p.Read(time.Until(deadline))
		require.NoError(t, err)
		if m.Code() == codes.Empty || m.MessageID() == skip {
			continue
		}
		require.Equal(t, codes.Content, m.Code())
		require.Equal(t, token, m.Token())
		v, err := m.GetOptionUint32(message.Block2)
		require.NoError(t, err)
		_, num, more, err := blockwise.DecodeBlockOption(v)
		require.NoError(t, err)
		return block{mid: m.MessageID(), typ: m.Type(), num: num, more: more}
	}
}

// requireRetransmission reads the next message and requires it to be a
// retransmission of the block with message ID mid: the ACK sent before was
// ignored and did not confirm it.
func (p Peer) requireRetransmission(t *testing.T, mid int32, msgAndArgs ...any) {
	t.Helper()
	for {
		// The retransmission timeout doubles after each retransmission.
		m, err := p.Read(16 * AckTimeout)
		require.NoError(t, err, msgAndArgs...)
		if m.Code() == codes.Empty {
			// The Empty ACK of the request, if it was sent after the block.
			continue
		}
		require.Equal(t, message.Confirmable, m.Type(), msgAndArgs...)
		require.Equal(t, mid, m.MessageID(), msgAndArgs...)
		return
	}
}

// Run requests Payload from the endpoint, which must serve it with Handler,
// and answers its first Confirmable Block2 block with next-block requests in
// ACKs, as go-coap v3.9.1 does. Without legacy, such an ACK is ignored and the
// block is retransmitted. With legacy, only an ACK with the block's message ID
// and token is processed; it confirms the block and the next block is sent as
// a Confirmable message with a new message ID, until the transfer completes.
func Run(t *testing.T, p Peer, legacy bool) {
	t.Helper()
	p.Send(encode(t, message.Confirmable, codes.GET, 0x100, token, nil))
	first := p.readBlock(t, -1)
	require.Equal(t, message.Confirmable, first.typ)
	require.Zero(t, first.num)
	require.True(t, first.more)

	p.Send(nextBlockRequest(t, first.mid, message.Token{0xff}, 1))
	p.requireRetransmission(t, first.mid, "an ACK with a foreign token must be ignored")
	p.Send(nextBlockRequest(t, (first.mid+1)&0xffff, token, 1))
	p.requireRetransmission(t, first.mid, "an ACK without a pending block must be ignored")
	p.Send(nextBlockRequest(t, first.mid, token, 1))
	if !legacy {
		p.requireRetransmission(t, first.mid, "an ACK carrying a request must be ignored by default")
		return
	}

	mid := first.mid
	var num int64
	for num = 1; ; num++ {
		next := p.readBlock(t, mid)
		require.Equal(t, message.Confirmable, next.typ, "the next block must be Confirmable")
		require.NotEqual(t, mid, next.mid)
		require.Equal(t, num, next.num)
		if !next.more {
			p.Send(encode(t, message.Acknowledgement, codes.Empty, next.mid, nil, nil))
			break
		}
		p.Send(nextBlockRequest(t, next.mid, token, num+1))
		// A duplicate of the ACK finds no pending block and is ignored.
		p.Send(nextBlockRequest(t, next.mid, token, num+1))
		mid = next.mid
	}
	require.Equal(t, int64(len(Payload)/1024), num, "the transfer must complete")
	// Every block was confirmed: nothing is retransmitted, and the duplicate
	// ACK got no response.
	m, err := p.Read(4 * AckTimeout)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr, "unexpected message %v", m)
	require.True(t, netErr.Timeout(), "unexpected error %v", err)
}
