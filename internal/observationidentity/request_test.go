package observationidentity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"strconv"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func requestTestContext(t *testing.T, recipient string) *oscore.Context {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("request test"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte(recipient),
	})
	require.NoError(t, err)
	return securityContext
}

func requestTestOptions(path string, options ...message.Option) message.Options {
	return append(message.Options{{ID: message.URIPath, Value: []byte(path)}}, options...)
}

func TestRequestSame(t *testing.T) {
	a, b := requestTestContext(t, "a"), requestTestContext(t, "b")
	fetch := func(payload string, options ...message.Option) Request {
		msg := message.Message{Code: codes.FETCH, Payload: []byte(payload), Options: requestTestOptions("x", options...)}
		return Request{Context: a, Code: msg.Code, Options: NewRequestOptions(msg.Options), Payload: NewPayload(msg)}
	}
	get := func(securityContext *oscore.Context, path string, options ...message.Option) Request {
		msg := message.Message{Code: codes.GET, Options: requestTestOptions(path, options...)}
		return Request{Context: securityContext, Code: msg.Code, Options: NewRequestOptions(msg.Options), Payload: NewPayload(msg)}
	}
	option := func(id message.OptionID, value string) message.Option {
		return message.Option{ID: id, Value: []byte(value)}
	}
	tag, otherTag := option(message.RequestTag, "1"), option(message.RequestTag, "2")
	block := option(message.Block1, "\x08")
	unknown := fetch("q", block)
	whole := func(body string) Request {
		request := fetch("q", block, tag)
		msg := pool.NewMessage(context.Background())
		msg.SetBody(bytes.NewReader([]byte(body)))
		request.Payload.Set(msg)
		return request
	}
	for _, test := range []struct {
		name string
		a, b Request
		want bool
	}{
		{name: "same", a: get(a, "x"), b: get(a, "x"), want: true},
		{name: "a new security context of the identity", a: get(a, "x"), b: get(requestTestContext(t, "a"), "x"), want: true},
		{name: "options that do not name the resource", a: get(a, "x"), b: get(a, "x", option(message.ETag, "e"), option(message.Block2, "\x06"), option(message.QBlock2, "\x08")), want: true},
		{name: "options of the transfer", a: get(a, "x"), b: get(a, "x", option(message.HopLimit, "\x02"), option(message.Size2, "1"), option(message.Echo, "e")), want: true},
		{name: "a critical NoCacheKey option", a: get(a, "x"), b: get(a, "x", option(29, "1"))},
		{name: "another resource", a: get(a, "x"), b: get(a, "y")},
		{name: "another representation", a: get(a, "x"), b: get(a, "x", option(message.Accept, "\x32"))},
		{name: "another identity", a: get(a, "x"), b: get(b, "x")},
		{name: "another method", a: get(a, "x"), b: fetch("")},
		{name: "another method without a payload to compare", a: get(a, "x"), b: Request{Context: a, Code: codes.POST, Options: NewRequestOptions(requestTestOptions("x"))}},
		{name: "same payload", a: fetch("q"), b: fetch("q", otherTag), want: true},
		{name: "another payload", a: fetch("q"), b: fetch("r")},
		{name: "itself", a: unknown, b: unknown, want: true},
		{name: "blocks without Request-Tag", a: unknown, b: fetch("q", block)},
		{name: "a block sent again", a: fetch("q", block, tag), b: fetch("q", block, tag)},
		{name: "a block of a known payload", a: whole("qr"), b: fetch("q", block, tag)},
		{name: "a block of the same payload", a: whole("qr"), b: whole("qr"), want: true},
		{name: "a block of a payload sent with the same Request-Tag later", a: whole("qr"), b: whole("qs")},
		{name: "a block and a whole payload", a: fetch("q", block, tag), b: fetch("q")},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, test.a.Same(test.b))
			require.Equal(t, test.want, test.b.Same(test.a))
		})
	}
}

