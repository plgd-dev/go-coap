package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// TestBlock1UnassignedRequestCode checks that the handler of a request code
// whose Block1 transfers are not reassembled never gets part of a body.
func TestBlock1UnassignedRequestCode(t *testing.T) {
	tests := []struct {
		name     string
		num      int64
		more     bool
		wantCode codes.Code
		handled  bool
	}{
		{name: "first of more blocks", num: 0, more: true, wantCode: codes.BadOption},
		{name: "block after the first", num: 1, more: false, wantCode: codes.BadOption},
		{name: "single block", num: 0, more: false, wantCode: codes.Changed, handled: true},
	}
	for _, code := range []codes.Code{codes.Code(8), codes.Code(31)} {
		for _, test := range tests {
			t.Run(code.String()+"/"+test.name, func(t *testing.T) {
				r := newBlock1Receiver(t, time.Minute)
				req := r.cc.AcquireMessage(t.Context())
				defer r.cc.ReleaseMessage(req)
				req.SetCode(code)
				req.SetToken(message.Token{1})
				req.SetType(message.Confirmable)
				require.NoError(t, req.SetPath("/resource"))
				value, err := EncodeBlockOption(SZX1024, test.num, test.more)
				require.NoError(t, err)
				req.SetOptionUint32(message.Block1, value)
				req.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, testBlock1Size)))
				resp := r.cc.AcquireMessage(t.Context())
				resp.SetToken(req.Token())
				w := responsewriter.New(resp, r.cc)
				defer func() { r.cc.ReleaseMessage(w.Message()) }()
				handled := false
				r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
					handled = true
					require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				})
				require.Equal(t, test.handled, handled)
				require.Equal(t, test.wantCode, w.Message().Code())
			})
		}
	}
}
