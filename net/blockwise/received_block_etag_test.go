package blockwise

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// TestCheckReceivedBlock2ETag covers the representation check of RFC 7959
// section 2.4 for Block2 blocks that checkBlock2Representation does not
// check: a block whose ETag does not match the ETag of the blocks received
// before it is rejected, including when one of the two carries no ETag at
// all. A response carries at most one ETag, so blocks are compared by their
// first one, as checkBlock2Representation compares them.
func TestCheckReceivedBlock2ETag(t *testing.T) {
	a, b, c := []byte{1}, []byte{2}, []byte{3}
	tests := []struct {
		name          string
		receivedETags [][]byte
		cachedETags   [][]byte
		oscore        bool
		wantErr       bool
	}{
		{name: "no ETag on either is accepted"},
		{name: "the same ETag is accepted", receivedETags: [][]byte{a}, cachedETags: [][]byte{a}},
		{name: "another ETag is rejected", receivedETags: [][]byte{b}, cachedETags: [][]byte{a}, wantErr: true},
		{name: "an ETag only on the block is rejected", receivedETags: [][]byte{a}, wantErr: true},
		{name: "an ETag only on the blocks before is rejected", cachedETags: [][]byte{a}, wantErr: true},
		{name: "another first ETag is rejected", receivedETags: [][]byte{b, a}, cachedETags: [][]byte{a, b}, wantErr: true},
		{name: "the same first ETag is accepted", receivedETags: [][]byte{a, c}, cachedETags: [][]byte{a, b}},
		{name: "an OSCORE block is not checked", receivedETags: [][]byte{b}, cachedETags: [][]byte{a}, oscore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			cached := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(cached)
			for _, etag := range tt.cachedETags {
				cached.AddOptionBytes(message.ETag, etag)
			}
			r := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(r)
			for _, etag := range tt.receivedETags {
				r.AddOptionBytes(message.ETag, etag)
			}
			if tt.oscore {
				r.SetOptionBytes(message.OSCORE, []byte{1})
			}
			err := checkReceivedBlock2ETag(r, cached)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrBlock2ETagMismatch)
		})
	}
}

