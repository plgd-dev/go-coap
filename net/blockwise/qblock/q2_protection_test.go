package qblock

import (
	"bytes"
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// TestQBlock2RecoveryKeepsOSCOREIdentity checks that a cached Q-Block2 response
// is only recovered by requests authenticated under the same OSCORE identity.
func TestQBlock2RecoveryKeepsOSCOREIdentity(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	for _, tt := range []struct {
		name     string
		info     *oscore.RequestInfo
		token    string
		recovers bool
	}{
		{name: "same identity same token", info: &clientA, token: q2TestTokenAlpha, recovers: true},
		{name: "other identity same token", info: &clientB, token: q2TestTokenAlpha},
		{name: "other identity new token", info: &clientB, token: q2TestTokenBeta},
		{name: "plaintext same token", token: q2TestTokenAlpha},
		{name: "plaintext new token", token: q2TestTokenBeta},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			var served []oscore.RequestInfo
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				info, _ := oscore.RequestInfoFromContext(r.Context())
				served = append(served, info)
				body := bytes.Repeat([]byte{byte(len(served))}, 64)
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
			}
			invoke := func(token string, num int64, more bool, info *oscore.RequestInfo) (*pool.Message, error) {
				req := qTestRequest(t, token, control{num, more})
				if info != nil {
					req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
				}
				w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
				err := b.handleQBlock2(w, req, SZX16, nil, handler)
				cc.ReleaseMessage(req)
				return w.Message(), err
			}

			first, err := invoke(q2TestTokenAlpha, 0, true, &clientA)
			require.NoError(t, err)
			cc.ReleaseMessage(first)
			require.Len(t, served, 1)

			second, err := invoke(tt.token, 1, false, tt.info)
			defer cc.ReleaseMessage(second)
			if tt.recovers {
				require.NoError(t, err)
				require.Len(t, served, 1)
				body, readErr := io.ReadAll(second.Body())
				require.NoError(t, readErr)
				require.Equal(t, bytes.Repeat([]byte{1}, 16), body)
				return
			}
			require.ErrorIs(t, err, ErrQBlockInvalidNUM,
				"recovery read the cached response of another identity")
			require.Len(t, served, 1)
		})
	}
}
