package qblock

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// Every Q-Block2 payload must carry Size2 and an ETag of 1 to 8 bytes, which
// identify its representation (RFC 9177 section 4.4); a payload without them
// is rejected, unlike a Block2 block, whose ETag is optional by default.
func TestQ2RepresentationIdentityRequiresETag(t *testing.T) {
	tests := []struct {
		name    string
		etag    []byte
		size    bool
		wantErr bool
	}{
		{name: "ETag and Size2", etag: []byte("v1"), size: true},
		{name: "no ETag", size: true, wantErr: true},
		{name: "ETag longer than 8 bytes", etag: []byte("123456789"), size: true, wantErr: true},
		{name: "no Size2", etag: []byte("v1"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := pool.NewMessage(context.Background())
			response.SetCode(codes.Content)
			if tt.etag != nil {
				response.SetOptionBytes(message.ETag, tt.etag)
			}
			if tt.size {
				response.SetOptionUint32(message.Size2, 100)
			}
			size, etag, err := Q2RepresentationIdentity(response)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrInvalidOptionBlock2)
				return
			}
			require.NoError(t, err)
			require.Equal(t, uint32(100), size)
			require.Equal(t, tt.etag, etag)
		})
	}
}
