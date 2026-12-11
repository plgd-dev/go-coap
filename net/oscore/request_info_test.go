package oscore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextRequestInfo(t *testing.T) {
	for _, tt := range []struct {
		name      string
		idContext []byte
		want      RequestInfo
	}{
		{
			name: "without ID Context",
			want: RequestInfo{RecipientID: []byte{0x20}, Protected: true},
		},
		{
			name:      "with ID Context",
			idContext: []byte{0xa1},
			want:      RequestInfo{RecipientID: []byte{0x20}, IDContext: []byte{0xa1}, IDContextSet: true, Protected: true},
		},
		{
			name:      "with an empty ID Context",
			idContext: []byte{},
			want:      RequestInfo{RecipientID: []byte{0x20}, IDContext: []byte{}, IDContextSet: true, Protected: true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, err := NewContext(ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("secret"),
				IDContext:                    tt.idContext,
				SenderID:                     []byte{0x10},
				RecipientID:                  []byte{0x20},
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, ctx.RequestInfo())
		})
	}
}
