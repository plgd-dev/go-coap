package qblock

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlock1ReceiveTransfersAreIsolatedByOSCOREIdentity(t *testing.T) {
	tests := []struct {
		name  string
		first *oscore.RequestInfo
		next  *oscore.RequestInfo
	}{
		{
			name:  "different recipient IDs",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientB")},
		},
		{
			name:  "protected and plaintext",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")},
		},
		{
			name:  "different ID Contexts",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true},
		},
		{
			name:  "absent and present empty ID Contexts",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("client")},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, func(error) {})
			defer engine.CloseQBlockTransfers()
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			var delivered [][]byte
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				body, err := r.ReadBody()
				require.NoError(t, err)
				delivered = append(delivered, body)
				require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
			}
			send := func(info *oscore.RequestInfo, num int64, more bool, value byte) error {
				req := qBlock1Request(t, transport, info, nil, num, more, bytes.Repeat([]byte{value}, 16))
				defer transport.ReleaseMessage(req)
				w := responsewriter.New(transport.AcquireMessage(req.Context()), transport)
				defer transport.ReleaseMessage(w.Message())
				return engine.handleQBlock1(w, req, SZX16, remote, handler)
			}

			require.NoError(t, send(test.first, 0, true, 'A'))
			require.NoError(t, send(test.next, 1, false, 'B'))
			require.Empty(t, delivered, "another identity's block completed the first client's transfer")

			require.NoError(t, send(test.first, 1, false, 'A'))
			require.Equal(t, [][]byte{bytes.Repeat([]byte("A"), 32)}, delivered,
				"the original transfer must complete without the other client's payload")

			require.NoError(t, send(test.next, 0, true, 'B'))
			require.Equal(t, [][]byte{
				bytes.Repeat([]byte("A"), 32),
				bytes.Repeat([]byte("B"), 32),
			}, delivered, "the second identity's independent transfer should remain completable")
		})
	}
}

func TestQBlock1RawOSCOREOptionScopesTransfersWithoutRequestInfo(t *testing.T) {
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, func(error) {})
	defer engine.CloseQBlockTransfers()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	makeOption := func(senderID string, partialIV byte) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: []byte{partialIV}, SenderID: []byte(senderID), SenderIDSet: true,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}
	var delivered [][]byte
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		body, err := r.ReadBody()
		require.NoError(t, err)
		delivered = append(delivered, body)
		require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	send := func(option []byte, num int64, more bool, value byte) {
		req := qBlock1Request(t, transport, nil, option, num, more, bytes.Repeat([]byte{value}, 16))
		defer transport.ReleaseMessage(req)
		w := responsewriter.New(transport.AcquireMessage(req.Context()), transport)
		defer transport.ReleaseMessage(w.Message())
		require.NoError(t, engine.handleQBlock1(w, req, SZX16, remote, handler))
	}

	clientAFirst := makeOption("clientA", 1)
	clientB := makeOption("clientB", 1)
	clientANext := makeOption("clientA", 2)
	send(clientAFirst, 0, true, 'A')
	send(clientB, 1, false, 'B')
	require.Empty(t, delivered, "a different raw OSCORE identity must not complete client A's transfer")

	send(clientANext, 1, false, 'A')
	require.Equal(t, [][]byte{bytes.Repeat([]byte("A"), 32)}, delivered,
		"Partial IV changes must not change the transfer identity")
	send(clientB, 0, true, 'B')
	require.Equal(t, [][]byte{
		bytes.Repeat([]byte("A"), 32),
		bytes.Repeat([]byte("B"), 32),
	}, delivered)
}