type failingBody struct{ io.ReadSeeker }

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPayloadSet(t *testing.T) {
	msg := message.Message{Code: codes.FETCH, Payload: []byte("lo"), Options: message.Options{{ID: message.Block1, Value: []byte{0x10}}}}
	blocks, whole := NewPayload(msg), NewPayload(message.Message{Code: codes.FETCH, Payload: []byte("hello")})
	digest := sha256.Sum256([]byte("hello"))
	require.False(t, blocks.Known())
	require.False(t, blocks.IsOther(digest))
	require.True(t, whole.Known())
	require.False(t, whole.IsOther(digest))
	require.True(t, whole.IsOther(sha256.Sum256(nil)))
	require.False(t, blocks.same(whole))
	r := pool.NewMessage(context.Background())
	r.SetBody(failingBody{bytes.NewReader([]byte("hello"))})
	unreadable := NewPayload(msg)
	blocks.Set(r)
	unreadable.Set(r)
	require.True(t, blocks.Known())
	require.False(t, blocks.same(whole))
	require.False(t, blocks.same(unreadable))
	require.True(t, blocks.same(blocks))
	body := bytes.NewReader([]byte("hello"))
	_, err := body.Seek(3, io.SeekStart)
	require.NoError(t, err)
	r.SetBody(body)
	blocks.Set(r)
	require.True(t, blocks.same(whole))
	require.Equal(t, 2, body.Len(), "the position is kept")
	var none *Payload
	none.Set(r)
	require.True(t, none.Known())
	require.False(t, none.IsOther(digest))
	require.False(t, none.same(whole))
}

func TestHandled(t *testing.T) {
	var handled Handled
	require.False(t, handled.Done())
	handled.Set(1)
	require.True(t, handled.Done())
	var none *Handled
	none.Set(1)
	require.False(t, none.Done())
}

func TestRequests(t *testing.T) {
	request := func(path string) Request {
		return Request{Code: codes.GET, Options: NewRequestOptions(requestTestOptions(path))}
	}
	a, b := request("a"), request("b")
	var none Requests
	require.False(t, none.HasOther(a))
	one := none.With(a).With(a)
	require.False(t, one.HasOther(a))
	require.True(t, one.HasOther(b))
	two := one.Union(none.With(b))
	require.True(t, two.HasOther(a))
	require.False(t, one.HasOther(a), "the set before is not changed")
	require.False(t, two.WithoutUntil(b).HasOther(a))
	require.True(t, two.HasOther(a))

	three := two.With(request("c"))
	four := three.With(request("d"))
	three.With(request("e"))
	require.True(t, four.held[3].Same(request("d")), "a set shares no request that is added later")

	many := none
	for i := range maxRequests + 1 {
		many = many.With(request(strconv.Itoa(i)))
	}
	require.Len(t, many.held, maxRequests)
	for i := range maxRequests + 1 {
		many = many.WithoutUntil(request(strconv.Itoa(i)))
	}
	require.True(t, many.HasOther(a), "one that did not fit is not forgotten")
	require.True(t, none.Union(many).HasOther(a))
}

// A registration that came after the one that ended is not forgotten with it.
func TestRequestsWithoutUntil(t *testing.T) {
	request := func(path string, arrival uint64) Request {
		return Request{Code: codes.GET, Options: NewRequestOptions(requestTestOptions(path)), Arrival: arrival}
	}
	set := Requests{}.With(request("a", 2)).With(request("b", 1))
	other := request("c", 0)
	require.Len(t, set.WithoutUntil(request("a", 1)).held, 2)
	require.Len(t, set.WithoutUntil(request("a", 2)).held, 1)
	refreshed := set.With(request("a", 4)).With(request("a", 3))
	require.Len(t, refreshed.held, 2)
	require.Len(t, refreshed.WithoutUntil(request("a", 3)).held, 2)
	require.Len(t, set.WithoutUntil(request("a", 3)).held, 1, "the set before is not changed")
	require.False(t, refreshed.WithoutUntil(request("a", 4)).WithoutUntil(request("b", 1)).HasOther(other))
}

// A payload that is not known yet may turn out to be another one, but does not
// count before.
func TestRequestsWithUnknownPayload(t *testing.T) {
	msg := message.Message{Code: codes.FETCH, Payload: []byte("q"), Options: message.Options{{ID: message.Block1, Value: []byte{0x10}}, {ID: message.RequestTag, Value: []byte{1}}}}
	request := func() Request {
		return Request{Code: msg.Code, Options: NewRequestOptions(msg.Options), Payload: NewPayload(msg)}
	}
	set := func(r Request, body string) {
		message := pool.NewMessage(context.Background())
		message.SetBody(bytes.NewReader([]byte(body)))
		r.Payload.Set(message)
	}
	first, later := request(), request()
	set(first, "first")
	both := Requests{}.With(later).With(first).With(first)
	require.Len(t, both.held, 2)
	require.False(t, both.HasOther(first))
	require.True(t, both.HasOther(later), "it may be another one than the known one")
	set(later, "later")
	require.True(t, both.HasOther(first))
	require.True(t, both.HasOther(later))
}

