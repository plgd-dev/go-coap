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
	clientAContextA := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true,
	}
	clientAContextB := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true,
	}
	clientAContextAbsent := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	clientAContextEmpty := oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true}

	for _, tt := range []struct {
		name      string
		firstInfo *oscore.RequestInfo
		info      *oscore.RequestInfo
		token     string
		recovers  bool
	}{
		{name: "same identity same token", info: &clientA, token: q2TestTokenAlpha, recovers: true},
		{name: "same identity changed token", info: &clientA, token: q2TestTokenBeta, recovers: true},
		{name: "other identity same token", info: &clientB, token: q2TestTokenAlpha},
		{name: "other identity new token", info: &clientB, token: q2TestTokenBeta},
		{name: "plaintext same token", token: q2TestTokenAlpha},
		{name: "plaintext new token", token: q2TestTokenBeta},
		{
			name: "same recipient different ID Context", firstInfo: &clientAContextA,
			info: &clientAContextB, token: q2TestTokenAlpha,
		},
		{
			name: "absent versus empty ID Context", firstInfo: &clientAContextAbsent,
			info: &clientAContextEmpty, token: q2TestTokenAlpha,
		},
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

			firstInfo := tt.firstInfo
			if firstInfo == nil {
				firstInfo = &clientA
			}
			first, err := invoke(q2TestTokenAlpha, 0, true, firstInfo)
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

func TestQBlock2CacheIdentitySurvivesHandlerRequestReuse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		r.SetToken([]byte(q2TestTokenBeta))
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), clientB))
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
	}
	firstRequest := qTestRequest(t, q2TestTokenAlpha, struct {
		num  int64
		more bool
	}{0, true})
	firstRequest.SetContext(oscore.ContextWithRequestInfo(firstRequest.Context(), clientA))
	firstWriter := responsewriter.New(cc.AcquireMessage(firstRequest.Context()), cc)
	require.NoError(t, b.handleQBlock2(firstWriter, firstRequest, SZX16, nil, handler))
	require.Equal(t, message.Token(q2TestTokenAlpha), firstWriter.Message().Token(),
		"response construction must use the original token even if the handler mutates its request")
	cc.ReleaseMessage(firstRequest)
	cc.ReleaseMessage(firstWriter.Message())

	resumeTransfer := func(info oscore.RequestInfo) error {
		request := qTestRequest(t, q2TestTokenBeta, struct {
			num  int64
			more bool
		}{1, false})
		defer cc.ReleaseMessage(request)
		request.SetContext(oscore.ContextWithRequestInfo(request.Context(), info))
		writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
		defer cc.ReleaseMessage(writer.Message())
		err := b.handleQBlock2(writer, request, SZX16, nil, handler)
		if err == nil {
			body, readErr := io.ReadAll(writer.Message().Body())
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
		}
		return err
	}

	require.ErrorIs(t, resumeTransfer(clientB), ErrQBlockInvalidNUM,
		"identity B must not recover A's cached body after the handler changes the context")
	require.NoError(t, resumeTransfer(clientA),
		"identity A must recover with a changed token after the handler context mutation")
}
