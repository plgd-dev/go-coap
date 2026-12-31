package blockwise

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestBlock2FinalWithoutTransfer(t *testing.T) {
	tests := []struct {
		name        string
		requestSZX  SZX
		requestNum  int64
		hasRequest  bool
		responseSZX SZX
		responseNum int64
		forward     bool
	}{
		{name: "initial block", responseSZX: SZX16, forward: true},
		{name: "unsolicited final block", responseSZX: SZX16, responseNum: 2},
		{name: "explicit final block", hasRequest: true, requestSZX: SZX16, requestNum: 2, responseSZX: SZX16, responseNum: 2, forward: true},
		{name: "different block", hasRequest: true, requestSZX: SZX16, requestNum: 1, responseSZX: SZX16, responseNum: 2},
		{name: "same offset smaller response size", hasRequest: true, requestSZX: SZX32, requestNum: 1, responseSZX: SZX16, responseNum: 2, forward: true},
		{name: "same number different offset", hasRequest: true, requestSZX: SZX32, requestNum: 2, responseSZX: SZX16, responseNum: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			token := message.Token{1}
			bw := New(cc, time.Minute, func(err error) { require.NoError(t, err) }, func(message.Token) (*pool.Message, bool) {
				req := cc.AcquireMessage(t.Context())
				req.SetCode(codes.GET)
				req.SetToken(token)
				if tt.hasRequest {
					value, err := EncodeBlockOption(tt.requestSZX, tt.requestNum, false)
					require.NoError(t, err)
					req.SetOptionUint32(message.Block2, value)
				}
				return req, true
			})
			resp := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(resp)
			resp.SetCode(codes.Content)
			resp.SetToken(token)
			value, err := EncodeBlockOption(tt.responseSZX, tt.responseNum, false)
			require.NoError(t, err)
			resp.SetOptionUint32(message.Block2, value)
			resp.SetBody(bytes.NewReader([]byte("last")))
			w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			called := false
			bw.Handle(w, resp, SZX1024, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				called = true
				body, err := r.ReadBody()
				require.NoError(t, err)
				require.Equal(t, []byte("last"), body)
			})
			require.Equal(t, tt.forward, called)
			if !tt.forward {
				require.Equal(t, codes.GET, w.Message().Code())
				block, err := w.Message().GetOptionUint32(message.Block2)
				require.NoError(t, err)
				_, num, _, err := DecodeBlockOption(block)
				require.NoError(t, err)
				require.Zero(t, num)
			}
		})
	}
}

