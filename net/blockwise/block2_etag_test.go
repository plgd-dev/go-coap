package blockwise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// Blocks of a 2.05 response are assembled only when they all carry the same
// ETag (RFC 7959 section 2.4); otherwise they may come from different
// representations, and the body is not delivered.
func TestBlock2ResponseETagMismatchIsNotAssembled(t *testing.T) {
	tests := []struct {
		name   string
		method codes.Code
		first  []byte
		last   []byte
	}{
		{name: "ETag added", first: nil, last: []byte("version2")},
		{name: "ETag removed", first: []byte("version1"), last: nil},
		{name: "ETag changed in response to POST", method: codes.POST, first: []byte("version1"), last: []byte("version2")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Content, message.Block2)
			s.requestCode = tt.method
			s.etag = func(num int64) []byte {
				if num == 0 {
					return tt.first
				}
				return tt.last
			}
			s.first()
			s.last()
			require.Empty(t, s.delivered, "blocks of different representations must not be assembled")
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrBlock2ETagMismatch)
			require.ErrorIs(t, s.errs[0], ErrRequestEntityIncomplete)
			require.Zero(t, s.bw.receivingMessagesCache.Length(), "a rejected transfer keeps no partial body")
		})
	}
}

// By default, a 2.05 response whose blocks consistently carry no ETag is
// assembled, as RFC 7959 only recommends the ETag. With SetRequireBlock2ETag,
// it is rejected at its first block.
func TestBlock2ResponseWithoutETag(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%v", strict), func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Content, message.Block2)
			s.bw.SetRequireBlock2ETag(strict)
			s.etag = func(int64) []byte { return nil }
			s.first()
			s.last()
			if !strict {
				require.Empty(t, s.errs)
				require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
				return
			}
			require.Empty(t, s.delivered)
			require.NotEmpty(t, s.errs)
			require.ErrorIs(t, s.errs[0], ErrBlock2ETagMismatch)
		})
	}
}

// A 2.05 response whose blocks keep the same ETag is assembled.
func TestBlock2ResponseSameETagIsAssembled(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	s.first()
	s.last()
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
}

// When the ETag of a later block of a response to GET changes, the
// representation changed: the transfer starts again from block 0 and
// assembles only blocks of the new representation (RFC 7959 section 2.4).
func TestBlock2ResponseChangedETagRestartsGET(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	etag := []byte("version1")
	s.etag = func(int64) []byte { return etag }
	s.first()
	etag = []byte("version2")
	resp := s.handle(s.t.Context(), 1, false, bytes.NewReader([]byte{9, 9}), 0)
	require.True(t, resp.answered)
	require.Equal(t, codes.GET, resp.code)
	require.Zero(t, resp.block2, "the transfer starts again from block 0")
	require.Empty(t, s.delivered)
	require.Empty(t, s.errs)
	s.first()
	s.last()
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
}

// A block 0 with a new ETag replaces the representation the transfer held.
func TestBlock2ResponseBlock0WithNewETagReplacesTransfer(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	s.requestCode = codes.POST
	etag := []byte("version1")
	s.etag = func(int64) []byte { return etag }
	s.handle(s.t.Context(), 0, true, bytes.NewReader(bytes.Repeat([]byte{7}, 16)), 0)
	etag = []byte("version2")
	s.first()
	s.last()
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
}

// After a restart, the transfer takes the options of the new block 0 and does
// not append the block that revealed the change, also when the new
// representation is shorter.
func TestBlock2ResponseRestartTakesBlock0OfNewRepresentation(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	etag := []byte("version1")
	s.etag = func(int64) []byte { return etag }
	newBody := []byte{4, 5, 6}
	s.decorate = func(num int64, msg *pool.Message) {
		switch {
		case bytes.Equal(etag, []byte("version1")):
			msg.SetContentFormat(message.TextPlain)
			msg.SetOptionUint32(message.MaxAge, 10)
		case num == 0:
			msg.SetContentFormat(message.AppJSON)
			msg.SetOptionUint32(message.MaxAge, 60)
		default:
			msg.SetContentFormat(message.AppCBOR)
		}
	}
	s.first()
	etag = []byte("version2")
	resp := s.handle(s.t.Context(), 1, true, bytes.NewReader(bytes.Repeat([]byte{9}, 16)), 0)
	require.Equal(t, codes.GET, resp.code)
	require.Zero(t, resp.block2)
	s.handle(s.t.Context(), 0, false, bytes.NewReader(newBody), 0)
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{newBody}, s.delivered, "only the new representation is delivered")
	options := s.deliveredOptions[0]
	format, err := options.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppJSON, format)
	maxAge, err := options.GetUint32(message.MaxAge)
	require.NoError(t, err)
	require.Equal(t, uint32(60), maxAge)
}

