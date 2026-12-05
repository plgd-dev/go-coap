package blockwise

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// onDoneContext runs onDone the first time Done is called. A block calls Done
// on entry to semaphore.Acquire, when it starts to wait for the guard of its
// transfer, after it looked the transfer up.
type onDoneContext struct {
	context.Context
	once   sync.Once
	onDone func()
}

func (c *onDoneContext) Done() <-chan struct{} {
	c.once.Do(c.onDone)
	return c.Context.Done()
}

// onReadReader runs onRead before the first Read, which happens while the
// block holds the guard of its transfer and copies its payload into it. It
// hides the WriteTo of bytes.Reader, which io.Copy would use instead.
type onReadReader struct {
	reader *bytes.Reader
	once   sync.Once
	onRead func()
}

func (r *onReadReader) Read(p []byte) (int, error) {
	r.once.Do(r.onRead)
	return r.reader.Read(p)
}

func (r *onReadReader) Seek(offset int64, whence int) (int64, error) {
	return r.reader.Seek(offset, whence)
}

type staleGuardTransfer struct {
	t         *testing.T
	cc        *testClient
	bw        *BlockWise[*testClient]
	code      codes.Code
	blockType message.OptionID
	token     message.Token
	errs      []error
	delivered [][]byte
}

func newStaleGuardTransfer(t *testing.T, code codes.Code, blockType message.OptionID) *staleGuardTransfer {
	s := &staleGuardTransfer{t: t, cc: newTestClient(), code: code, blockType: blockType, token: message.Token{1}}
	s.bw = New(s.cc, time.Minute, func(err error) { s.errs = append(s.errs, err) }, func(message.Token) (*pool.Message, bool) {
		if blockType != message.Block2 {
			return nil, false
		}
		req := s.cc.AcquireMessage(t.Context())
		req.SetCode(codes.GET)
		req.SetToken(s.token)
		return req, true
	})
	return s
}

// handle passes a block through Handle and reports the code of its response
// and whether it has one.
func (s *staleGuardTransfer) handle(ctx context.Context, num int64, more bool, body io.ReadSeeker) (codes.Code, bool) {
	t := s.t
	msg := s.cc.AcquireMessage(ctx)
	defer s.cc.ReleaseMessage(msg)
	msg.SetCode(s.code)
	msg.SetToken(s.token)
	value, err := EncodeBlockOption(SZX16, num, more)
	require.NoError(t, err)
	msg.SetOptionUint32(s.blockType, value)
	msg.SetBody(body)
	w := responsewriter.New(s.cc.AcquireMessage(t.Context()), s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, msg, SZX16, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		got, errR := r.ReadBody()
		require.NoError(t, errR)
		s.delivered = append(s.delivered, got)
		// The owner of the reassembled message releases it once it is done
		// with it, as the caller of Do does with a response.
		s.cc.ReleaseMessage(r)
	})
	return w.Message().Code(), w.Message().IsModified()
}

var (
	staleGuardFirst = bytes.Repeat([]byte{1}, 16)
	staleGuardLast  = []byte{2, 3}
	staleGuardBody  = append(append([]byte{}, staleGuardFirst...), staleGuardLast...)
)

var staleGuardKinds = []struct {
	name      string
	code      codes.Code
	blockType message.OptionID
}{
	{name: "Block1 request", code: codes.PUT, blockType: message.Block1},
	{name: "Block2 response", code: codes.Content, blockType: message.Block2},
}

