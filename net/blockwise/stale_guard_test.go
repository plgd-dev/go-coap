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
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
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

// hookReader runs hook before the first Read, or the first Seek if onSeek is
// set. It hides the WriteTo of bytes.Reader, which io.Copy would use instead.
// A block reads its payload when it copies it into its transfer, under the
// guard; it seeks it first to check the size of the payload, before it waits
// for the guard.
type hookReader struct {
	reader *bytes.Reader
	once   sync.Once
	onSeek bool
	hook   func()
}

func (r *hookReader) Read(p []byte) (int, error) {
	if !r.onSeek {
		r.once.Do(r.hook)
	}
	return r.reader.Read(p)
}

func (r *hookReader) Seek(offset int64, whence int) (int64, error) {
	if r.onSeek {
		r.once.Do(r.hook)
	}
	return r.reader.Seek(offset, whence)
}

// staleGuardTransfer is not safe for concurrent use. A test that runs a block
// in a goroutine of its own has two goroutines in handle, but blocks one of
// them while the other runs, and orders them by channels. handle reports
// errors without stopping the test, so it can run in such a goroutine.
type staleGuardTransfer struct {
	t         *testing.T
	cc        *testClient
	bw        *BlockWise[*testClient]
	code      codes.Code
	blockType message.OptionID
	token     message.Token
	// requestCtx is the context of the request a Block2 response answers.
	requestCtx context.Context
	// onlyDo makes a Block2 response answer only a request sent with Do.
	onlyDo    bool
	errs      []error
	delivered [][]byte
	// unpaired counts the responses that answer no request.
	unpaired int
	// etag gives the ETag of Block2 block num, none when empty; nil gives
	// every block the same one.
	etag func(num int64) []byte
	// requestCode is the method of the request a Block2 response answers,
	// GET when not set.
	requestCode codes.Code
	// protectedRequest gives the request a Block2 response answers an OSCORE
	// option, as an OSCORE-protected request has.
	protectedRequest bool
	// decorate, when set, changes block num before it is handled.
	decorate func(num int64, msg *pool.Message)
	// deliveredOptions holds the options of each delivered message.
	deliveredOptions []message.Options
}

func newStaleGuardTransfer(t *testing.T, code codes.Code, blockType message.OptionID) *staleGuardTransfer {
	s := &staleGuardTransfer{
		t: t, cc: newTestClient(), code: code, blockType: blockType, token: message.Token{1},
		requestCtx: t.Context(),
	}
	s.bw = New(s.cc, time.Minute, func(err error) { s.errs = append(s.errs, err) }, func(message.Token) (*pool.Message, bool) {
		if blockType != message.Block2 || s.onlyDo {
			return nil, false
		}
		req := s.cc.AcquireMessage(s.requestCtx)
		req.SetCode(codes.GET)
		if s.requestCode != 0 {
			req.SetCode(s.requestCode)
		}
		req.SetToken(s.token)
		if s.protectedRequest {
			req.SetOptionBytes(message.OSCORE, []byte{0x09, 0x01})
		}
		return req, true
	})
	return s
}

type staleGuardResponse struct {
	answered bool
	code     codes.Code
	// block2 is the number in the Block2 option of the response, or -1.
	block2 int64
}

