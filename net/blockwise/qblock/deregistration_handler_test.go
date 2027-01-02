package qblock

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A deregistration reaches the handler also if the response to another request
// for the same resource is retained. Only a copy of the deregistration is
// answered with its retained response. The peer may use the empty token.
func TestQBlockDeregistrationReachesHandler(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		for _, more := range []bool{false, true} {
			for _, upload := range []bool{false, true} {
				if upload && code == codes.GET {
					continue
				}
				for _, token := range []string{"observe", ""} {
					t.Run(fmt.Sprintf("%v more=%t upload=%t token=%q", code, more, upload, token), func(t *testing.T) {
						cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
						b := New(cc, func(error) {})
						defer b.CloseQBlockTransfers()
						calls := 0
						send := func(token string, messageID int32, observe, upload, more bool) {
							request := pool.NewMessage(context.Background())
							request.SetCode(code)
							request.SetType(message.Confirmable)
							request.SetMessageID(messageID)
							request.SetToken(message.Token(token))
							if observe {
								request.SetObserve(1)
							}
							block, err := EncodeQBlockOption(SZX16, 0, more)
							require.NoError(t, err)
							request.SetOptionUint32(message.QBlock2, block)
							if upload {
								request.SetOptionUint32(message.QBlock1, uint32(SZX16))
								request.SetOptionUint32(message.Size1, 1)
								require.NoError(t, request.SetRequestTag([]byte{1}))
								request.SetBody(bytes.NewReader([]byte{1}))
							}
							w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
							require.True(t, b.Handle(w, request, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
								calls++
								require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
							}))
							require.Equal(t, codes.Content, w.Message().Code())
						}
						send("other", 1, false, false, true)
						require.Equal(t, 1, calls)
						send(token, 2, true, upload, more)
						require.Equal(t, 2, calls)
						send(token, 2, true, upload, more)
						require.Equal(t, 2, calls, "a copy of the deregistration")
					})
				}
			}
		}
	}
}
