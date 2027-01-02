package client

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/message/status"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

func TestReplacingReservedClassReplies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reqCode    codes.Code
		noResponse uint32
		reply      codes.Code
		wantCode   codes.Code
		wantSent   bool
		wantReport bool
	}{
		{name: "reserved reply", reqCode: codes.GET, reply: codes.Code(32), wantCode: codes.InternalServerError, wantSent: true, wantReport: true},
		{name: "reserved 6.xx reply to unassigned method", reqCode: codes.Code(8), reply: codes.Code(192), wantCode: codes.InternalServerError, wantSent: true, wantReport: true},
		{name: "No-Response suppresses 5.xx", reqCode: codes.GET, noResponse: 16, reply: codes.Code(32), wantCode: codes.Empty, wantReport: true},
		{name: "No-Response suppresses 2.xx only", reqCode: codes.GET, noResponse: 2, reply: codes.Code(32), wantCode: codes.InternalServerError, wantSent: true, wantReport: true},
		{name: "response reply", reqCode: codes.GET, reply: codes.Content, wantCode: codes.Content, wantSent: true},
		{name: "reply to a response", reqCode: codes.Content, reply: codes.Code(32), wantCode: codes.Code(32), wantSent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			req.SetCode(tc.reqCode)
			if tc.noResponse != 0 {
				req.SetOptionUint32(message.NoResponse, tc.noResponse)
			}
			w := responsewriter.New(pool.NewMessage(context.Background()), (*Conn)(nil), req.Options()...)
			// The reply as a handler set it.
			w.Message().SetCode(tc.reply)
			w.Message().SetContentFormat(message.TextPlain)
			w.Message().SetBody(bytes.NewReader([]byte("reply")))
			var reported int
			replaceReservedClassReply(w, codes.IsRequestClassCode(tc.reqCode), nil, func(error) { reported++ })
			require.Equal(t, tc.wantCode, w.Message().Code())
			require.Equal(t, tc.wantSent, w.Message().IsModified())
			if tc.wantReport {
				require.Equal(t, 1, reported)
				require.False(t, w.Message().HasOption(message.ContentFormat))
				require.Nil(t, w.Message().Body())
			} else {
				require.Zero(t, reported)
			}
		})
	}
}

func TestReplacingReservedClassRepliesKeepsNilHandler(t *testing.T) {
	require.Nil(t, (&Conn{}).replacingReservedClassReplies(nil))
}

// A handler that a processor passes in place of the configured one gets the
// same replacement, also for a code that does not fit in the Code field.
func TestReservedReplyOfProcessorHandlerIsReplaced(t *testing.T) {
	for _, code := range []codes.Code{32, status.Unknown} {
		t.Run(code.String(), func(t *testing.T) {
			transport := &tcpClientWriteRecorder{}
			cfg := DefaultConfig
			cfg.DisableTCPSignalMessageCSM = true
			var reported int
			cfg.Errors = func(error) { reported++ }
			cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			req := cc.AcquireMessage(cc.Context())
			req.SetCode(codes.GET)
			cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.Message().SetCode(code)
			})

			require.NoError(t, cc.Context().Err())
			require.Equal(t, 1, reported)
			require.Len(t, transport.writes, 1)
			var written message.Message
			_, err := coder.DefaultCoder.Decode(transport.writes[0], &written)
			require.NoError(t, err)
			require.Equal(t, codes.InternalServerError, written.Code)
		})
	}
}

func TestWriteMessageRefusesCodeAboveOneByte(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	msg := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(status.Unknown)
	require.Error(t, cc.WriteMessage(msg))
	require.Empty(t, transport.writes)
	require.NoError(t, cc.Context().Err())
}
