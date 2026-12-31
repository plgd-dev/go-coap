package blockwise

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// A BERT block may be as large as the largest message of the peer. The buffer
// of a block must not be larger than what is left of the body.
func TestBERTBlockBufferIsSizedByTheBody(t *testing.T) {
	const maxMessageSize = 64 << 20
	body := bytes.Repeat([]byte("0123456789"), 300)
	b := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	block := func(msg *pool.Message, option uint32) (*pool.Message, bool, error) {
		return b.createSendingMessage(msg, SZXBERT, maxMessageSize, option)
	}
	prepare := func(msg *pool.Message, _ uint32) (*pool.Message, bool, error) {
		req, err := b.prepareSendingRequest(msg, SZXBERT, maxMessageSize)
		return req, false, err
	}
	for _, test := range []struct {
		name    string
		code    codes.Code
		body    []byte
		num     int64
		create  func(msg *pool.Message, option uint32) (*pool.Message, bool, error)
		want    []byte
		wantErr error
	}{
		{name: "first Block2 block", code: codes.Content, body: body, create: block, want: body},
		{name: "later Block2 block", code: codes.Content, body: body, num: 2, create: block, want: body[2048:]},
		{name: "empty Block2 block", code: codes.Content, create: block},
		{name: "first Block1 block", code: codes.POST, body: body, create: prepare, want: body},
		{name: "Block1 block past the body", code: codes.POST, body: body, create: block, wantErr: io.EOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := b.cc.AcquireMessage(context.Background())
			defer b.cc.ReleaseMessage(msg)
			msg.SetCode(test.code)
			msg.SetBody(bytes.NewReader(test.body))
			option, err := EncodeBlockOption(SZXBERT, test.num, false)
			require.NoError(t, err)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sent, more, err := test.create(msg, option)
			runtime.ReadMemStats(&after)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(maxMessageSize/2))
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			defer b.cc.ReleaseMessage(sent)
			require.False(t, more)
			got, err := sent.ReadBody()
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}