// handle passes a block through Handle and reports its response. size, if
// not zero, is the total size the block announces.
func (s *staleGuardTransfer) handle(ctx context.Context, num int64, more bool, body io.ReadSeeker, size uint32) staleGuardResponse {
	t := s.t
	msg := s.cc.AcquireMessage(ctx)
	defer s.cc.ReleaseMessage(msg)
	msg.SetCode(s.code)
	msg.SetToken(s.token)
	value, err := EncodeBlockOption(SZX16, num, more)
	if err != nil {
		t.Errorf("cannot encode block option: %v", err)
	}
	msg.SetOptionUint32(s.blockType, value)
	if s.blockType == message.Block2 {
		// A 2.05 response sent in blocks carries an ETag (RFC 7959 section 2.4).
		etag := []byte("version1")
		if s.etag != nil {
			etag = s.etag(num)
		}
		if len(etag) > 0 {
			msg.SetOptionBytes(message.ETag, etag)
		}
	}
	if size != 0 {
		sizeOption := message.Size1
		if s.blockType == message.Block2 {
			sizeOption = message.Size2
		}
		msg.SetOptionUint32(sizeOption, size)
	}
	msg.SetBody(body)
	if s.decorate != nil {
		s.decorate(num, msg)
	}
	w := responsewriter.New(s.cc.AcquireMessage(t.Context()), s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.HandleWithResultAndUnpairedResponse(w, msg, SZX16, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		got, errR := r.ReadBody()
		if errR != nil {
			t.Errorf("cannot read reassembled body: %v", errR)
		}
		s.delivered = append(s.delivered, got)
		options, errO := r.Options().Clone()
		if errO != nil {
			t.Errorf("cannot clone options: %v", errO)
		}
		s.deliveredOptions = append(s.deliveredOptions, options)
		// The owner of the reassembled message releases it once it is done
		// with it, as the caller of Do does with a response.
		s.cc.ReleaseMessage(r)
	}, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		s.unpaired++
	})
	resp := staleGuardResponse{answered: w.Message().IsModified(), code: w.Message().Code(), block2: -1}
	if value, errB := w.Message().GetOptionUint32(message.Block2); errB == nil {
		_, resp.block2, _, errB = DecodeBlockOption(value)
		if errB != nil {
			t.Errorf("cannot decode Block2 of the response: %v", errB)
		}
	}
	return resp
}

// requireNoLeakedMessages checks that every message acquired is released,
// except the one of each cached transfer.
func (s *staleGuardTransfer) requireNoLeakedMessages() {
	require.Equal(s.t, s.bw.receivingMessagesCache.Length(), s.cc.acquiredMessages())
}

func (s *staleGuardTransfer) first() {
	s.handle(s.t.Context(), 0, true, bytes.NewReader(staleGuardFirst), 0)
}

func (s *staleGuardTransfer) last() {
	s.handle(s.t.Context(), 1, false, bytes.NewReader(staleGuardLast), 0)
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
		name      string
		completed bool
		// end ends the transfer while the late block waits for it, and
		// reports how many transfers it leaves in the cache.
		end func(s *staleGuardTransfer) int
		// delivered is what the handler gets.
		delivered [][]byte
	}{
		{
			name:      "completed",
			completed: true,
			end: func(s *staleGuardTransfer) int {
				s.last()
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
			name:      "replaced by a new transfer",
			completed: true,
			end: func(s *staleGuardTransfer) int {
				s.last()
				s.first()
				return 1
			},
			delivered: [][]byte{staleGuardBody},
		},
	}
	for _, kind := range staleGuardKinds {
		for _, end := range ends {
			t.Run(kind.name+"/"+end.name, func(t *testing.T) {
				s := newStaleGuardTransfer(t, kind.code, kind.blockType)
				s.first()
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
				resp := s.handle(late, 1, false, bytes.NewReader(staleGuardLast), 0)
				require.True(t, ended)

				require.Equal(t, end.delivered, s.delivered)
				require.Equal(t, remaining, s.bw.receivingMessagesCache.Length())
				if end.completed {
					// An expired transfer is not released to the pool, so
					// only a completed one can be checked for leaks.
					s.requireNoLeakedMessages()
				}
				switch {
				case kind.blockType == message.Block1:
					require.True(t, resp.answered)
					require.Equal(t, codes.RequestEntityIncomplete, resp.code)
					require.Len(t, s.errs, 1)
					require.ErrorIs(t, s.errs[0], errReceivedTransferEnded)
				case end.completed:
					// A duplicate of a response received already is dropped.
					require.False(t, resp.answered)
					require.Empty(t, s.errs)
				default:
					// Had it come a moment later, the last block would have
					// restarted the transfer from its first block.
					require.True(t, resp.answered)
					require.Equal(t, codes.GET, resp.code)
					require.Zero(t, resp.block2)
					require.Empty(t, s.errs)
				}
			})
		}
	}
}

