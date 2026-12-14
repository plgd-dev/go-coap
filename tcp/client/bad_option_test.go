package client

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

func TestMaxBadOptionDiagnosticSizeKeepsReplyWithinRequest(t *testing.T) {
	for _, tokenLen := range []int{0, 1, 8} {
		token := make([]byte, tokenLen)
		for requestSize := 0; requestSize < 70000; requestSize++ {
			diagnosticSize := maxBadOptionDiagnosticSize(requestSize, tokenLen)
			if diagnosticSize <= 0 {
				continue
			}
			resp := message.Message{
				Code:    codes.BadOption,
				Token:   token,
				Options: message.Options{{ID: message.ContentFormat, Value: []byte{}}},
				Payload: make([]byte, diagnosticSize),
			}
			size, err := coder.DefaultCoder.Size(resp)
			require.NoError(t, err)
			require.LessOrEqual(t, size, requestSize, "requestSize=%d tokenLen=%d", requestSize, tokenLen)
			// Only an extended-length size step may leave a few bytes unused.
			require.GreaterOrEqual(t, size, requestSize-2, "requestSize=%d tokenLen=%d", requestSize, tokenLen)
		}
	}
}

func TestBadOptionReplyIsNotLargerThanRequest(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	session := &Session{
		connection:     coapNet.NewConn(transport),
		messagePool:    pool.New(0, 0),
		maxMessageSize: 1 << 20,
		errors:         func(err error) { require.NoError(t, err) },
		requestMonitor: acceptAllRequests,
	}
	ctx := context.Background()
	session.ctx = connctx.New(ctx)

	for _, optionCount := range []int{1, 10, 500} {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.GET)
		req.SetToken([]byte{1, 2, 3, 4})
		for i := 0; i < optionCount; i++ {
			req.AddOptionBytes(message.OptionID(1001+2*i), nil)
		}
		request, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)

		transport.writes = nil
		require.NoError(t, session.processBuffer(bytes.NewBuffer(request), &Conn{session: session}))
		require.Len(t, transport.writes, 1)
		response := transport.writes[0]
		require.LessOrEqual(t, len(response), len(request), "optionCount=%d", optionCount)

		resp := pool.NewMessage(context.Background())
		_, err = resp.UnmarshalWithDecoder(coder.DefaultCoder, response)
		require.NoError(t, err)
		require.Equal(t, codes.BadOption, resp.Code())
		require.Equal(t, []byte{1, 2, 3, 4}, []byte(resp.Token()))
		if optionCount > 1 {
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Contains(t, string(body), "1001")
			if optionCount == 500 {
				full := netClient.FormatUnknownCriticalOptionsDiagnostic([]message.OptionID{1001})
				require.Greater(t, len(body), len(full))
				require.True(t, bytes.HasSuffix(body, []byte(",...")), "body=%q", body)
			}
		}
	}
}
