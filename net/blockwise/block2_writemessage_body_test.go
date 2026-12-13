package blockwise

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// writeMessageBodyMethodResponse stores, as a server that handles a request
// asynchronously does, a large response to a request with token via
// WriteMessage, and returns its body.
func writeMessageBodyMethodResponse(t *testing.T, r *block1Receiver, token message.Token) []byte {
	body := bytes.Repeat([]byte{5}, 2*testBlock1Size+100)
	response := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(response)
	response.SetCode(codes.Changed)
	response.SetToken(token)
	response.SetContentFormat(message.AppOcfCbor)
	response.SetBody(bytes.NewReader(body))
	require.NoError(t, r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
		r.cc.ReleaseMessage(msg)
		return nil
	}))
	return body
}

// continueWriteMessageBlock2 sends a Block2 continuation of method with
// requestPayload, none as IoTivity-Lite does, and returns the response code
// and payload and how often the handler ran.
func continueWriteMessageBlock2(t *testing.T, r *block1Receiver, method codes.Code, token message.Token, remote net.Addr, requestPayload []byte) (codes.Code, []byte, int) {
	req := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(req)
	req.SetCode(method)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/oic/rd"))
	req.SetAccept(message.AppOcfCbor)
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	req.SetOptionUint32(message.Block2, block)
	if requestPayload != nil {
		req.SetContentFormat(message.AppOcfCbor)
		req.SetBody(bytes.NewReader(requestPayload))
	}
	respMsg := r.cc.AcquireMessage(t.Context())
	respMsg.SetToken(token)
	w := responsewriter.New(respMsg, r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	handlerCalls := 0
	r.bw.Handle(w, req, SZX1024, 64*1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handlerCalls++
		require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	})
	var payload []byte
	if w.Message().Body() != nil {
		payload, err = w.Message().ReadBody()
		require.NoError(t, err)
	}
	return w.Message().Code(), payload, handlerCalls
}

// A server that handles a request of a method with a body asynchronously
// answers it with WriteMessage. A Block2 continuation with the token of the
// request is served from that response, and the handler, which may not be
// idempotent, does not run again.
func TestWriteMessageBlock2BodyMethodContinuationWithToken(t *testing.T) {
	for _, method := range []codes.Code{codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		t.Run(method.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x44}
			body := writeMessageBodyMethodResponse(t, r, token)

			code, payload, calls := continueWriteMessageBlock2(t, r, method, token, r.remote, nil)
			require.Zero(t, calls, "the continuation must use the stored response")
			require.Equal(t, codes.Changed, code)
			require.Equal(t, body[testBlock1Size:2*testBlock1Size], payload)
		})
	}
}

// A response stored by WriteMessage carries no request, so only its token ties
// a continuation to it; the BlockWise of a connection serves a single peer. A
// continuation of a method with a body with another token, or a FETCH
// continuation, whose payload is part of its request, is rejected and does not
// reach the handler.
func TestWriteMessageBlock2BodyMethodContinuationIsRejected(t *testing.T) {
	for _, test := range []struct {
		name    string
		method  codes.Code
		token   message.Token
		payload []byte
	}{
		{name: "other token", method: codes.POST, token: message.Token{0x46}},
		{name: codes.FETCH.String(), method: codes.FETCH, token: message.Token{0x45}},
		// A continuation carries no payload (RFC 7959 section 3.3), and one
		// that does is not tied to a response that records no request.
		{name: "with a payload", method: codes.POST, token: message.Token{0x45}, payload: []byte("payload")},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			writeMessageBodyMethodResponse(t, r, message.Token{0x45})

			code, _, calls := continueWriteMessageBlock2(t, r, test.method, test.token, r.remote, test.payload)
			require.Zero(t, calls)
			require.Equal(t, codes.RequestEntityIncomplete, code)
		})
	}
}