// The first block of a Block1 transfer that waited for a transfer which ended
// meanwhile starts a new one, as it would have had it come a moment later,
// also when it waited longer than the expiration.
func TestBlock1FirstBlockWaitingForEndedTransferStartsNewTransfer(t *testing.T) {
	tests := []struct {
		name string
		// waitedLong makes the expiration end while the block waits.
		waitedLong bool
	}{
		{name: "waited briefly"},
		{name: "waited longer than the expiration", waitedLong: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
			s.first()
			if tt.waitedLong {
				// The expiration the block counts from its arrival has passed
				// when it stops waiting.
				s.bw.expiration = -time.Minute
			}
			ended := false
			late := &onDoneContext{Context: t.Context(), onDone: func() {
				require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
				s.bw.expiration = time.Minute
				s.last()
				ended = true
			}}
			resp := s.handle(late, 0, true, bytes.NewReader(staleGuardFirst), 0)
			require.True(t, ended)
			require.True(t, resp.answered)
			require.Equal(t, codes.Continue, resp.code)
			require.Empty(t, s.errs)
			require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

			s.last()
			require.Equal(t, [][]byte{staleGuardBody, staleGuardBody}, s.delivered)
			require.Empty(t, s.errs)
			s.requireNoLeakedMessages()
		})
	}
}

// A block whose transfer expires while it holds the guard must not delete a
// newer transfer that replaced it under the same key.
func TestBlockHoldingExpiredTransferKeepsNewerTransfer(t *testing.T) {
	for _, kind := range staleGuardKinds {
		t.Run(kind.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, kind.code, kind.blockType)
			s.first()
			replaced := false
			last := &hookReader{reader: bytes.NewReader(staleGuardLast), hook: func() {
				s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
				require.Zero(t, s.bw.receivingMessagesCache.Length())
				s.first()
				require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
				replaced = true
			}}
			s.handle(t.Context(), 1, false, last, 0)
			require.True(t, replaced)
			// The holder completed its own transfer.
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
			require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

			s.last()
			require.Equal(t, [][]byte{staleGuardBody, staleGuardBody}, s.delivered)
			require.Zero(t, s.bw.receivingMessagesCache.Length())
			require.Empty(t, s.errs)
		})
	}
}

// A block whose announced size exceeds the reassembled payload limit drops
// the transfer it looked up, but not a newer one that replaced it.
func TestBlockOverReassembledPayloadLimitDropsOnlyItsTransfer(t *testing.T) {
	for _, kind := range staleGuardKinds {
		for _, replace := range []bool{false, true} {
			name := kind.name + "/own transfer"
			if replace {
				name = kind.name + "/replaced transfer"
			}
			t.Run(name, func(t *testing.T) {
				s := newStaleGuardTransfer(t, kind.code, kind.blockType)
				s.bw.SetMaxReassembledPayloadSize(64)
				s.first()
				replaced := false
				body := &hookReader{reader: bytes.NewReader(staleGuardFirst), onSeek: true, hook: func() {
					if !replace {
						return
					}
					require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
					s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
					s.first()
					require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
					replaced = true
				}}
				s.handle(t.Context(), 1, true, body, 1024)
				require.Equal(t, replace, replaced)
				require.Len(t, s.errs, 1)
				require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
				if !replace {
					require.Zero(t, s.bw.receivingMessagesCache.Length())
					return
				}
				require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
				s.last()
				require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
				require.Len(t, s.errs, 1)
			})
		}
	}
}

// A Block2 transfer created with a deadline that has already passed is
// dropped, and its message returned to the pool. It is not retried: the
// deadline of its request would still have passed.
func TestBlock2TransferCreatedExpiredIsDropped(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	s.requestCtx = ctx
	s.first()
	require.Empty(t, s.delivered)
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	s.requireNoLeakedMessages()
	require.Len(t, s.errs, 1)
	require.ErrorIs(t, s.errs[0], errReceivedTransferEnded)
}

