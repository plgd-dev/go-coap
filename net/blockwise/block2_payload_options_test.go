package blockwise

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type payloadOptionsRequest struct {
	token         message.Token
	query         string
	contentFormat *message.MediaType
	continuation  bool
	// num is the Block2 number of a continuation, 1 when zero.
	num uint32
	// repeatPayload makes a continuation repeat the payload of the request
	// and the options that describe it.
	repeatPayload bool
	// payloadOptions makes a continuation without a payload carry the
	// options that describe the payload: Content-Format contentFormat, or
	// that of the request, and OCF-Content-Format-Version version.
	payloadOptions bool
	version        uint32
	// withoutContentFormat and withoutVersion leave out one of them.
	withoutContentFormat bool
	withoutVersion       bool
}

type payloadOptionsReceiver struct {
	t       *testing.T
	r       *block1Receiver
	method  codes.Code
	body    []byte
	calls   int
	handler func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message)
}

func newPayloadOptionsReceiver(t *testing.T, method codes.Code) *payloadOptionsReceiver {
	p := &payloadOptionsReceiver{
		t:      t,
		r:      newBlock1Receiver(t, time.Minute),
		method: method,
		body:   bytes.Repeat([]byte{0x42}, 2*testBlock1Size+100),
	}
	p.handler = func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
		p.calls++
		requestBody, err := req.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("payload"), requestBody)
		require.NoError(t, w.SetResponse(codes.Content, message.AppOcfCbor, bytes.NewReader(p.body)))
	}
	return p
}

// send sends a request as IoTivity-Lite does: the initial request carries its
// payload with Content-Format and OCF-Content-Format-Version, a Block2
// continuation carries neither the payload nor the options that describe it,
// unless repeatPayload is set.
func (p *payloadOptionsReceiver) send(req payloadOptionsRequest) (codes.Code, []byte) {
	t := p.t
	msg := p.r.cc.AcquireMessage(t.Context())
	defer p.r.cc.ReleaseMessage(msg)
	msg.SetCode(p.method)
	msg.SetToken(req.token)
	require.NoError(t, msg.SetPath("/oic/rd"))
	if req.query != "" {
		require.NoError(t, msg.AddQuery(req.query))
	}
	msg.SetAccept(message.AppOcfCbor)
	msg.SetOptionUint32(message.OCFAcceptContentFormatVersion, 0x0800)
	if req.continuation {
		num := int64(1)
		if req.num != 0 {
			num = int64(req.num)
		}
		block, err := EncodeBlockOption(SZX1024, num, false)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, block)
	}
	if !req.continuation || req.repeatPayload || req.payloadOptions {
		contentFormat := message.AppOcfCbor
		if req.contentFormat != nil {
			contentFormat = *req.contentFormat
		}
		version := uint32(0x0800)
		if req.version != 0 {
			version = req.version
		}
		if !req.withoutContentFormat {
			msg.SetContentFormat(contentFormat)
		}
		if !req.withoutVersion {
			msg.SetOptionUint32(message.OCFContentFormatVersion, version)
		}
	}
	if !req.continuation || req.repeatPayload {
		msg.SetBody(bytes.NewReader([]byte("payload")))
	}
	w := responsewriter.New(p.r.cc.AcquireMessage(t.Context()), p.r.cc)
	defer func() { p.r.cc.ReleaseMessage(w.Message()) }()
	w.Message().SetToken(req.token)
	p.r.bw.Handle(w, msg, SZX1024, 64*1024, p.r.remote, p.handler)
	var payload []byte
	if w.Message().Body() != nil {
		var err error
		payload, err = w.Message().ReadBody()
		require.NoError(t, err)
	}
	return w.Message().Code(), payload
}

// rdPublishQuery is the query of the resource directory publish of IoTivity-Lite,
// whose response is large enough to be sent in blocks.
const rdPublishQuery = "rt=oic.wk.rdpub"

var payloadOptionsMethods = []codes.Code{codes.POST, codes.PUT, codes.PATCH, codes.IPATCH}

