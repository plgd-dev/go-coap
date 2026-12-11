package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// An Observe registration of a resource drops the cached Block2 transfer of
// that resource for the endpoint and identity of the registration, so a
// continuation does not combine blocks of two representations (RFC 7959
// section 2.4, RFC 7641 section 3.4). For a tokenless request the transfer is
// stored under its identity-scoped exchange key, and is dropped also when the
// request is protected by OSCORE (RFC 8613 section 7.2).
func TestObserveRegistrationInvalidatesTokenlessBlock2Transfer(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	for _, tt := range []struct {
		name         string
		transfer     *oscore.RequestInfo
		registration *oscore.RequestInfo
		invalidated  bool
	}{
		{name: "unprotected", invalidated: true},
		{name: "oscore", transfer: &clientA, registration: &clientA, invalidated: true},
		{name: "oscore another identity", transfer: &clientA, registration: &clientB},
		{name: "unprotected registration", transfer: &clientA},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			const responseSize = 3 * testBlock1Size
			version := byte('A')
			handlerCalls := 0
			handler := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
				if req.HasOption(message.Observe) {
					require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("observed"))))
					w.Message().SetObserve(0)
					return
				}
				handlerCalls++
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(bytes.Repeat([]byte{version}, responseSize))))
			}
			send := func(info *oscore.RequestInfo, blockNum int64, observe bool) []byte {
				t.Helper()
				req := r.cc.AcquireMessage(t.Context())
				defer r.cc.ReleaseMessage(req)
				req.SetCode(codes.GET)
				require.NoError(t, req.SetPath("/a"))
				if info != nil {
					req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
				}
				if blockNum > 0 {
					block, err := EncodeBlockOption(SZX1024, blockNum, false)
					require.NoError(t, err)
					req.SetOptionUint32(message.Block2, block)
				}
				if observe {
					req.SetObserve(0)
				}
				w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
				defer func() { r.cc.ReleaseMessage(w.Message()) }()
				r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, handler)
				require.Equal(t, codes.Content, w.Message().Code())
				body, err := w.Message().ReadBody()
				require.NoError(t, err)
				return body
			}

			require.Equal(t, bytes.Repeat([]byte{'A'}, testBlock1Size), send(tt.transfer, 0, false))
			version = 'B'
			require.Equal(t, []byte("observed"), send(tt.registration, 0, true))
			continued := send(tt.transfer, 1, false)
			if tt.invalidated {
				require.Equal(t, 2, handlerCalls, "the continuation must not be served from the dropped transfer")
				require.Equal(t, bytes.Repeat([]byte{'B'}, testBlock1Size), continued)
				return
			}
			require.Equal(t, 1, handlerCalls, "a registration of another identity must not drop the transfer")
			require.Equal(t, bytes.Repeat([]byte{'A'}, testBlock1Size), continued)
		})
	}
}