func TestQBlock1RequestInfoAndRawOSCOREIdentityAreEquivalent(t *testing.T) {
	transport := newTestClient()
	info := &oscore.RequestInfo{
		Protected: true, RecipientID: []byte("clientA"), IDContext: []byte{}, IDContextSet: true,
	}
	option, err := (oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: []byte("clientA"), SenderIDSet: true,
		IDContext: []byte{}, IDContextSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	nextOption, err := (oscore.OptionValue{
		PartialIV: []byte{2}, SenderID: []byte("clientA"), SenderIDSet: true,
		IDContext: []byte{}, IDContextSet: true,
	}).MarshalBinary()
	require.NoError(t, err)

	makeRequest := func(info *oscore.RequestInfo, raw []byte) *pool.Message {
		req := transport.AcquireMessage(context.Background())
		req.SetCode(codes.POST)
		require.NoError(t, req.SetPath("/upload"))
		require.NoError(t, req.SetRequestTag([]byte("tag12345")))
		req.SetOptionUint32(message.Size1, 32)
		if info != nil {
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
		}
		if raw != nil {
			req.SetOptionBytes(message.OSCORE, raw)
		}
		return req
	}

	withInfo := makeRequest(info, nil)
	withRaw := makeRequest(nil, option)
	withNextRaw := makeRequest(nil, nextOption)
	withoutContext := makeRequest(&oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")}, nil)
	plaintext := makeRequest(nil, nil)
	defer transport.ReleaseMessage(withInfo)
	defer transport.ReleaseMessage(withRaw)
	defer transport.ReleaseMessage(withNextRaw)
	defer transport.ReleaseMessage(withoutContext)
	defer transport.ReleaseMessage(plaintext)

	key := qTransferKey(withInfo, nil, []byte("tag"), false)
	require.Equal(t, key, qTransferKey(withRaw, nil, []byte("tag"), false),
		"parsed OSCORE metadata and RequestInfo should identify the same context")
	require.Equal(t, key, qTransferKey(withNextRaw, nil, []byte("tag"), false),
		"Partial IV must not change the transfer identity")
	require.NotEqual(t, key, qTransferKey(withoutContext, nil, []byte("tag"), false),
		"a present empty ID Context must differ from an absent ID Context")
	require.NotEqual(t, key, qTransferKey(plaintext, nil, []byte("tag"), false),
		"protected and plaintext requests must not share transfer state")
}

func TestQBlock1RawOSCOREFallbackDistinguishesMalformedOptions(t *testing.T) {
	transport := newTestClient()
	tests := []struct {
		name string
		a    [][]byte
		b    [][]byte
	}{
		{
			name: "multiple options",
			a:    [][]byte{{0x09, 0x01}, {0x09, 0x02}},
			b:    [][]byte{{0x09, 0x01}, {0x09, 0x03}},
		},
		{
			name: "invalid encoding",
			a:    [][]byte{{0x09}},
			b:    [][]byte{{0xe0}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			makeRequest := func(values [][]byte) *pool.Message {
				req := transport.AcquireMessage(context.Background())
				req.SetCode(codes.POST)
				require.NoError(t, req.SetPath("/upload"))
				require.NoError(t, req.SetRequestTag([]byte("same-tag")))
				options := append(message.Options(nil), req.Options()...)
				for _, value := range values {
					options = append(options, message.Option{ID: message.OSCORE, Value: bytes.Clone(value)})
				}
				req.ResetOptionsTo(options)
				return req
			}
			first := makeRequest(test.a)
			defer transport.ReleaseMessage(first)
			second := makeRequest(test.b)
			defer transport.ReleaseMessage(second)

			firstKey := qTransferKey(first, nil, []byte("same-tag"), false)
			require.Equal(t, firstKey, qTransferKey(first, nil, []byte("same-tag"), false),
				"the same raw options must produce a stable transfer key")
			require.NotEqual(t, firstKey, qTransferKey(second, nil, []byte("same-tag"), false),
				"different malformed raw options must remain isolated")
		})
	}
}

func TestQBlock1QBlock2ResponseKeepsOriginalRequestIdentity(t *testing.T) {
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, func(error) {})
	defer engine.CloseQBlockTransfers()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	clientA := &oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	q2Capability, err := EncodeQBlockOption(SZX16, 0, true)
	require.NoError(t, err)
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), clientB))
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
	}
	sendQ1 := func(num int64, more bool) {
		request := qBlock1Request(t, transport, clientA, nil, num, more, bytes.Repeat([]byte("Q"), 16))
		request.SetOptionUint32(message.QBlock2, q2Capability)
		writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
		require.NoError(t, engine.handleQBlock1(writer, request, SZX16, remote, handler))
		transport.ReleaseMessage(request)
		transport.ReleaseMessage(writer.Message())
	}
	sendQ1(0, true)
	sendQ1(1, false)

	resumeQ2Transfer := func(info *oscore.RequestInfo) error {
		request := transport.AcquireMessage(context.Background())
		request.SetCode(codes.POST)
		request.SetType(message.NonConfirmable)
		request.SetToken([]byte("shared"))
		require.NoError(t, request.SetPath("/upload"))
		require.NoError(t, request.SetRequestTag([]byte("tag12345")))
		value, encodeErr := EncodeQBlockOption(SZX16, 1, false)
		require.NoError(t, encodeErr)
		request.SetOptionUint32(message.QBlock2, value)
		request.SetContext(oscore.ContextWithRequestInfo(request.Context(), *info))
		writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
		err := engine.handleQBlock2(writer, request, SZX16, remote, handler)
		if err == nil {
			body, readErr := io.ReadAll(writer.Message().Body())
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
		}
		transport.ReleaseMessage(request)
		transport.ReleaseMessage(writer.Message())
		return err
	}

	require.NoError(t, resumeQ2Transfer(clientA), "Q2 response must use the identity captured before the handler receives the request")
	require.ErrorIs(t, resumeQ2Transfer(&clientB), ErrQBlockInvalidNUM,
		"the handler's modified request identity must not gain access to the cached response")
}

func qBlock1Request(
	t *testing.T,
	transport *qTestTransport,
	info *oscore.RequestInfo,
	oscoreOption []byte,
	num int64,
	more bool,
	body []byte,
) *pool.Message {
	t.Helper()
	req := transport.AcquireMessage(context.Background())
	req.SetCode(codes.POST)
	req.SetType(message.NonConfirmable)
	req.SetToken([]byte("shared"))
	require.NoError(t, req.SetPath("/upload"))
	require.NoError(t, req.SetRequestTag([]byte("tag12345")))
	req.SetOptionUint32(message.Size1, 32)
	value, err := EncodeQBlockOption(SZX16, num, more)
	require.NoError(t, err)
	req.SetOptionUint32(message.QBlock1, value)
	req.SetBody(bytes.NewReader(body))
	if info != nil {
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
	}
	if oscoreOption != nil {
		req.SetOptionBytes(message.OSCORE, oscoreOption)
	}
	return req
}
