package qblock

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// TestQBlock2ParseDoesNotExpandRequestedBlocks checks that validating the
// Q-Block2 options of a request does not build the list of the blocks they
// ask for.
func TestQBlock2ParseDoesNotExpandRequestedBlocks(t *testing.T) {
	engine := q2MaxPayloadsEngine(t)
	options := make([]q2Control, maxQBlockPayloads)
	for i := range options {
		options[i] = q2Control{num: int64(i)*maxQBlockPayloads + 1, more: true}
	}
	request := qTestRequest(t, "a", options...)
	allocs := testing.AllocsPerRun(10, func() {
		_, _, _, err := engine.parseQBlock2(request)
		require.NoError(t, err)
	})
	require.Zero(t, allocs)
}

// dispatchQ2Request answers request with a body of blocks 16-byte blocks and
// returns the response and how often the handler ran.
func dispatchQ2Request(t *testing.T, engine *Engine[*qTestTransport], request *pool.Message, blocks int) (*pool.Message, int) {
	t.Helper()
	cc := engine.cc
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	t.Cleanup(func() { cc.ReleaseMessage(writer.Message()) })
	calls := 0
	engine.dispatchQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			calls++
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
				bytes.NewReader(bytes.Repeat([]byte{1}, blocks*16))))
		})
	return writer.Message(), calls
}

func newQ2ValidationEngine(t *testing.T) *Engine[*qTestTransport] {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	t.Cleanup(engine.CloseQBlockTransfers)
	return engine
}

func q2ConRequest(t *testing.T, token string, nums ...int64) *pool.Message {
	t.Helper()
	controls := make([]q2Control, len(nums))
	for i, num := range nums {
		controls[i] = q2Control{num: num}
	}
	request := qTestRequest(t, token, controls...)
	request.SetType(message.Confirmable)
	request.SetMessageID(7)
	request.SetContext(context.Background())
	return request
}

// TestQBlock2MoreOptionsThanMaxPayloads checks that a request with more
// Q-Block2 options than MAX_PAYLOADS is answered: RFC 9177 does not limit
// the options of a request, and 4.02 (Bad Option) would tell the client that
// Q-Block2 is not supported (RFC 9177 Section 4.1). At most MAX_PAYLOADS of
// the requested blocks are sent; the client asks again for the rest (RFC 9177
// Section 7.2).
func TestQBlock2MoreOptionsThanMaxPayloads(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	maxPayloads := DefaultConfig().MaxPayloads
	nums := q2Range(0, maxPayloads)
	request := q2ConRequest(t, "many", nums...)
	response, calls := dispatchQ2Request(t, engine, request, int(maxPayloads)+5)
	require.Equal(t, codes.Content, response.Code())
	require.Equal(t, 1, calls)

	requested, _, err := engine.q2RequestedBlocks(request, SZX16, maxPayloads+5)
	require.NoError(t, err)
	require.Equal(t, q2Range(0, maxPayloads-1), requested)
}

// TestQBlock2BlocksBeyondBodyAfterHandler checks that once the handler has
// produced the response, requested blocks beyond its body are left out
// rather than discarding the response with an error.
func TestQBlock2BlocksBeyondBodyAfterHandler(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	request := q2ConRequest(t, "beyond", 0, 2, 50)
	response, calls := dispatchQ2Request(t, engine, request, 3)
	require.Equal(t, 1, calls)
	require.Equal(t, codes.Content, response.Code())

	requested, _, err := engine.q2RequestedBlocks(request, SZX16, 3)
	require.NoError(t, err)
	require.Equal(t, []int64{0, 2}, requested)

	// The requested blocks must still increase (RFC 9177 Section 4.4).
	_, _, err = engine.q2RequestedBlocks(q2ConRequest(t, "order", 0, 50, 2), SZX16, 3)
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)
}