// A representation that replaces a longer one does not keep the buffer of the
// longer one.
func TestBlock2ResponseNewRepresentationFreesBuffer(t *testing.T) {
	block := make([]byte, 16)
	for _, tt := range []struct {
		name string
		num  int64 // the first block of the new representation
	}{
		{name: "replaced by block 0", num: 0},
		{name: "restarted by a later block", num: 256},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Content, message.Block2)
			etag := []byte("version1")
			s.etag = func(int64) []byte { return etag }
			transferBody := func() []byte {
				msg := s.cc.AcquireMessage(t.Context())
				defer s.cc.ReleaseMessage(msg)
				msg.SetCode(s.code)
				msg.SetToken(s.token)
				key, err := getMessageExchangeKey(msg, nil)
				require.NoError(t, err)
				transfer := s.bw.receivingMessagesCache.Load(key)
				require.NotNil(t, transfer)
				body, ok := transfer.Data().Body().(*memfile.File)
				require.True(t, ok)
				return body.Bytes()
			}
			for num := range int64(256) {
				s.handle(t.Context(), num, true, bytes.NewReader(block), 0)
			}
			require.Len(t, transferBody(), 4096)

			etag = []byte("version2")
			s.handle(t.Context(), tt.num, true, bytes.NewReader(block), 0)
			require.Empty(t, s.errs)
			require.LessOrEqual(t, cap(transferBody()), 1024)
		})
	}
}

// Block 0 replacements do not count as restarts.
func TestBlock2ResponseBlock0ReplacementsAreNotLimited(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	version := byte(0)
	s.etag = func(int64) []byte { return []byte{'v', version} }
	for range maxBlock2RepresentationRestarts + 2 {
		s.first()
		version++
	}
	s.first()
	s.last()
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
}

// A representation that changes at every block ends the transfer after
// maxBlock2RepresentationRestarts restarts.
func TestBlock2ResponseRestartsAreBounded(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	version := byte(0)
	s.etag = func(int64) []byte { return []byte{'v', version} }
	s.first()
	for range maxBlock2RepresentationRestarts {
		version++
		resp := s.handle(s.t.Context(), 1, false, bytes.NewReader(staleGuardLast), 0)
		require.Equal(t, codes.GET, resp.code)
		require.Empty(t, s.errs)
	}
	version++
	s.last()
	require.Empty(t, s.delivered)
	require.Len(t, s.errs, 1)
	require.ErrorIs(t, s.errs[0], ErrBlock2ETagMismatch)
	require.Zero(t, s.bw.receivingMessagesCache.Length())
}

// A 2.05 response sent in more than one block gets message.GetETag of its
// body when the application set none, and keeps one the application set. A
// response sent in one block gets none.
func TestBlock2OutgoingResponseETag(t *testing.T) {
	body := bytes.Repeat([]byte{7}, 40)
	derived, err := message.GetETag(bytes.NewReader(body))
	require.NoError(t, err)
	tests := []struct {
		name      string
		code      codes.Code
		etag      []byte
		repeat    bool
		protected bool
		oscore    bool
		block     int64
		size      int
		want      []byte
	}{
		{name: "derived", code: codes.Content, want: derived},
		{name: "empty replaced", code: codes.Content, etag: []byte{}, want: derived},
		{name: "longer than 8 bytes replaced", code: codes.Content, etag: []byte("123456789"), want: derived},
		{name: "kept", code: codes.Content, etag: []byte("app"), want: []byte("app")},
		{name: "first of repeated kept", code: codes.Content, etag: []byte("app"), repeat: true, want: []byte("app")},
		{name: "invalid first of repeated replaced, also a valid one after it", code: codes.Content, etag: []byte("123456789"), repeat: true, want: derived},
		{name: "last block asked for", code: codes.Content, block: 2, want: derived},
		{name: "one block", code: codes.Content, size: 16},
		{name: "not added to 2.04", code: codes.Changed},
		{name: "protected 2.04", code: codes.Changed, protected: true, want: derived},
		{name: "protected error", code: codes.Forbidden, protected: true, want: derived},
		{name: "protected 2.04 kept", code: codes.Changed, protected: true, etag: []byte("app"), want: []byte("app")},
		{name: "protected 2.04 in one block", code: codes.Changed, protected: true, size: 16},
		{name: "not added to OSCORE outer message", code: codes.Content, oscore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, 0, func(error) {}, nil)
			msg := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(msg)
			msg.SetCode(tt.code)
			payload := body
			if tt.size != 0 {
				payload = body[:tt.size]
			}
			msg.SetBody(bytes.NewReader(payload))
			if tt.etag != nil {
				msg.SetOptionBytes(message.ETag, tt.etag)
			}
			if tt.repeat {
				msg.AddOptionBytes(message.ETag, []byte("other"))
			}
			if tt.oscore {
				msg.SetOptionBytes(message.OSCORE, []byte{1})
			}
			block, err := EncodeBlockOption(SZX16, tt.block, false)
			require.NoError(t, err)
			first, _, err := bw.createFirstSendingMessage(msg, SZX16, 1152, block, tt.protected)
			require.NoError(t, err)
			require.NotNil(t, first)
			defer cc.ReleaseMessage(first)
			firstBody, err := first.ReadBody()
			require.NoError(t, err)
			start := min(int(tt.block)*16, len(payload))
			require.Equal(t, payload[start:min(start+16, len(payload))], firstBody, "deriving the ETag does not move the body")
			for _, m := range []*pool.Message{msg, first} {
				got, errG := m.GetOptionBytes(message.ETag)
				if tt.want == nil {
					if tt.etag == nil {
						require.Error(t, errG)
					}
					continue
				}
				require.NoError(t, errG)
				require.Equal(t, tt.want, got)
				require.Equal(t, 1, optionCount(m, message.ETag))
			}
		})
	}
}