// Asking for block 0 makes the server run the request again, without its
// payload. A block that arrives while less than one block is held therefore
// must not make a method other than GET go out a second time, and an
// unprotected OSCORE error is handed over as a single message.
func TestBlock2DoesNotRepeatRequest(t *testing.T) {
	tests := []struct {
		name    string
		num     int64
		more    bool
		payload int
		observe bool
		mark    func(context.Context) context.Context
	}{
		{name: "final block without transfer", num: 1},
		{name: "later block without transfer", num: 1, more: true, payload: 16},
		{name: "short later block without transfer", num: 1, more: true, payload: 5},
		{name: "empty block 0", more: true},
		{name: "short block 0", more: true, payload: 15},
		{name: "empty block 0 with Observe", more: true, observe: true},
		{name: "unprotected processing error", more: true, payload: 16, mark: oscore.ContextWithUnprotectedProcessingError},
		{name: "unprotected proxy error", more: true, payload: 16, mark: oscore.ContextWithUnprotectedProxyError},
	}
	for _, tt := range tests {
		for _, method := range []codes.Code{codes.POST, codes.PUT, codes.DELETE, codes.FETCH, codes.PATCH, codes.IPATCH} {
			t.Run(tt.name+"/"+method.String(), func(t *testing.T) {
				cc := newTestClient()
				token := message.Token{1}
				var reported error
				bw := New(cc, time.Minute, func(err error) { reported = err }, func(message.Token) (*pool.Message, bool) {
					req := cc.AcquireMessage(t.Context())
					req.SetCode(method)
					req.SetToken(token)
					return req, true
				})
				resp := cc.AcquireMessage(t.Context())
				defer cc.ReleaseMessage(resp)
				resp.SetCode(codes.Changed)
				if tt.mark != nil {
					resp.SetCode(codes.Unauthorized)
					resp.SetContext(tt.mark(t.Context()))
				}
				if tt.observe {
					resp.SetObserve(1)
				}
				resp.SetToken(token)
				value, err := EncodeBlockOption(SZX16, tt.num, tt.more)
				require.NoError(t, err)
				resp.SetOptionUint32(message.Block2, value)
				resp.SetBody(bytes.NewReader(make([]byte, tt.payload)))
				w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
				defer func() { cc.ReleaseMessage(w.Message()) }()
				delivered := false
				bw.Handle(w, resp, SZX16, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					delivered = true
					require.True(t, oscore.IsUnprotectedError(r.Context()))
				})
				require.Equal(t, codes.Empty, w.Message().Code(), "the request went out again")
				require.Equal(t, tt.mark != nil, delivered)
				if delivered {
					require.NoError(t, reported)
				} else {
					require.ErrorIs(t, reported, ErrRequestEntityIncomplete)
				}
				require.Zero(t, bw.receivingMessagesCache.Length())
				require.Zero(t, bw.sendingMessagesCache.Length())
			})
		}
	}
}

func TestBlock2ExpiredObserveResponseRestarts(t *testing.T) {
	cc := newTestClient()
	token := message.Token{1}
	bw := New(cc, time.Minute, func(err error) { require.NoError(t, err) }, func(message.Token) (*pool.Message, bool) {
		req := cc.AcquireMessage(t.Context())
		req.SetCode(codes.GET)
		req.SetToken(token)
		req.SetObserve(0)
		return req, true
	})
	var delivered [][]byte
	var contentFormats []message.MediaType
	etag := []byte("version1")
	send := func(num int64, more bool, body []byte, contentFormat message.MediaType) *pool.Message {
		resp := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		resp.SetOptionBytes(message.ETag, etag)
		value, err := EncodeBlockOption(SZX16, num, more)
		require.NoError(t, err)
		resp.SetOptionUint32(message.Block2, value)
		resp.SetContentFormat(contentFormat)
		resp.SetBody(bytes.NewReader(body))
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		bw.Handle(w, resp, SZX16, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			got, err := r.ReadBody()
			require.NoError(t, err)
			delivered = append(delivered, got)
			format, err := r.ContentFormat()
			require.NoError(t, err)
			contentFormats = append(contentFormats, format)
		})
		return w.Message()
	}
	first := bytes.Repeat([]byte{1}, 16)
	last := []byte{2, 3}
	response := send(0, true, first, message.TextPlain)
	cc.ReleaseMessage(response)
	require.Empty(t, delivered)
	bw.CheckExpirations(time.Now().Add(2 * time.Minute))

	// A block of another representation, which has another ETag.
	etag = []byte("version2")
	response = send(1, false, last, message.AppJSON)
	etag = []byte("version1")
	require.Empty(t, delivered)
	require.Equal(t, codes.GET, response.Code())
	block, err := response.GetOptionUint32(message.Block2)
	require.NoError(t, err)
	_, num, _, err := DecodeBlockOption(block)
	require.NoError(t, err)
	require.Zero(t, num)
	require.False(t, response.HasOption(message.Observe))
	cc.ReleaseMessage(response)

	response = send(0, true, first, message.TextPlain)
	cc.ReleaseMessage(response)
	response = send(1, false, last, message.TextPlain)
	cc.ReleaseMessage(response)
	require.Equal(t, [][]byte{append(first, last...)}, delivered)
	require.Equal(t, []message.MediaType{message.TextPlain}, contentFormats)
}

