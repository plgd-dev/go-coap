package qblock

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A 2.31 and a 4.08 with the missing blocks control a Q-Block1 transfer, so the
// client gets them also when it is not interested in the response.
func TestNoResponseKeepsQBlock1Control(t *testing.T) {
	block, err := EncodeQBlockOption(blocks.SZX1024, 2, true)
	require.NoError(t, err)
	for _, tt := range []struct {
		code   codes.Code
		report []byte
	}{
		{code: codes.Continue},
		{code: codes.RequestEntityIncomplete, report: []byte{1}},
	} {
		t.Run(tt.code.String(), func(t *testing.T) {
			cc := newTestClient()
			// 26 suppresses the classes 2.xx, 4.xx and 5.xx.
			w := responsewriter.New(cc.AcquireMessage(t.Context()), cc, message.Option{ID: message.NoResponse, Value: []byte{26}})
			respondQBlock1(w, tt.code, block, tt.report)
			response := w.Message()
			require.Equal(t, tt.code, response.Code())
			got, err := response.GetOptionUint32(message.QBlock1)
			require.NoError(t, err)
			require.Equal(t, block, got)
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, tt.report, body)
		})
	}
}