func TestSharePayload(t *testing.T) {
	msg := message.Message{Code: codes.FETCH, Payload: []byte("q"), Options: message.Options{{ID: message.Block1, Value: []byte{0x10}}}}
	received := func(payload *Payload) context.Context {
		return WithReceivedRequest(context.Background(), Request{Code: msg.Code, Payload: payload})
	}
	require.Nil(t, ReceivedPayload(context.Background()))
	again, completed := NewPayload(msg), NewPayload(msg)
	require.Same(t, completed, ReceivedPayload(received(completed)))
	SharePayload(received(again), nil)
	SharePayload(context.Background(), completed)
	SharePayload(received(nil), completed)
	require.False(t, again.same(completed))

	SharePayload(received(completed), completed)
	SharePayload(received(again), completed)
	require.False(t, again.Known())
	require.True(t, again.same(completed))
	require.True(t, completed.same(again))
	require.False(t, again.same(NewPayload(msg)))
	require.False(t, again.IsOther(sha256.Sum256([]byte("other"))))
	r := pool.NewMessage(context.Background())
	r.SetBody(bytes.NewReader([]byte("query")))
	again.Set(r)
	require.True(t, again.Known())
	require.True(t, completed.Known())
	require.True(t, again.same(completed))
	require.True(t, again.IsOther(sha256.Sum256([]byte("other"))))
	require.False(t, again.IsOther(sha256.Sum256([]byte("query"))))
}

func TestShareHandled(t *testing.T) {
	received := func(handled *Handled) context.Context {
		return WithReceivedRequest(context.Background(), Request{Handled: handled})
	}
	require.Nil(t, ReceivedHandled(context.Background()))
	again, first := &Handled{}, &Handled{}
	ShareHandled(received(again), nil)
	ShareHandled(context.Background(), first)
	ShareHandled(received(nil), first)
	ShareHandled(received(first), first)
	ShareHandled(received(again), first)
	require.False(t, again.Done())
	again.Set(2)
	first.Set(3)
	require.True(t, first.Done())
	require.True(t, again.Done())
	require.Equal(t, uint64(2), first.Until(4))
	require.Equal(t, uint64(1), again.Until(1))
	require.Equal(t, uint64(4), (*Handled)(nil).Until(4))
}

func TestHandledMayObserve(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	require.True(t, (*Handled)(nil).MayObserve(1, true, yes))
	require.False(t, (*Handled)(nil).MayObserve(1, true, no))

	first, again := &Handled{}, &Handled{}
	ShareHandled(WithReceivedRequest(context.Background(), Request{Handled: again}), first)
	require.True(t, first.MayObserve(1, false, yes))
	require.True(t, first.MayObserve(1, true, no), "the registration was accepted")
	require.True(t, again.MayObserve(2, false, no), "a repeated answer tells the same")
	require.True(t, again.MayObserve(2, true, yes), "it registers again")
	require.False(t, again.MayObserve(3, true, no), "it registers again")
	require.False(t, first.MayObserve(1, false, yes), "the registration was refused")
	require.False(t, first.MayObserve(4, true, yes), "the registration was refused")
}

func TestReceivedRequest(t *testing.T) {
	require.Nil(t, ReceivedRequest(nil)) //nolint:staticcheck // a message may have no context
	require.Nil(t, ReceivedRequest(context.Background()))
	require.Equal(t, uint64(3), ReceivedRequest(WithReceivedRequest(context.Background(), Request{Arrival: 3})).Arrival)
}

func TestRecipientCheckRequest(t *testing.T) {
	securityContext := requestTestContext(t, "a")
	first := Request{Context: securityContext, Code: codes.GET, Options: NewRequestOptions(requestTestOptions("x"))}
	second := Request{Context: securityContext, Code: codes.GET, Options: NewRequestOptions(requestTestOptions("y"))}
	recipient := Recipient{Context: securityContext, Request: first}
	require.NoError(t, recipient.CheckRequest(first))
	require.ErrorIs(t, recipient.CheckRequest(second), ErrAmbiguousToken)
	require.ErrorIs(t, recipient.CheckRequest(Request{}), oscore.ErrOSCORERequired)
	require.NoError(t, Recipient{}.CheckRequest(Request{}))
}
