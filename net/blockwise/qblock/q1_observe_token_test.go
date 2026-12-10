package qblock

import (
	"bytes"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// TestQBlock1ObserveRequestGetsTokenOfFirstPayload checks that the handler
// sees a registration or deregistration sent in several Q-Block1 payloads,
// each with a token of its own, with the token of its first payload: the
// token of the observation.
func TestQBlock1ObserveRequestGetsTokenOfFirstPayload(t *testing.T) {
	for _, tt := range []struct {
		name    string
		observe uint32
		qBlock2 bool
	}{
		{name: "registration", observe: 0, qBlock2: true},
		{name: "deregistration", observe: 1, qBlock2: true},
		// A deregistration repeats the registration as the caller made it,
		// without the Q-Block2 option the transport added.
		{name: "deregistration without Q-Block2", observe: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, func(error) {})
			defer engine.CloseQBlockTransfers()
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			var tokens []message.Token
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				tokens = append(tokens, bytes.Clone(r.Token()))
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, nil))
			}
			for num, token := range []string{"observe1", "nexttokn"} {
				request := qBlock1Request(t, transport, nil, nil, int64(num), num == 0, bytes.Repeat([]byte("Q"), 16))
				request.SetCode(codes.FETCH)
				request.SetToken([]byte(token))
				request.SetObserve(tt.observe)
				if tt.qBlock2 {
					q2Capability, err := EncodeQBlockOption(SZX16, 0, true)
					require.NoError(t, err)
					request.SetOptionUint32(message.QBlock2, q2Capability)
				}
				writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
				require.NoError(t, engine.handleQBlock1(writer, request, SZX16, remote, handler))
				transport.ReleaseMessage(request)
				transport.ReleaseMessage(writer.Message())
			}
			require.Equal(t, []message.Token{message.Token("observe1")}, tokens)
		})
	}
}