// TestCheckReceivedBlock1Match covers the check that a Block1 block is
// matchable with the blocks received before it (RFC 9175 section 1.1) and
// has their Request-Tag options (section 3.3): a block whose code or options,
// such as Uri-Path, ETag and Request-Tag, differ from theirs is rejected,
// while a block that differs only in Observe, in the block-wise options, in
// the OSCORE option or in an elective NoCacheKey option, such as Size1, is
// accepted.
func TestCheckReceivedBlock1Match(t *testing.T) {
	type options func(t *testing.T, msg *pool.Message)
	etags := func(values ...byte) options {
		return func(_ *testing.T, msg *pool.Message) {
			for _, v := range values {
				msg.AddOptionBytes(message.ETag, []byte{v})
			}
		}
	}
	requestTags := func(values ...byte) options {
		return func(_ *testing.T, msg *pool.Message) {
			for _, v := range values {
				msg.AddOptionBytes(message.RequestTag, []byte{v})
			}
		}
	}
	path := func(p string) options {
		return func(t *testing.T, msg *pool.Message) { require.NoError(t, msg.SetPath(p)) }
	}
	uint32Option := func(id message.OptionID, v uint32) options {
		return func(_ *testing.T, msg *pool.Message) { msg.SetOptionUint32(id, v) }
	}
	bytesOption := func(id message.OptionID, v byte) options {
		return func(_ *testing.T, msg *pool.Message) { msg.SetOptionBytes(id, []byte{v}) }
	}
	code := func(c codes.Code) options {
		return func(_ *testing.T, msg *pool.Message) { msg.SetCode(c) }
	}
	tests := []struct {
		name     string
		cached   []options
		received []options
		wantErr  bool
	}{
		{name: "the same options are accepted", cached: []options{path("/a"), etags(1, 2), requestTags(1)}, received: []options{path("/a"), etags(1, 2), requestTags(1)}},
		{name: "another ETag is rejected", cached: []options{etags(1)}, received: []options{etags(2)}, wantErr: true},
		{name: "an added ETag is rejected", cached: []options{etags(1)}, received: []options{etags(1, 2)}, wantErr: true},
		{name: "a removed ETag is rejected", cached: []options{etags(1, 2)}, received: []options{etags(1)}, wantErr: true},
		{name: "another second ETag is rejected", cached: []options{etags(1, 2)}, received: []options{etags(1, 3)}, wantErr: true},
		{name: "reordered ETags are rejected", cached: []options{etags(1, 2)}, received: []options{etags(2, 1)}, wantErr: true},
		{name: "another Request-Tag is rejected", cached: []options{etags(1), requestTags(1)}, received: []options{etags(1), requestTags(2)}, wantErr: true},
		{name: "an added Request-Tag is rejected", cached: []options{requestTags(1)}, received: []options{requestTags(1, 2)}, wantErr: true},
		{name: "a removed Request-Tag is rejected", cached: []options{requestTags(1)}, received: nil, wantErr: true},
		{name: "another Uri-Path is rejected", cached: []options{path("/a")}, received: []options{path("/b")}, wantErr: true},
		{name: "another Content-Format is rejected", cached: []options{uint32Option(message.ContentFormat, 0)}, received: []options{uint32Option(message.ContentFormat, 50)}, wantErr: true},
		{name: "another method is rejected", cached: []options{code(codes.PUT)}, received: []options{code(codes.POST)}, wantErr: true},
		{name: "another outer ETag of an OSCORE block is rejected", cached: []options{bytesOption(message.OSCORE, 1), etags(1)}, received: []options{bytesOption(message.OSCORE, 1), etags(2)}, wantErr: true},
		{name: "another Observe is accepted", cached: []options{uint32Option(message.Observe, 0)}, received: []options{uint32Option(message.Observe, 1)}},
		{name: "another Size1 is accepted", cached: []options{uint32Option(message.Size1, 100)}, received: nil},
		{name: "another Block1 is accepted", cached: []options{uint32Option(message.Block1, 0x08)}, received: []options{uint32Option(message.Block1, 0x10)}},
		{name: "another OSCORE option is accepted", cached: []options{bytesOption(message.OSCORE, 1)}, received: []options{bytesOption(message.OSCORE, 2)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			newMessage := func(opts []options) *pool.Message {
				msg := cc.AcquireMessage(t.Context())
				msg.SetCode(codes.PUT)
				for _, o := range opts {
					o(t, msg)
				}
				return msg
			}
			cached := newMessage(tt.cached)
			defer cc.ReleaseMessage(cached)
			r := newMessage(tt.received)
			defer cc.ReleaseMessage(r)
			err := checkReceivedBlock1Match(r, cached)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrRequestEntityIncomplete)
			require.NotErrorIs(t, err, ErrBlock2ETagMismatch)
		})
	}
}

// A Block2 response whose code is not of the response class is not checked by
// checkBlock2Representation, so its blocks are checked by their ETag alone:
// blocks of different representations are not assembled, and a changed ETag
// does not make the client ask for block 0 again, which it could otherwise be
// made to do without bound, and also for a request it must not repeat.
func TestBlock2NonResponseClassETagMismatchIsNotAssembled(t *testing.T) {
	tests := []struct {
		name  string
		first []byte
		last  []byte
	}{
		{name: "ETag changed", first: []byte("version1"), last: []byte("version2")},
		{name: "last block without ETag", first: []byte("version1"), last: nil},
		{name: "only last block with ETag", first: nil, last: []byte("version2")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Code(0xC0), message.Block2)
			s.etag = func(num int64) []byte {
				if num == 0 {
					return tt.first
				}
				return tt.last
			}
			s.first()
			resp := s.handle(t.Context(), 1, false, bytes.NewReader(staleGuardLast), 0)
			require.NotEqual(t, int64(0), resp.block2, "the client must not ask for block 0 again")
			require.Empty(t, s.delivered, "blocks of different representations must not be assembled")
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrBlock2ETagMismatch)
			require.Zero(t, s.bw.receivingMessagesCache.Length(), "a rejected transfer keeps no partial body")
		})
	}
}

// Blocks of a Block2 response whose code is not of the response class, with
// the same ETag or none, are still assembled.
func TestBlock2NonResponseClassSameETagIsAssembled(t *testing.T) {
	for _, etag := range [][]byte{nil, []byte("version1")} {
		t.Run(string(etag), func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Code(0xC0), message.Block2)
			s.etag = func(int64) []byte { return etag }
			s.first()
			s.last()
			require.Empty(t, s.errs)
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
		})
	}
}

