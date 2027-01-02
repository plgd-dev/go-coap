package blockwise

import (
	"bytes"
	"context"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// A continuation of a response written with WriteMessage names the resource of
// the request that the response answers, and may leave out the options that
// describe its payload.
func TestAnsweredRequestAdmits(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	path := func(value string) message.Option { return message.Option{ID: message.URIPath, Value: []byte(value)} }
	format := func(value byte) message.Option {
		return message.Option{ID: message.ContentFormat, Value: []byte{value}}
	}
	block := message.Option{ID: message.Block2, Value: []byte{0x10}}
	qBlock := message.Option{ID: message.QBlock2, Value: []byte{0x18}}
	newRequest := func(code codes.Code, options message.Options, payload []byte) answeredRequest {
		response := pool.NewMessage(observationidentity.WithAnsweredRequest(context.Background(), observationidentity.Request{
			Code: code, Options: observationidentity.NewRequestOptions(options),
			Payload: observationidentity.NewPayload(message.Message{Code: code, Payload: payload}),
		}))
		return answeredRequestOf(response, remote)
	}
	for _, test := range []struct {
		name         string
		request      message.Options
		code         codes.Code
		continuation message.Options
		want         bool
	}{
		{name: "same", request: message.Options{path("a"), format(50)}, code: codes.POST, continuation: message.Options{path("a"), format(50), block}, want: true},
		{name: "without Content-Format", request: message.Options{path("a"), format(50)}, code: codes.POST, continuation: message.Options{path("a"), block}, want: true},
		{name: "another Content-Format", request: message.Options{path("a"), format(50)}, code: codes.POST, continuation: message.Options{path("a"), format(60), block}},
		{
			name:    "options that are not repeated",
			request: message.Options{{ID: message.ETag, Value: []byte{1}}, {ID: message.Observe}, {ID: message.HopLimit, Value: []byte{3}}, path("a"), {ID: message.Echo, Value: []byte{1}}, {ID: message.RequestTag, Value: []byte{1}}},
			code:    codes.POST, continuation: message.Options{path("a"), block}, want: true,
		},
		{name: "Q-Block2", request: message.Options{path("a"), {ID: message.QBlock2, Value: []byte{0x08}}}, code: codes.POST, continuation: message.Options{path("a"), qBlock}, want: true},
		{name: "Q-Block2, another resource", request: message.Options{path("a")}, code: codes.POST, continuation: message.Options{path("b"), qBlock}},
		{name: "another resource", request: message.Options{path("a")}, code: codes.POST, continuation: message.Options{path("b"), block}},
		{name: "added Content-Format", request: message.Options{path("a")}, code: codes.POST, continuation: message.Options{path("a"), format(50), block}},
		{name: "another method", request: message.Options{path("a")}, code: codes.PUT, continuation: message.Options{path("a"), block}},
	} {
		t.Run(test.name, func(t *testing.T) {
			answered := newRequest(codes.POST, test.request, nil)
			require.Equal(t, test.want, answered.admits(receivedMessageSnapshot{code: test.code, options: test.continuation}, remote))
		})
	}
	fetch := newRequest(codes.FETCH, message.Options{path("a"), format(50)}, []byte("query"))
	for payload, want := range map[string]bool{"query": true, "": true, "another": false} {
		r := pool.NewMessage(context.Background())
		r.SetCode(codes.FETCH)
		r.SetBody(bytes.NewReader([]byte(payload)))
		received := receivedMessageSnapshot{code: codes.FETCH, options: message.Options{path("a"), format(50), block}, payload: fetchPayloadOf(r)}
		require.Equal(t, want, fetch.admits(received, remote), payload)
		received.options = message.Options{path("a"), block}
		require.False(t, fetch.admits(received, remote), "Content-Format of a FETCH names the resource")
	}
	require.True(t, answeredRequest{}.admits(receivedMessageSnapshot{code: codes.GET}, remote), "the request is not known")
}
