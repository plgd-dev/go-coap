package udp_test

import (
	"bytes"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A protected request that comes with outer Block options is reassembled before
// it is unprotected. Its Inner options still decide whether the handler may get
// it.
func TestOSCOREOuterBlockwiseChecksInnerOptions(t *testing.T) {
	senders := []struct {
		name string
		send func(*outerBlockwisePeer, message.Message) message.Message
	}{
		{name: "outer Block2", send: func(p *outerBlockwisePeer, msg message.Message) message.Message {
			return p.exchange(withOption(msg, testBlockOption(p.t, message.Block2, blockwise.SZX1024, 0, false)))
		}},
		{name: "outer Block1", send: func(p *outerBlockwisePeer, msg message.Message) message.Message {
			return p.exchange(withOption(msg, testBlockOption(p.t, message.Block1, blockwise.SZX1024, 0, false)))
		}},
		{name: "outer blocks", send: func(p *outerBlockwisePeer, msg message.Message) message.Message {
			var reply message.Message
			blocks := slices.Collect(slices.Chunk(msg.Payload, 16))
			require.Greater(p.t, len(blocks), 1)
			for num, block := range blocks {
				more := num+1 < len(blocks)
				msg.Payload = block
				reply = p.exchange(withOption(msg, testBlockOption(p.t, message.Block1, blockwise.SZX16, int64(num), more)))
				if more {
					require.Equal(p.t, codes.Continue, reply.Code)
				}
			}
			return reply
		}},
	}
	payload := bytes.Repeat([]byte("x"), 16)
	for _, test := range []struct {
		name   string
		code   codes.Code
		option message.Option
		want   codes.Code
	}{
		{name: "first Block1", code: codes.PUT, option: testBlockOption(t, message.Block1, blockwise.SZX16, 0, true), want: codes.BadOption},
		{name: "last Block1", code: codes.PUT, option: testBlockOption(t, message.Block1, blockwise.SZX16, 2, false), want: codes.BadOption},
		{name: "only Block1", code: codes.PUT, option: testBlockOption(t, message.Block1, blockwise.SZX16, 0, false), want: codes.Changed},
		{name: "later Block2 of GET", code: codes.GET, option: testBlockOption(t, message.Block2, blockwise.SZX16, 1, false), want: codes.BadOption},
		{name: "later Block2", code: codes.FETCH, option: testBlockOption(t, message.Block2, blockwise.SZX16, 1, false), want: codes.RequestEntityIncomplete},
		{name: "first Block2", code: codes.FETCH, option: testBlockOption(t, message.Block2, blockwise.SZX16, 0, false), want: codes.Changed},
		{name: "first Block2 with M", code: codes.FETCH, option: testBlockOption(t, message.Block2, blockwise.SZX16, 0, true), want: codes.Changed},
		{name: "Q-Block1", code: codes.PUT, option: testBlockOption(t, message.QBlock1, blockwise.SZX16, 0, true), want: codes.BadOption},
		{name: "Q-Block2", code: codes.FETCH, option: testBlockOption(t, message.QBlock2, blockwise.SZX16, 0, false), want: codes.BadOption},
		{name: "unknown critical", code: codes.PUT, option: message.Option{ID: 65001}, want: codes.BadOption},
		{name: "unknown elective", code: codes.PUT, option: message.Option{ID: 65002}, want: codes.Changed},
	} {
		for _, sender := range senders {
			t.Run(test.name+"/"+sender.name, func(t *testing.T) {
				var handled atomic.Int32
				peer := newOuterBlockwisePeer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					handled.Add(1)
					assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				})
				protected, exchange, err := peer.context.ProtectRequest(message.Message{
					Code: test.code, Token: message.Token{1}, Options: message.Options{test.option}, Payload: payload,
				})
				require.NoError(t, err)
				response, err := peer.context.UnprotectResponse(sender.send(peer, protected), exchange)
				require.NoError(t, err)
				require.Equal(t, test.want, response.Code)
				require.Empty(t, response.Payload)
				require.Equal(t, test.want == codes.Changed, handled.Load() == 1)
			})
		}
	}
}

// A refused Non-confirmable request is dropped without a response.
func TestOSCOREOuterBlockwiseDropsNonConfirmableInnerBlock(t *testing.T) {
	handled := make(chan codes.Code, 2)
	peer := newOuterBlockwisePeer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		handled <- r.Code()
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
	})
	outerBlock := testBlockOption(t, message.Block2, blockwise.SZX1024, 0, false)
	block, _, err := peer.context.ProtectRequest(message.Message{
		Code: codes.PUT, Token: message.Token{1}, Payload: make([]byte, 16),
		Options: message.Options{testBlockOption(t, message.Block1, blockwise.SZX16, 0, true)},
	})
	require.NoError(t, err)
	peer.write(withOption(block, outerBlock), message.NonConfirmable)

	// exchange fails if a response to the dropped request comes first.
	whole, exchange, err := peer.context.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	require.NoError(t, err)
	response, err := peer.context.UnprotectResponse(peer.exchange(withOption(whole, outerBlock)), exchange)
	require.NoError(t, err)
	require.Equal(t, codes.Content, response.Code)
	require.Equal(t, codes.GET, <-handled)
	require.Empty(t, handled)
}

// The encrypted No-Response option of a refused request decides whether the
// refusal is sent.
func TestOSCOREOuterBlockwiseRefusalHonorsNoResponse(t *testing.T) {
	for _, test := range []struct {
		name       string
		noResponse byte
		want       codes.Code
	}{
		{name: "4.xx suppressed", noResponse: 8, want: codes.Empty},
		{name: "2.xx suppressed", noResponse: 2, want: codes.BadOption},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := newOuterBlockwisePeer(t, false, func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
				assert.Fail(t, "the handler got a block of an Inner transfer")
			})
			block, exchange, err := peer.context.ProtectRequest(message.Message{
				Code: codes.PUT, Token: message.Token{1}, Payload: make([]byte, 16),
				Options: message.Options{
					testBlockOption(t, message.Block1, blockwise.SZX16, 0, true),
					{ID: message.NoResponse, Value: []byte{test.noResponse}},
				},
			})
			require.NoError(t, err)
			reply := peer.exchange(withOption(block, testBlockOption(t, message.Block2, blockwise.SZX1024, 0, false)))
			require.Equal(t, message.Acknowledgement, reply.Type)
			if test.want == codes.Empty {
				require.Equal(t, codes.Empty, reply.Code)
				require.Empty(t, reply.Token)
				return
			}
			response, err := peer.context.UnprotectResponse(reply, exchange)
			require.NoError(t, err)
			require.Equal(t, test.want, response.Code)
		})
	}
}

// Block-wise processed the options of a plaintext request already, so it is not
// refused.
func TestOSCOREOuterBlockwiseKeepsPlaintextBlock2Request(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	peer := newOuterBlockwisePeer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
	})
	response := peer.exchange(message.Message{
		Code: codes.GET, Token: message.Token{1},
		Options: message.Options{testBlockOption(t, message.Block2, blockwise.SZX16, 1, false)},
	})
	require.Equal(t, codes.Content, response.Code)
	require.Equal(t, body[16:32], response.Payload)
}