// A Block2 block that waited for a transfer which expired meanwhile restarts
// it also when the context of its request has ended, as that of the request
// of an observation may have while the observation goes on.
func TestBlock2RetryOfRequestWithEndedContextRestarts(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	ctx, cancel := context.WithCancel(t.Context())
	s.requestCtx = ctx
	s.first()
	cancel()
	late := &onDoneContext{Context: t.Context(), onDone: func() {
		s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	}}
	resp := s.handle(late, 1, true, bytes.NewReader(staleGuardFirst), 0)
	require.True(t, resp.answered)
	require.Equal(t, codes.GET, resp.code)
	require.Zero(t, resp.block2)
	require.Zero(t, s.unpaired)
	require.Empty(t, s.errs)
	// The restarted transfer stays cached for the first block.
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
}

// A Block2 block that waited while the Do of its request returned answers no
// request any more: it neither restarts the transfer nor stores a new one.
func TestBlock2BlockWaitingWhileDoReturnsIsUnpaired(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	s.onlyDo = true
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(s.token)
	sent := make(chan struct{})
	cancelDo := make(chan struct{})
	doErr := make(chan error, 1)
	go func() {
		_, err := s.bw.Do(req, SZX16, 1024, nil, func(*pool.Message) (*pool.Message, error) {
			close(sent)
			<-cancelDo
			return nil, context.Canceled
		})
		doErr <- err
	}()
	<-sent
	s.first()
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

	late := &onDoneContext{Context: t.Context(), onDone: func() {
		close(cancelDo)
		require.ErrorIs(t, <-doErr, context.Canceled)
		require.Zero(t, s.bw.receivingMessagesCache.Length())
	}}
	resp := s.handle(late, 1, false, bytes.NewReader(staleGuardLast), 0)
	require.False(t, resp.answered)
	require.Equal(t, 1, s.unpaired)
	require.Empty(t, s.errs)
	require.Empty(t, s.delivered)
	require.Zero(t, s.bw.receivingMessagesCache.Length())
}

// A Block2 block that restarts a transfer which expired while it waited keeps
// the deadline of its request: the retry does not extend it.
func TestBlock2RetryKeepsDeadlineOfRequest(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	deadline, _ := ctx.Deadline()
	s.requestCtx = ctx
	s.first()
	late := &onDoneContext{Context: t.Context(), onDone: func() {
		s.bw.CheckExpirations(deadline.Add(time.Second))
		require.Zero(t, s.bw.receivingMessagesCache.Length())
	}}
	resp := s.handle(late, 1, true, bytes.NewReader(staleGuardFirst), 0)
	require.True(t, resp.answered)
	require.Equal(t, codes.GET, resp.code)
	require.Zero(t, resp.block2)
	require.Empty(t, s.errs)
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	var validUntil time.Time
	s.bw.receivingMessagesCache.Range(func(_ blockwiseKey, e *cache.Element[*messageGuard]) bool {
		validUntil = e.ValidUntil.Load()
		return true
	})
	require.True(t, deadline.Equal(validUntil), "valid until %v, deadline %v", validUntil, deadline)
}

// The same as TestBlockHoldingExpiredTransferKeepsNewerTransfer, with the
// holder in a goroutine of its own.
func TestBlockHoldingExpiredTransferInGoroutineKeepsNewerTransfer(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
	s.first()
	holding := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan struct{})
	body := &hookReader{reader: bytes.NewReader(staleGuardLast), hook: func() {
		close(holding)
		<-resume
	}}
	go func() {
		defer close(done)
		s.handle(t.Context(), 1, false, body, 0)
	}()
	<-holding
	s.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	s.first()
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
	close(resume)
	<-done
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
	require.Equal(t, 1, s.bw.receivingMessagesCache.Length())

	s.last()
	require.Equal(t, [][]byte{staleGuardBody, staleGuardBody}, s.delivered)
	require.Zero(t, s.bw.receivingMessagesCache.Length())
	require.Empty(t, s.errs)
}
