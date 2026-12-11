package blockwise

import (
	"testing"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/stretchr/testify/require"
)

const etagTestBody = "0123456789"

// TestGetPayloadFromCachedReceivedMessageETag covers the representation check
// of RFC 7959 section 2.4: a block whose ETag does not match the ETag of the
// body being reassembled must not be appended to it, including when one of the
// two carries no ETag at all.
func TestGetPayloadFromCachedReceivedMessageETag(t *testing.T) {
	tests := []struct {
		name         string
		receivedETag []byte
		cachedETag   []byte
		wantErr      bool
		wantSize     int64
		wantETag     []byte
	}{
		{
			name:     "without an ETag the body is kept",
			wantSize: int64(len(etagTestBody)),
		},
		{
			name:         "the same ETag keeps the body",
			receivedETag: []byte{1},
			cachedETag:   []byte{1},
			wantSize:     int64(len(etagTestBody)),
			wantETag:     []byte{1},
		},
		{
			name:         "another ETag drops the body",
			receivedETag: []byte{2},
			cachedETag:   []byte{1},
			wantETag:     []byte{2},
		},
		{
			name:         "only the block has an ETag",
			receivedETag: []byte{1},
			wantErr:      true,
		},
		{
			name:       "only the reassembled body has an ETag",
			cachedETag: []byte{1},
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)

			cachedReceivedMessage := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(cachedReceivedMessage)
			cachedReceivedMessage.SetBody(memfile.New([]byte(etagTestBody)))
			if tt.cachedETag != nil {
				require.NoError(t, cachedReceivedMessage.SetETag(tt.cachedETag))
			}

			r := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(r)
			if tt.receivedETag != nil {
				require.NoError(t, r.SetETag(tt.receivedETag))
			}

			_, payloadSize, err := bw.getPayloadFromCachedReceivedMessage(r, cachedReceivedMessage)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantSize, payloadSize)

			etag, etagErr := cachedReceivedMessage.GetOptionBytes(message.ETag)
			if tt.wantETag == nil {
				require.Error(t, etagErr)
				return
			}
			require.NoError(t, etagErr)
			require.Equal(t, tt.wantETag, etag)
		})
	}
}