// The outer ETag of an OSCORE response is not that of the representation,
// which is protected inside it (RFC 8613 section 4.1): a change of it neither
// rejects the blocks nor makes the client ask for block 0 again.
func TestBlock2OSCOREOuterETagIsIgnored(t *testing.T) {
	for _, code := range []codes.Code{codes.Changed, codes.Content, codes.Code(0xC0)} {
		t.Run(code.String(), func(t *testing.T) {
			s := newStaleGuardTransfer(t, code, message.Block2)
			s.etag = func(num int64) []byte {
				if num == 0 {
					return []byte("version1")
				}
				return []byte("version2")
			}
			s.decorate = func(_ int64, msg *pool.Message) {
				msg.SetOptionBytes(message.OSCORE, []byte{1})
			}
			s.first()
			s.last()
			require.Empty(t, s.errs)
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
		})
	}
}

// The blocks of a Block1 request are one body only when they are matchable
// requests (RFC 9175 section 1.1), so with the same options, such as ETag,
// and have the same Request-Tag options (section 3.3). A block whose options
// differ from those of the blocks before it is not appended to them: the
// transfer ends, and the client gets 4.08 (Request Entity Incomplete). The
// transfer of the test has no remote address, so its exchange key is its
// token alone and does not separate such requests, as the exchange key of a
// transfer with a remote address does.
func TestBlock1NotMatchableIsNotAssembled(t *testing.T) {
	setETags := func(msg *pool.Message, values ...byte) {
		for _, v := range values {
			msg.AddOptionBytes(message.ETag, []byte{v})
		}
	}
	tests := []struct {
		name  string
		first func(t *testing.T, msg *pool.Message)
		last  func(t *testing.T, msg *pool.Message)
	}{
		{
			name:  "ETag changed",
			first: func(_ *testing.T, msg *pool.Message) { setETags(msg, 1) },
			last:  func(_ *testing.T, msg *pool.Message) { setETags(msg, 2) },
		},
		{
			name:  "last block without ETag",
			first: func(_ *testing.T, msg *pool.Message) { setETags(msg, 1) },
			last:  func(*testing.T, *pool.Message) {},
		},
		{
			name:  "only last block with ETag",
			first: func(*testing.T, *pool.Message) {},
			last:  func(_ *testing.T, msg *pool.Message) { setETags(msg, 2) },
		},
		{
			name:  "second ETag option changed",
			first: func(_ *testing.T, msg *pool.Message) { setETags(msg, 1, 2) },
			last:  func(_ *testing.T, msg *pool.Message) { setETags(msg, 1, 3) },
		},
		{
			name:  "ETag option added",
			first: func(_ *testing.T, msg *pool.Message) { setETags(msg, 1) },
			last:  func(_ *testing.T, msg *pool.Message) { setETags(msg, 1, 2) },
		},
		{
			name: "Request-Tag changed with the same ETag",
			first: func(_ *testing.T, msg *pool.Message) {
				setETags(msg, 1)
				msg.SetOptionBytes(message.RequestTag, []byte{1})
			},
			last: func(_ *testing.T, msg *pool.Message) {
				setETags(msg, 1)
				msg.SetOptionBytes(message.RequestTag, []byte{2})
			},
		},
		{
			name:  "Request-Tag added",
			first: func(*testing.T, *pool.Message) {},
			last:  func(_ *testing.T, msg *pool.Message) { msg.SetOptionBytes(message.RequestTag, []byte{2}) },
		},
		{
			name:  "Uri-Path changed",
			first: func(t *testing.T, msg *pool.Message) { require.NoError(t, msg.SetPath("/a")) },
			last:  func(t *testing.T, msg *pool.Message) { require.NoError(t, msg.SetPath("/b")) },
		},
		{
			name: "outer ETag of an OSCORE block changed",
			first: func(_ *testing.T, msg *pool.Message) {
				msg.SetOptionBytes(message.OSCORE, []byte{1})
				setETags(msg, 1)
			},
			last: func(_ *testing.T, msg *pool.Message) {
				msg.SetOptionBytes(message.OSCORE, []byte{1})
				setETags(msg, 2)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
			s.decorate = func(num int64, msg *pool.Message) {
				if num == 0 {
					tt.first(t, msg)
					return
				}
				tt.last(t, msg)
			}
			s.first()
			require.Empty(t, s.errs)
			resp := s.handle(t.Context(), 1, false, bytes.NewReader(staleGuardLast), 0)
			require.True(t, resp.answered)
			require.Equal(t, codes.RequestEntityIncomplete, resp.code)
			require.Empty(t, s.delivered, "blocks of different requests must not be assembled")
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrRequestEntityIncomplete)
			require.Zero(t, s.bw.receivingMessagesCache.Length(), "a rejected transfer keeps no partial body")
		})
	}
}

