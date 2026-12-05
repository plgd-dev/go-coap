package qblock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlockTransferKeySizeIsIndependentOfRequestOptions(t *testing.T) {
	newRequest := func(optionCount int) *pool.Message {
		request := pool.NewMessage(context.Background())
		options := make(message.Options, optionCount)
		for i := range options {
			options[i] = message.Option{ID: 300, Value: []byte{byte(i)}}
		}
		request.SetMessage(message.Message{Code: codes.GET, Options: options})
		request.SetToken([]byte("token"))
		return request
	}

	small := newRequest(1)
	large := newRequest(5000)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	otherRemote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}

	smallQ1Key := qTransferKey(small, remote, []byte("tag"), false)
	largeQ1Key := qTransferKey(large, remote, []byte("tag"), false)
	require.Len(t, smallQ1Key, sha256.Size)
	require.Len(t, largeQ1Key, len(smallQ1Key))
	require.NotEqual(t, smallQ1Key, largeQ1Key, "distinct requests must have distinct identities")
	require.NotEqual(t, smallQ1Key, qTransferKey(small, remote, []byte("other-tag"), false))
	require.NotEqual(t, smallQ1Key, qTransferKey(small, otherRemote, []byte("tag"), false))

	smallQ2Key := q2TransferKey(small, remote)
	largeQ2Key := q2TransferKey(large, remote)
	require.Len(t, largeQ2Key, len(smallQ2Key))
	require.NotEqual(t, smallQ2Key, largeQ2Key, "distinct requests must have distinct identities")
	require.NotEqual(t, smallQ2Key, q2TransferKey(small, otherRemote))
}

func TestQBlockObserveRegistrationStoresConstantSizeIdentity(t *testing.T) {
	cc := newTestClient()
	engine := New(cc, nil)
	defer engine.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetMessage(message.Message{
		Code:    codes.GET,
		Options: make(message.Options, 5000),
	})
	for i := range request.Options() {
		request.Options()[i] = message.Option{ID: 300, Value: []byte{byte(i)}}
	}
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}

	require.NoError(t, engine.registerQObservation(request, remote, SZX16))
	observation := engine.qObservations[qObservationKey(request.Token(), remote)]
	require.NotNil(t, observation)
	require.Len(t, observation.identity, sha256.Size)
	require.Equal(t, qTransferKey(request, remote, nil, true), observation.identity)
}

func TestQBlockServerRetentionCoversReceiveWindow(t *testing.T) {
	for _, age := range []uint32{0, 1, 10, 1000} {
		t.Run(fmt.Sprint(age), func(t *testing.T) {
			cc := newTestClient()
			engine := New(cc, func(err error) { t.Error(err) })
			defer engine.CloseQBlockTransfers()
			config := DefaultConfig()
			config.NonReceiveTimeout = 7 * time.Second
			require.NoError(t, engine.SetConfig(config))
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetOptionUint32(message.MaxAge, age)
			response.SetBody(bytes.NewReader(make([]byte, 32)))
			before := time.Now()
			require.NoError(t, engine.cacheQBlock2Response(context.Background(), "body", "identity",
				response, message.NonConfirmable))
			want := min(config.NonPartialTimeout(), max(config.NonReceiveTimeout, time.Duration(age)*time.Second))
			require.WithinDuration(t, before.Add(want), engine.q2Senders["body"].expires, time.Second)
			part, err := engine.buildQBlock2Response(context.Background(), "body", []byte("token"), SZX16, 1)
			require.NoError(t, err)
			defer cc.ReleaseMessage(part)
			gotAge, err := part.GetOptionUint32(message.MaxAge)
			require.NoError(t, err)
			require.Equal(t, age, gotAge, "retention must not increase cache freshness")
		})
	}
}

func TestQBlock2SingleBlockResponsesDoNotRetainTransfer(t *testing.T) {
	tests := []struct {
		name           string
		code           codes.Code
		body           []byte
		requestObserve bool
	}{
		{name: "not found", code: codes.NotFound},
		{name: "not found with Observe request", code: codes.NotFound, requestObserve: true},
		{name: "small content", code: codes.Content, body: []byte("tiny")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()

			type control = struct {
				num  int64
				more bool
			}
			for i := range qEngineMaxTransfers + 1 {
				request := qTestRequest(t, fmt.Sprintf("token-%d", i), control{num: 0, more: true})
				if test.requestObserve {
					request.SetObserve(0)
				}
				writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
				err := engine.handleQBlock2(writer, request, SZX16, nil,
					func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
						var body io.ReadSeeker
						if test.body != nil {
							body = bytes.NewReader(test.body)
						}
						require.NoError(t, w.SetResponse(test.code, message.AppOctets, body))
					})
				require.NoError(t, err)

				response := writer.Message()
				require.Equal(t, test.code, response.Code())
				value, err := response.GetOptionUint32(message.QBlock2)
				require.NoError(t, err)
				_, num, more, err := DecodeQBlockOption(value)
				require.NoError(t, err)
				require.Zero(t, num)
				require.False(t, more)
				size, err := response.GetOptionUint32(message.Size2)
				require.NoError(t, err)
				require.Equal(t, uint32(len(test.body)), size)
				etag, err := response.GetOptionBytes(message.ETag)
				require.NoError(t, err, "RFC 9177 Section 4.4: Q-Block2 responses carry an ETag")
				require.NotEmpty(t, etag)
				body, err := response.ReadBody()
				require.NoError(t, err)
				require.Equal(t, test.body, body)
				require.Empty(t, engine.q2Senders)
				require.Zero(t, engine.qRetainedTransfers.Load())

				cc.ReleaseMessage(response)
				cc.ReleaseMessage(request)
			}
		})
	}
}
