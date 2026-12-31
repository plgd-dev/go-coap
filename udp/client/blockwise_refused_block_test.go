package client_test

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// rawPeer is a peer that answers with messages of its own choice.
type rawPeer struct {
	t    *testing.T
	conn net.PacketConn
	addr net.Addr
}

func newRawPeer(t *testing.T) *rawPeer {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &rawPeer{t: t, conn: conn}
}

func (p *rawPeer) read(timeout time.Duration) (message.Message, error) {
	buf := make([]byte, 2048)
	require.NoError(p.t, p.conn.SetReadDeadline(time.Now().Add(timeout)))
	n, addr, err := p.conn.ReadFrom(buf)
	if err != nil {
		return message.Message{}, err
	}
	p.addr = addr
	msg := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(buf[:n], &msg)
	return msg, err
}

func (p *rawPeer) write(msg message.Message) {
	out := make([]byte, 2048)
	n, err := coder.DefaultCoder.Encode(msg, out)
	require.NoError(p.t, err)
	_, err = p.conn.WriteTo(out[:n], p.addr)
	require.NoError(p.t, err)
}

func block2Option(t *testing.T, num int64, more bool) message.Options {
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	encoded := make([]byte, 4)
	n, err := message.EncodeUint32(encoded, value)
	require.NoError(t, err)
	return message.Options{{ID: message.Block2, Value: encoded[:n]}}
}

type postResult struct {
	code codes.Code
	mark bool
	err  error
}

func postTo(ctx context.Context, t *testing.T, peer *rawPeer, opts ...udp.Option) <-chan postResult {
	opts = append(opts, options.WithBlockwise(true, blockwise.SZX16, time.Minute))
	cc, err := udp.Dial(peer.conn.LocalAddr().String(), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	done := make(chan postResult, 1)
	go func() {
		resp, err := cc.Post(ctx, "/apply", message.TextPlain, bytes.NewReader([]byte("once")))
		if err != nil {
			done <- postResult{err: err}
			return
		}
		defer cc.ReleaseMessage(resp)
		done <- postResult{code: resp.Code(), mark: oscore.IsUnprotectedProcessingError(resp.Context())}
	}()
	return done
}

func (p *rawPeer) requireNoRequest() {
	for {
		msg, err := p.read(200 * time.Millisecond)
		if err != nil {
			return
		}
		require.Equal(p.t, codes.Empty, msg.Code, "the request went out again")
	}
}

// A block 0 that is not full though more blocks follow ends the Do of a POST
// at once: the rest cannot be fetched without sending the POST again.
func TestPostEndsWithShortFirstBlock(t *testing.T) {
	for name, payload := range map[string][]byte{"empty": nil, "short": make([]byte, 15)} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newRawPeer(t)
			done := postTo(ctx, t, peer)
			req, err := peer.read(5 * time.Second)
			require.NoError(t, err)
			peer.write(message.Message{
				Code: codes.Changed, Type: message.Acknowledgement, MessageID: req.MessageID, Token: req.Token,
				Options: block2Option(t, 0, true), Payload: payload,
			})
			result := <-done
			require.ErrorIs(t, result.err, blockwise.ErrRequestEntityIncomplete)
			require.NoError(t, ctx.Err(), "Post must not wait for its context")
			peer.requireNoRequest()
		})
	}
}

// A Confirmable later block that belongs to no transfer is acknowledged and
// dropped, and the Do goes on waiting for its response.
func TestPostAcknowledgesLateBlock(t *testing.T) {
	for name, more := range map[string]bool{"last block": false, "middle block": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newRawPeer(t)
			done := postTo(ctx, t, peer)
			req, err := peer.read(5 * time.Second)
			require.NoError(t, err)
			peer.write(message.Message{Type: message.Acknowledgement, MessageID: req.MessageID})
			late := (req.MessageID + 1000) & 0xffff
			peer.write(message.Message{
				Code: codes.Changed, Type: message.Confirmable, MessageID: late, Token: req.Token,
				Options: block2Option(t, 1, more), Payload: make([]byte, 16),
			})
			reply, err := peer.read(5 * time.Second)
			require.NoError(t, err)
			require.Equal(t, codes.Empty, reply.Code)
			require.Equal(t, message.Acknowledgement, reply.Type)
			require.Equal(t, late, reply.MessageID)
			peer.write(message.Message{Code: codes.Changed, Type: message.NonConfirmable, MessageID: late + 1, Token: req.Token})
			result := <-done
			require.NoError(t, result.err)
			require.Equal(t, codes.Changed, result.code)
			peer.requireNoRequest()
		})
	}
}

// An unprotected error with a Block2 option is delivered as the one message it
// is: nothing is fetched, so the protected POST is not sent again.
func TestOSCOREPostUnprotectedErrorWithBlock2(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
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
	peer := newRawPeer(t)
	done := postTo(ctx, t, peer, options.WithOSCORE(processor))
	req, err := peer.read(5 * time.Second)
	require.NoError(t, err)
	peer.write(message.Message{
		Code: codes.Unauthorized, Type: message.Acknowledgement, MessageID: req.MessageID, Token: req.Token,
		Options: block2Option(t, 0, true), Payload: make([]byte, 16),
	})
	result := <-done
	require.NoError(t, result.err)
	require.Equal(t, codes.Unauthorized, result.code)
	require.True(t, result.mark)
	peer.requireNoRequest()
}