// A Block2 continuation of a method with a body carries no payload (RFC 7959
// section 3.3), so a client may omit the options that describe the payload.
// The continuation is still served from the stored response and the handler,
// which may not be idempotent, does not run again.
func TestBlock2BodyMethodContinuationWithoutPayloadOptions(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			for _, test := range []struct {
				name              string
				continuationToken message.Token
				repeatPayload     bool
			}{
				{name: "continuation with the token of the request", continuationToken: message.Token{1}},
				{name: "continuation with a new token", continuationToken: message.Token{2}},
				{name: "continuation with the token of the request repeating the payload", continuationToken: message.Token{1}, repeatPayload: true},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newPayloadOptionsReceiver(t, method)
					code, payload := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery})
					require.Equal(t, codes.Content, code)
					require.Equal(t, p.body[:testBlock1Size], payload)

					code, payload = p.send(payloadOptionsRequest{token: test.continuationToken, query: rdPublishQuery, continuation: true, repeatPayload: test.repeatPayload})
					require.Equal(t, codes.Content, code)
					require.Equal(t, p.body[testBlock1Size:2*testBlock1Size], payload)
					require.Equal(t, 1, p.calls)
				})
			}
		})
	}
}

// Only the options that describe the payload are left out of the match: a
// continuation that differs in another option does not resume the transfer.
func TestBlock2BodyMethodContinuationWithOtherOptionIsRejected(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			p := newPayloadOptionsReceiver(t, method)
			code, _ := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery})
			require.Equal(t, codes.Content, code)

			code, _ = p.send(payloadOptionsRequest{token: message.Token{2}, query: "rt=other", continuation: true})
			require.Equal(t, codes.RequestEntityIncomplete, code)
			require.Equal(t, 1, p.calls)
		})
	}
}

// Two transfers that differ only in the Content-Format of their requests both
// match a continuation with a new token, which therefore stays ambiguous and
// is rejected instead of being served a block of either of them.
func TestBlock2BodyMethodContinuationAmbiguousContentFormatIsRejected(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			p := newPayloadOptionsReceiver(t, method)
			code, _ := p.send(payloadOptionsRequest{token: message.Token{1}})
			require.Equal(t, codes.Content, code)
			json := message.AppJSON
			code, _ = p.send(payloadOptionsRequest{token: message.Token{2}, contentFormat: &json})
			require.Equal(t, codes.Content, code)

			code, _ = p.send(payloadOptionsRequest{token: message.Token{3}, continuation: true})
			require.Equal(t, codes.RequestEntityIncomplete, code)
			require.Equal(t, 2, p.calls)
		})
	}
}

// A continuation for a block past the end of the stored response, also the
// block right after the last one of a body of whole blocks, is a bad request.
// It is answered with 4.00, not left without a response, which a confirmable
// request would get as an Empty ACK followed by nothing, and the transfer is
// kept.
func TestBlock2BodyMethodContinuationPastEndIsRejected(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			for _, test := range []struct {
				name     string
				bodySize int
				num      uint32
			}{
				{name: "past the last block", bodySize: 2*testBlock1Size + 100, num: 3},
				{name: "right after the last whole block", bodySize: 2 * testBlock1Size, num: 2},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newPayloadOptionsReceiver(t, method)
					p.body = bytes.Repeat([]byte{0x42}, test.bodySize)
					code, _ := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery})
					require.Equal(t, codes.Content, code)

					code, _ = p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery, continuation: true, num: test.num})
					require.Equal(t, codes.BadRequest, code)
					require.Equal(t, 1, p.calls)

					code, payload := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery, continuation: true})
					require.Equal(t, codes.Content, code)
					require.Equal(t, p.body[testBlock1Size:2*testBlock1Size], payload)
				})
			}
		})
	}
}