// A block that waits for the guard of a transfer which ends meanwhile must not
// use the message of the transfer: once completed, the handler owns it and may
// already have released it to the pool. A newer transfer under the same key
// must be left alone.
func TestBlockWaitingForEndedTransferIsRejected(t *testing.T) {
	ends := []struct {
		name string
		// end ends the transfer while the late block waits for it, and
		// reports how many transfers it leaves in the cache.
		end func(s *staleGuardTransfer) int
		// delivered is what the handler gets.
		delivered [][]byte
	}{
		{
			name: "completed",
			end: func(s *staleGuardTransfer) int {
				s.handle(s.t.Context(), 1, false, bytes.NewReader(staleGuardLast))
				return 0
			},
			delivered: [][]byte{staleGuardBody},
		},
		{
			name: "expired meanwhile",
			end: func(s *staleGuardTransfer) int {
				s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
				return 0
			},
		},
		{
			name: "replaced by a new transfer",
			end: func(s *staleGuardTransfer) int {
				s.handle(s.t.Context(), 1, false, bytes.NewReader(staleGuardLast))
				s.handle(s.t.Context(), 0, true, bytes.NewReader(staleGuardFirst))
				return 1
			},
			delivered: [][]byte{staleGuardBody},
		},
	}
	for _, kind := range staleGuardKinds {
		for _, end := range ends {
			t.Run(kind.name+"/"+end.name, func(t *testing.T) {
				s := newStaleGuardTransfer(t, kind.code, kind.blockType)
				s.handle(t.Context(), 0, true, bytes.NewReader(staleGuardFirst))
				require.Empty(t, s.delivered)
				require.Empty(t, s.errs)

				ended := false
				remaining := 0
				late := &onDoneContext{Context: t.Context(), onDone: func() {
					// The late block looked the transfer up before it ended.
					require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
					remaining = end.end(s)
					ended = true
				}}
				code, answered := s.handle(late, 1, false, bytes.NewReader(staleGuardLast))
				require.True(t, ended)

				require.Equal(t, end.delivered, s.delivered)
				require.Equal(t, remaining, s.bw.receivingMessagesCache.Length())
				if kind.blockType == message.Block1 {
					require.True(t, answered)
					require.Equal(t, codes.RequestEntityIncomplete, code)
					require.Len(t, s.errs, 1)
					require.ErrorIs(t, s.errs[0], errReceivedTransferEnded)
					return
				}
				// A duplicate of a response is dropped: rejecting it would end
				// an observation, and its body was received already.
				require.False(t, answered)
				require.Empty(t, s.errs)
			})
		}
	}
}

// The first block of a Block1 transfer that waited for a transfer which ended
// meanwhile starts a new one, as it would have had it come a moment later.
func TestBlock1FirstBlockWaitingForEndedTransferStartsNewTransfer(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
	s.handle(t.Context(), 0, true, bytes.NewReader(staleGuardFirst))
	ended := false
	late := &onDoneContext{Context: t.Context(), onDone: func() {
		require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
		s.handle(t.Context(), 1, false, bytes.NewReader(staleGuardLast))
		ended = true
	}}
	code, answered := s.handle(late, 0, true, bytes.NewReader(staleGuardFirst))
	require.True(t, ended)
	require.True(t, answered)
	require.Equal(t, codes.Continue, code)
	require.Empty(t, s.errs)
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

	s.handle(t.Context(), 1, false, bytes.NewReader(staleGuardLast))
	require.Equal(t, [][]byte{staleGuardBody, staleGuardBody}, s.delivered)
	require.Empty(t, s.errs)
}

// A block whose transfer expires while it holds the guard must not delete a
// newer transfer that replaced it under the same key.
func TestBlockHoldingExpiredTransferKeepsNewerTransfer(t *testing.T) {
	for _, kind := range staleGuardKinds {
		t.Run(kind.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, kind.code, kind.blockType)
			s.handle(t.Context(), 0, true, bytes.NewReader(staleGuardFirst))
			replaced := false
			last := &onReadReader{reader: bytes.NewReader(staleGuardLast), onRead: func() {
				s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
				require.Zero(t, s.bw.receivingMessagesCache.Length())
				s.handle(t.Context(), 0, true, bytes.NewReader(staleGuardFirst))
				require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
				replaced = true
			}}
			s.handle(t.Context(), 1, false, last)
			require.True(t, replaced)
			// The holder completed its own transfer.
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
			require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

			s.handle(t.Context(), 1, false, bytes.NewReader(staleGuardLast))
			require.Equal(t, [][]byte{staleGuardBody, staleGuardBody}, s.delivered)
			require.Zero(t, s.bw.receivingMessagesCache.Length())
			require.Empty(t, s.errs)
		})
	}
}
