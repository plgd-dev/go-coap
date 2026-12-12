package client

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func TestMaxBadOptionDiagnosticSizeKeepsReplyWithinRequest(t *testing.T) {
	for tokenLen := 0; tokenLen <= message.MaxTokenSize; tokenLen++ {
		token := make([]byte, tokenLen)
		for requestSize := 0; requestSize < 2048; requestSize++ {
			diagnosticSize := maxBadOptionDiagnosticSize(requestSize, tokenLen)
			if diagnosticSize <= 0 {
				continue
			}
			resp := message.Message{
				Code:      codes.BadOption,
				Token:     token,
				Type:      message.Acknowledgement,
				MessageID: 1,
				Options:   message.Options{{ID: message.ContentFormat, Value: []byte{}}},
				Payload:   make([]byte, diagnosticSize),
			}
			size, err := coder.DefaultCoder.Size(resp)
			require.NoError(t, err)
			require.Equal(t, requestSize, size, "requestSize=%d tokenLen=%d", requestSize, tokenLen)
		}
	}
}

// Every token length and the smallest requests carrying 1..n unknown critical
// options get a 4.02 that is never larger than the request datagram.
func TestBadOptionReplyIsNotLargerThanRequestDatagram(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = session.Close()
	})

	for tokenLen := 0; tokenLen <= message.MaxTokenSize; tokenLen++ {
		token := make([]byte, tokenLen)
		for i := range token {
			token[i] = byte(i + 1)
		}
		for optionCount := 1; optionCount <= 64; optionCount++ {
			req := pool.NewMessage(context.Background())
			req.SetType(message.Confirmable)
			req.SetCode(codes.GET)
			req.SetMessageID(int32(optionCount))
			req.SetToken(token)
			// Option 9 is the smallest unknown critical option; the following
			// ones each cost a single byte on the wire.
			req.AddOptionBytes(9, nil)
			for i := 1; i < optionCount; i++ {
				req.AddOptionBytes(message.OptionID(1001+2*i), nil)
			}
			request, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)

			handled, err := cc.processUnknownCriticalOptions(req, len(request))
			require.NoError(t, err)
			require.True(t, handled)

			resp := session.lastWritten()
			require.NotNil(t, resp)
			require.Equal(t, codes.BadOption, resp.Code())
			require.Equal(t, message.Acknowledgement, resp.Type())
			require.Equal(t, int32(optionCount), resp.MessageID())
			require.True(t, bytes.Equal(token, resp.Token()), "token=%x", resp.Token())
			response, err := resp.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.LessOrEqual(t, len(response), len(request), "tokenLen=%d optionCount=%d", tokenLen, optionCount)
			if optionCount == 64 {
				body, err := resp.ReadBody()
				require.NoError(t, err)
				require.True(t, bytes.HasPrefix(body, []byte("unknown critical option(s): 9,1003,")), "body=%q", body)
				require.True(t, bytes.HasSuffix(body, []byte(",...")), "body=%q", body)
			}
		}
	}
}