// A continuation of a method with a body carries no payload (RFC 7959 section
// 3.3). One with a new token that carries a payload, which only the loosened
// match would tie to the stored response, does not continue it: its payload
// is not dropped silently, and as a continuation of no transfer it is
// rejected without running the handler.
func TestBlock2BodyMethodContinuationWithPayloadAndNewTokenIsRejected(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			p := newPayloadOptionsReceiver(t, method)
			code, _ := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery})
			require.Equal(t, codes.Content, code)

			code, _ = p.send(payloadOptionsRequest{token: message.Token{2}, query: rdPublishQuery, continuation: true, repeatPayload: true})
			require.Equal(t, codes.RequestEntityIncomplete, code)
			require.Equal(t, 1, p.calls)
		})
	}
}

// A continuation may omit the options that describe the payload, but those it
// carries must be those of the request: Content-Format and
// OCF-Content-Format-Version are compared, each when present.
func TestBlock2BodyMethodContinuationPayloadOptionsMustMatch(t *testing.T) {
	json := message.AppJSON
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			for _, test := range []struct {
				name     string
				req      payloadOptionsRequest
				accepted bool
			}{
				{name: "omitted", req: payloadOptionsRequest{}, accepted: true},
				{name: "same", req: payloadOptionsRequest{payloadOptions: true}, accepted: true},
				{name: "only the same Content-Format", req: payloadOptionsRequest{payloadOptions: true, withoutVersion: true}, accepted: true},
				{name: "only the same OCF-Content-Format-Version", req: payloadOptionsRequest{payloadOptions: true, withoutContentFormat: true}, accepted: true},
				{name: "only another Content-Format", req: payloadOptionsRequest{payloadOptions: true, withoutVersion: true, contentFormat: &json}},
				{name: "only another OCF-Content-Format-Version", req: payloadOptionsRequest{payloadOptions: true, withoutContentFormat: true, version: 0x0801}},
				{name: "other Content-Format", req: payloadOptionsRequest{payloadOptions: true, contentFormat: &json}},
				{name: "other OCF-Content-Format-Version", req: payloadOptionsRequest{payloadOptions: true, version: 0x0801}},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newPayloadOptionsReceiver(t, method)
					code, _ := p.send(payloadOptionsRequest{token: message.Token{1}, query: rdPublishQuery})
					require.Equal(t, codes.Content, code)

					req := test.req
					req.token = message.Token{2}
					req.query = rdPublishQuery
					req.continuation = true
					code, payload := p.send(req)
					if test.accepted {
						require.Equal(t, codes.Content, code)
						require.Equal(t, p.body[testBlock1Size:2*testBlock1Size], payload)
					} else {
						require.Equal(t, codes.RequestEntityIncomplete, code)
					}
					require.Equal(t, 1, p.calls)
				})
			}
		})
	}
}

// Two transfers that differ only in the Content-Format of their requests are
// told apart by a continuation that carries the Content-Format of one, or the
// token it was requested with.
func TestBlock2BodyMethodContinuationAmbiguousContentFormatIsResolved(t *testing.T) {
	json := message.AppJSON
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			for _, test := range []struct {
				name string
				req  payloadOptionsRequest
			}{
				{name: "by Content-Format", req: payloadOptionsRequest{token: message.Token{3}, payloadOptions: true, contentFormat: &json}},
				{name: "by token", req: payloadOptionsRequest{token: message.Token{2}}},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newPayloadOptionsReceiver(t, method)
					code, _ := p.send(payloadOptionsRequest{token: message.Token{1}})
					require.Equal(t, codes.Content, code)
					jsonBody := bytes.Repeat([]byte{0x43}, 2*testBlock1Size+100)
					p.body = jsonBody
					code, _ = p.send(payloadOptionsRequest{token: message.Token{2}, contentFormat: &json})
					require.Equal(t, codes.Content, code)

					req := test.req
					req.continuation = true
					code, payload := p.send(req)
					require.Equal(t, codes.Content, code)
					require.Equal(t, jsonBody[testBlock1Size:2*testBlock1Size], payload)
					require.Equal(t, 2, p.calls)
				})
			}
		})
	}
}