// A copy of a request that Do makes, such as the request of the transfer of a
// notification that answers it, keeps a context that does not end when Do
// returns, so its continuations can still be sent.
func TestDoRequestCopyOutlivesDo(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe"))
	request.SetObserve(0)
	require.NoError(t, request.SetPath("/resource"))

	var continuationToken message.Token
	_, err := bw.Do(request, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
		notification := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetToken(request.Token())
		notification.SetObserve(2)
		notification.SetOptionBytes(message.ETag, []byte("version1"))
		block, errE := EncodeBlockOption(SZX16, 0, true)
		require.NoError(t, errE)
		notification.SetOptionUint32(message.Block2, block)
		notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 16)))
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.HandleWithResult(w, notification, SZX16, 1152, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
		require.Equal(t, codes.GET, w.Message().Code(), "the client asks for block 1 of the notification")
		continuationToken = bytes.Clone(w.Message().Token())
		return nil, errors.New("no response yet")
	})
	require.Error(t, err)
	require.NotEqual(t, request.Token(), continuationToken)
	e := bw.sendingMessagesCache.Load(tokenExchangeKey(continuationToken))
	require.NotNil(t, e, "the request of the notification transfer is stored")
	require.NoError(t, e.Data().Context().Err(), "its context does not end with Do")
}

// A BERT transfer (RFC 8323 section 6), as over TCP, restarts when the ETag of
// a response to GET changes and is rejected when that of a response to POST
// does.
func TestBlock2BERTResponseETagChange(t *testing.T) {
	for _, method := range []codes.Code{codes.GET, codes.POST} {
		t.Run(method.String(), func(t *testing.T) {
			cc := newTestClient()
			token := message.Token{7}
			var errs []error
			bw := New(cc, time.Minute, func(err error) { errs = append(errs, err) }, func(message.Token) (*pool.Message, bool) {
				req := cc.AcquireMessage(t.Context())
				req.SetCode(method)
				req.SetToken(token)
				return req, true
			})
			var delivered [][]byte
			handle := func(num int64, more bool, etag string, body []byte) *pool.Message {
				msg := cc.AcquireMessage(t.Context())
				defer cc.ReleaseMessage(msg)
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetOptionBytes(message.ETag, []byte(etag))
				value, err := EncodeBlockOption(SZXBERT, num, more)
				require.NoError(t, err)
				msg.SetOptionUint32(message.Block2, value)
				msg.SetBody(bytes.NewReader(body))
				w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
				bw.HandleWithResultAndUnpairedResponse(w, msg, SZXBERT, 64*1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					got, err := r.ReadBody()
					require.NoError(t, err)
					delivered = append(delivered, got)
					cc.ReleaseMessage(r)
				}, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
				return w.Message()
			}
			resp := handle(0, true, "v1", bytes.Repeat([]byte{1}, 2048))
			cc.ReleaseMessage(resp)
			resp = handle(2, true, "v2", bytes.Repeat([]byte{2}, 1024))
			defer cc.ReleaseMessage(resp)
			if method != codes.GET {
				require.Empty(t, delivered)
				require.NotEmpty(t, errs)
				require.ErrorIs(t, errs[0], ErrBlock2ETagMismatch)
				return
			}
			require.Empty(t, errs)
			require.Equal(t, codes.GET, resp.Code())
			value, err := resp.GetOptionUint32(message.Block2)
			require.NoError(t, err)
			_, num, _, err := DecodeBlockOption(value)
			require.NoError(t, err)
			require.Zero(t, num, "the transfer starts again from block 0")
			last := handle(0, false, "v2", []byte{3, 4, 5})
			cc.ReleaseMessage(last)
			require.Empty(t, errs)
			require.Equal(t, [][]byte{{3, 4, 5}}, delivered)
		})
	}
}