// Blocks of a Block1 request with the same options are still assembled, also
// when they differ in the options that matchable requests may differ in, such
// as Size1, and when they carry the OSCORE option.
func TestBlock1MatchableIsAssembled(t *testing.T) {
	for _, oscore := range []bool{false, true} {
		t.Run(fmt.Sprintf("oscore=%v", oscore), func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
			s.decorate = func(num int64, msg *pool.Message) {
				msg.AddOptionBytes(message.ETag, []byte{1})
				msg.AddOptionBytes(message.ETag, []byte{2})
				msg.SetOptionBytes(message.RequestTag, []byte{1})
				if num == 0 {
					msg.SetOptionUint32(message.Size1, uint32(len(staleGuardBody)))
				}
				if oscore {
					msg.SetOptionBytes(message.OSCORE, []byte{1})
				}
			}
			s.first()
			s.last()
			require.Empty(t, s.errs)
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
		})
	}
}

// A block of a Block2 response whose code is not of the response class must
// keep the protection of its transfer: an OSCORE block is not appended to the
// blocks of an unprotected one, nor the reverse. The transfer ends, and the
// request it answers stops waiting with the error rather than with its
// context.
func TestBlock2NonResponseClassProtectionMismatchEndsTransfer(t *testing.T) {
	for _, oscoreFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("oscoreFirst=%v", oscoreFirst), func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Code(0xC0), message.Block2)
			failure := newResponseFailure()
			s.requestCtx = withResponseFailure(t.Context(), failure)
			s.decorate = func(num int64, msg *pool.Message) {
				if (num == 0) == oscoreFirst {
					msg.SetOptionBytes(message.OSCORE, []byte{1})
				}
			}
			s.first()
			require.Empty(t, s.errs)
			s.last()
			require.Empty(t, s.delivered, "blocks of different protection must not be assembled")
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrMixedProtectionBlock2Transfer)
			require.Zero(t, s.bw.receivingMessagesCache.Length(), "a rejected transfer keeps no partial body")
			select {
			case <-failure.failed:
			default:
				require.Fail(t, "the waiting request is not released")
			}
			require.ErrorIs(t, failure.err, ErrMixedProtectionBlock2Transfer)
		})
	}
}

// The exchange key of a response is its token, so it does not separate
// responses with different codes. A block whose code is not of the response
// class, and which checkBlock2Representation therefore does not check, must
// still have the code of the blocks before it: with the same protection and
// ETag, a block of another code is not appended to them. A block of a
// response-class code after blocks of another code is checked by
// checkBlock2Representation, which rejects it the same way. The transfer
// ends, and the request it answers stops waiting with the error.
func TestBlock2NonResponseClassCodeChangeEndsTransfer(t *testing.T) {
	tests := []struct {
		name  string
		first codes.Code
		last  codes.Code
	}{
		{name: "6.00 then 6.01", first: codes.Code(0xC0), last: codes.Code(0xC1)},
		{name: "2.05 then 6.00", first: codes.Content, last: codes.Code(0xC0)},
		{name: "6.00 then 2.05", first: codes.Code(0xC0), last: codes.Content},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, tt.first, message.Block2)
			failure := newResponseFailure()
			s.requestCtx = withResponseFailure(t.Context(), failure)
			s.decorate = func(num int64, msg *pool.Message) {
				if num != 0 {
					msg.SetCode(tt.last)
				}
			}
			s.first()
			require.Empty(t, s.errs)
			s.last()
			require.Empty(t, s.delivered, "blocks of different responses must not be assembled")
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrBlock2ETagMismatch)
			require.Zero(t, s.bw.receivingMessagesCache.Length(), "a rejected transfer keeps no partial body")
			select {
			case <-failure.failed:
			default:
				require.Fail(t, "the waiting request is not released")
			}
			require.ErrorIs(t, failure.err, ErrBlock2ETagMismatch)
		})
	}
}