// A block that is not verified yet does not end the wait of Do, which may
// still get the authentic response.
func TestUnverifiedShortBlock0LeavesDoWaiting(t *testing.T) {
	for _, tt := range []struct{ observe, unverified bool }{
		{}, {unverified: true}, {observe: true}, {observe: true, unverified: true},
	} {
		unverified := tt.unverified
		t.Run(fmt.Sprintf("observe=%v/unverified=%v", tt.observe, unverified), func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			request := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.POST)
			var options message.Options
			registration := &fetchCounter{}
			if tt.observe {
				request.SetContext(observationinstance.WithRegistration(t.Context(), registration))
				request.SetCode(codes.FETCH)
				request.SetObserve(0)
				options = message.Options{{ID: message.Observe, Value: []byte{1}}}
			}
			request.SetToken(message.Token{1})
			_, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
				ctx := t.Context()
				if unverified {
					ctx = unverifiedresponse.With(ctx)
				}
				handleBlock2(ctx, t, bw, remote, 0, 15, options...)
				require.Zero(t, bw.receivingMessagesCache.Length())
				require.Zero(t, registration.fetching, "the registration waits for a response that is not fetched")
				select {
				case <-ResponseFailed(req.Context()):
					require.False(t, unverified, "an unverified block ended Do")
					return nil, ResponseError(req.Context())
				default:
					require.True(t, unverified, "Do goes on waiting")
					return nil, context.Canceled
				}
			})
			if unverified {
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			require.ErrorIs(t, err, ErrRequestEntityIncomplete)
		})
	}
}

// A block of a larger size than the transfer uses is dropped, and the transfer
// goes on.
func TestLargerBlockLeavesTransfer(t *testing.T) {
	for num := range int64(2) {
		t.Run(fmt.Sprintf("block %d", num), func(t *testing.T) {
			cc := newTestClient()
			var errs []error
			bw := New(cc, time.Minute, func(err error) { errs = append(errs, err) }, func(message.Token) (*pool.Message, bool) {
				req := cc.AcquireMessage(t.Context())
				req.SetCode(codes.POST)
				req.SetToken(message.Token{1})
				return req, true
			})
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			handleBlock2(t.Context(), t, bw, remote, 0, 16)
			require.Equal(t, 1, bw.receivingMessagesCache.Length())
			require.Empty(t, errs)

			resp := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(resp)
			resp.SetCode(codes.Changed)
			resp.SetToken(message.Token{1})
			value, err := EncodeBlockOption(SZX64, num, true)
			require.NoError(t, err)
			resp.SetOptionUint32(message.Block2, value)
			resp.SetBody(bytes.NewReader(make([]byte, 64)))
			w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			bw.Handle(w, resp, SZX64, 1024, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
				t.Error("the block was delivered")
			})
			require.Len(t, errs, 1)
			require.Equal(t, 1, bw.receivingMessagesCache.Length(), "the transfer goes on")
		})
	}
}

// handleBlock2 hands bw a 2.04 block num, with more to follow, of size bytes.
func handleBlock2(ctx context.Context, t *testing.T, bw *BlockWise[*testClient], remote net.Addr, num int64, size int, options ...message.Option) {
	resp := bw.cc.AcquireMessage(ctx)
	defer bw.cc.ReleaseMessage(resp)
	resp.SetCode(codes.Changed)
	resp.SetToken(message.Token{1})
	for _, o := range options {
		resp.SetOptionBytes(o.ID, o.Value)
	}
	value, err := EncodeBlockOption(SZX16, num, true)
	require.NoError(t, err)
	resp.SetOptionUint32(message.Block2, value)
	resp.SetBody(bytes.NewReader(make([]byte, size)))
	w := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	defer func() { bw.cc.ReleaseMessage(w.Message()) }()
	bw.Handle(w, resp, SZX16, 1024, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		t.Error("the block was delivered")
	})
}