// A block 0 defines the representation: one that adds or removes the ETag
// replaces the transfer rather than being rejected.
func TestBlock2ResponseBlock0ChangingETagPresenceReplacesTransfer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		before []byte
		after  []byte
	}{
		{name: "ETag added", before: nil, after: []byte("version2")},
		{name: "ETag removed", before: []byte("version1"), after: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newStaleGuardTransfer(t, codes.Content, message.Block2)
			etag := tt.before
			s.etag = func(int64) []byte { return etag }
			s.handle(s.t.Context(), 0, true, bytes.NewReader(bytes.Repeat([]byte{7}, 16)), 0)
			etag = tt.after
			s.first()
			s.last()
			require.Empty(t, s.errs)
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
		})
	}
}

// After a restart, the new representation may fit in a single block 0, which
// a go-coap server sends without an ETag (see createFirstResponseBlock).
func TestBlock2ResponseRestartToSingleBlockWithoutETag(t *testing.T) {
	s := newStaleGuardTransfer(t, codes.Content, message.Block2)
	etag := []byte("version1")
	s.etag = func(int64) []byte { return etag }
	s.first()
	etag = []byte("version2")
	resp := s.handle(s.t.Context(), 1, true, bytes.NewReader(bytes.Repeat([]byte{9}, 16)), 0)
	require.Equal(t, codes.GET, resp.code)
	require.Zero(t, resp.block2)
	etag = nil
	s.handle(s.t.Context(), 0, false, bytes.NewReader([]byte{4, 5}), 0)
	require.Empty(t, s.errs)
	require.Equal(t, [][]byte{{4, 5}}, s.delivered)
}

// Once Do returns, a failure of its response no longer reaches requests sent
// with a context copied from its request, such as a stored registration.
func TestDoResponseFailureEndsWithDo(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("late"))
	require.NoError(t, request.SetPath("/resource"))
	key, err := getExchangeKey(request.Token(), remote)
	require.NoError(t, err)

	var copied context.Context
	var fail func(error)
	_, err = bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		copied = req.Context()
		require.NotNil(t, ResponseFailed(copied))
		e := bw.sendingMessagesCache.Load(key)
		require.NotNil(t, e)
		fail = e.Data().fail
		return nil, errors.New("no response")
	})
	require.Error(t, err)
	fail(ErrBlock2ETagMismatch)
	require.Nil(t, ResponseFailed(copied), "a copy of the request does not see a failure after Do returned")
	require.NoError(t, ResponseError(copied))
}

// A wait that begins after Do returned the error of a rejected response, such
// as the one for the ACK of the last block of its request, ends with it too.
func TestDoResponseFailureReachesLaterReceiver(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("later"))

	var copied context.Context
	_, err := bw.Do(request, SZX16, 1152, nil, func(req *pool.Message) (*pool.Message, error) {
		copied = req.Context()
		responseFailureCallback(copied)(ErrBlock2ETagMismatch)
		return nil, ResponseError(copied)
	})
	require.ErrorIs(t, err, ErrBlock2ETagMismatch)
	select {
	case <-ResponseFailed(copied):
	default:
		require.Fail(t, "the rejection is not seen after Do returned")
	}
	require.ErrorIs(t, ResponseError(copied), ErrBlock2ETagMismatch)
	require.Nil(t, ResponseFailed(request.Context()), "the request can be sent again")
}

// Every wait that selects on ResponseFailed, such as the wait for the
// response and the wait for the ACK of the request, sees the rejection.
func TestDoResponseFailureReachesEveryReceiver(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("broadcast"))
	require.NoError(t, request.SetPath("/resource"))
	key, err := getExchangeKey(request.Token(), remote)
	require.NoError(t, err)

	_, err = bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		ctx := req.Context()
		require.NoError(t, ResponseError(ctx), "nothing failed yet")
		const receivers = 3
		errs := make(chan error, receivers)
		for range receivers {
			go func() {
				<-ResponseFailed(ctx)
				errs <- ResponseError(ctx)
			}()
		}
		e := bw.sendingMessagesCache.Load(key)
		require.NotNil(t, e)
		e.Data().fail(nil)
		require.NoError(t, ResponseError(ctx), "a nil error does not fail the request")
		e.Data().fail(ErrBlock2ETagMismatch)
		e.Data().fail(errors.New("a later failure is ignored"))
		for range receivers {
			require.ErrorIs(t, <-errs, ErrBlock2ETagMismatch)
		}
		return nil, ResponseError(ctx)
	})
	require.ErrorIs(t, err, ErrBlock2ETagMismatch)
}