// A GET continuation that resumes no transfer, e.g. one that expired,
// regenerates the representation (RFC 7959 section 2.4). A block past the end
// of the new representation is a bad request, answered with 4.00 as for a
// stored response.
func TestBlock2RegeneratedGETContinuationPastEndIsRejected(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	body := bytes.Repeat([]byte{0x42}, 2*testBlock1Size)
	calls := 0
	for _, test := range []struct {
		num  int64
		code codes.Code
	}{
		{num: 1, code: codes.Content},
		{num: 2, code: codes.BadRequest},
	} {
		msg := r.cc.AcquireMessage(t.Context())
		msg.SetCode(codes.GET)
		msg.SetToken(message.Token{byte(test.num)})
		require.NoError(t, msg.SetPath(fmt.Sprintf("/a%d", test.num)))
		block, err := EncodeBlockOption(SZX1024, test.num, false)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, block)
		w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
		w.Message().SetToken(msg.Token())
		r.bw.Handle(w, msg, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			calls++
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		})
		require.Equal(t, test.code, w.Message().Code(), "block %v", test.num)
		r.cc.ReleaseMessage(w.Message())
		r.cc.ReleaseMessage(msg)
	}
	require.Equal(t, 2, calls)
}

// Two transfers that differ only in the OCF-Content-Format-Version of their
// requests are told apart by a continuation that carries the version of one,
// or the token it was requested with.
func TestBlock2BodyMethodContinuationAmbiguousVersionIsResolved(t *testing.T) {
	for _, method := range payloadOptionsMethods {
		t.Run(method.String(), func(t *testing.T) {
			for _, test := range []struct {
				name string
				req  payloadOptionsRequest
			}{
				{name: "by OCF-Content-Format-Version", req: payloadOptionsRequest{token: message.Token{3}, payloadOptions: true, withoutContentFormat: true, version: 0x0801}},
				{name: "by token", req: payloadOptionsRequest{token: message.Token{2}}},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newPayloadOptionsReceiver(t, method)
					code, _ := p.send(payloadOptionsRequest{token: message.Token{1}})
					require.Equal(t, codes.Content, code)
					otherBody := bytes.Repeat([]byte{0x44}, 2*testBlock1Size+100)
					p.body = otherBody
					code, _ = p.send(payloadOptionsRequest{token: message.Token{2}, version: 0x0801})
					require.Equal(t, codes.Content, code)

					req := test.req
					req.continuation = true
					code, payload := p.send(req)
					require.Equal(t, codes.Content, code)
					require.Equal(t, otherBody[testBlock1Size:2*testBlock1Size], payload)
					require.Equal(t, 2, p.calls)
				})
			}
		})
	}
}

// answerFailedContinuation answers a failed continuation request with the code
// of its failure and only reports a failed continuation of a response.
func TestAnswerFailedContinuation(t *testing.T) {
	for _, test := range []struct {
		name     string
		received codes.Code
		err      error
		want     codes.Code
	}{
		{name: "block not in the response", received: codes.POST, err: errBlockOutOfRange, want: codes.BadRequest},
		{name: "transfer gone", received: codes.POST, err: errBlock2TransferMissing, want: codes.RequestEntityIncomplete},
		{name: "other failure", received: codes.GET, err: errors.New("cannot read response"), want: codes.InternalServerError},
		{name: "response", received: codes.Content, err: errBlock2TransferMissing, want: codes.Empty},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
			defer func() { r.cc.ReleaseMessage(w.Message()) }()
			r.bw.answerFailedContinuation(w, receivedMessageSnapshot{code: test.received, token: message.Token{7}},
				fmt.Errorf("continueSendingMessage: %w", test.err))
			require.Equal(t, test.want, w.Message().Code())
			if test.want != codes.Empty {
				require.Equal(t, message.Token{7}, w.Message().Token())
			}
		})
	}
}
