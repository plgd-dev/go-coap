package blockwise

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// The application may reuse the buffer of a response once WriteMessage
// returned: the next blocks are those of the response that was written.
func TestWriteMessageBlock2ContinuationAfterBufferReuse(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x47}
	body := writeMessageBodyMethodResponse(t, r, token)
	written := bytes.Clone(body)
	clear(body)

	code, payload, calls := continueWriteMessageBlock2(t, r, codes.POST, token, r.remote, nil)
	require.Zero(t, calls)
	require.Equal(t, codes.Changed, code)
	require.Equal(t, written[testBlock1Size:2*testBlock1Size], payload)
}

// As TestWriteMessageBlock2ContinuationAfterBufferReuse, for a notification of
// a FETCH observation.
func TestWriteMessageFetchNotificationAfterBufferReuse(t *testing.T) {
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, oscore.RequestInfo{}).code)
	body := fetchObserveRepresentation('Y')
	notification := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader(body))
	require.NoError(t, s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
		s.cc.ReleaseMessage(msg)
		return nil
	}))
	clear(body)

	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('Y')[testBlock1Size:2*testBlock1Size], s.fetch(token, &block1, oscore.RequestInfo{}).payload)
}

// bodyReads counts the reads of a body.
type bodyReads struct {
	io.ReadSeeker
	reads int
}

func (b *bodyReads) Read(p []byte) (int, error) {
	b.reads++
	return b.ReadSeeker.Read(p)
}

// getBlock2 returns the payload of the block num of 16 bytes that handler
// answers a GET with ctx with.
func getBlock2(ctx context.Context, t *testing.T, r *block1Receiver, num int64, handler func(*responsewriter.ResponseWriter[*testClient], *pool.Message)) []byte {
	t.Helper()
	req := r.cc.AcquireMessage(ctx)
	defer r.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(r.token)
	block, err := EncodeBlockOption(SZX16, num, false)
	require.NoError(t, err)
	req.SetOptionUint32(message.Block2, block)
	resp := r.cc.AcquireMessage(t.Context())
	resp.SetToken(r.token)
	w := responsewriter.New(resp, r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, handler)
	payload, err := w.Message().ReadBody()
	require.NoError(t, err)
	return payload
}

// A handler may reuse the buffer of its response in a callback that runs after
// the response was written. Only then the body is copied: one that the
// application leaves alone, e.g. a large file, is read block by block.
func TestBlock2ContinuationAfterAfterWriteReusedBuffer(t *testing.T) {
	for _, test := range []struct {
		name       string
		afterWrite bool
	}{
		{name: "callback reuses the buffer", afterWrite: true},
		{name: "no callback"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			buffer := bytes.Repeat([]byte{5}, 64)
			body := &bodyReads{ReadSeeker: bytes.NewReader(buffer)}
			calls := 0
			handler := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
				calls++
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, body, message.Option{ID: message.ETag, Value: []byte{1}}))
				if test.afterWrite {
					require.True(t, responsewriter.AfterWrite(req.Context(), func() { clear(buffer) }))
				}
			}
			ctx, written := responsewriter.WithPostWriteCallbacks(t.Context())
			require.Equal(t, bytes.Repeat([]byte{5}, 16), getBlock2(ctx, t, r, 0, handler))
			written()
			reads := body.reads
			require.Equal(t, bytes.Repeat([]byte{5}, 16), getBlock2(t.Context(), t, r, 1, handler))
			require.Equal(t, 1, calls, "the stored response is continued")
			require.Equal(t, !test.afterWrite, body.reads > reads, "the body of the application is read again")
		})
	}
}

// A response that needs no transfer, and a notification of a GET observation,
// whose next blocks are fetched with a new GET, are sent without a copy of
// their body.
func TestWriteMessageCopiesNoBodyWithoutTransfer(t *testing.T) {
	for _, test := range []struct {
		name    string
		size    int
		observe bool
	}{
		{name: "response in one message", size: 1000},
		{name: "notification in blocks", size: 3000, observe: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			body := &bodyReads{ReadSeeker: bytes.NewReader(make([]byte, test.size))}
			response := r.cc.AcquireMessage(t.Context())
			defer r.cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(r.token)
			require.NoError(t, response.SetETag([]byte{1}))
			if test.observe {
				response.SetObserve(2)
			}
			response.SetBody(body)
			reads := 0
			require.NoError(t, r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
				reads = body.reads
				if !test.observe {
					require.Same(t, body, msg.Body())
				}
				r.cc.ReleaseMessage(msg)
				return nil
			}))
			// Only the first block was read for the notification.
			require.LessOrEqual(t, reads, 1)
			require.Zero(t, r.bw.sendingMessagesCache.Length())
		})
	}
}
