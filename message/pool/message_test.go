package pool_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/responseprotection"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/plgd-dev/go-coap/v3/test/net"
	udpCoder "github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

const (
	testPathABC              = "/a/b/c"
	firstQuery               = "first query"
	testPathDuplicateSlashes = "/a///b//c/"
)

func TestMessageSetPathAfterBufferGrowth(t *testing.T) {
	longSegment := strings.Repeat("a", 130)
	path := "/public/" + longSegment + "/original"
	options := message.Options{
		{ID: message.URIPath, Value: []byte(longSegment)},
		{ID: message.URIPath, Value: []byte("original")},
		{ID: message.URIQuery, Value: []byte("mode=safe")},
		{ID: 64974, Value: []byte{}},
	}
	want := message.Options{
		{ID: message.URIPath, Value: []byte("public")},
		{ID: message.URIPath, Value: []byte(longSegment)},
		{ID: message.URIPath, Value: []byte("original")},
		{ID: message.URIQuery, Value: []byte("mode=safe")},
		{ID: 64974, Value: []byte{}},
	}
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.SetupGet(path, message.Token{1}, options...))
	require.Equal(t, want, msg.Options())
	msg.SetType(message.Confirmable)
	msg.SetMessageID(42)
	for _, codec := range testCodecs {
		t.Run(codec.name, func(t *testing.T) {
			wire, err := msg.MarshalWithEncoder(codec.encoder)
			require.NoError(t, err)
			decoded := pool.NewMessage(context.Background())
			_, err = decoded.UnmarshalWithDecoder(codec.decoder, wire)
			require.NoError(t, err)
			require.Equal(t, want, decoded.Options())
		})
	}
}

func TestMessageResetDropsLargeOptionsTable(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	options := make(message.Options, 5000)
	for i := range options {
		options[i] = message.Option{ID: 300, Value: []byte{byte(i)}}
	}
	msg.SetMessage(message.Message{Options: options})
	require.Greater(t, cap(msg.Options()), 64)

	msg.Reset()

	require.LessOrEqual(t, cap(msg.Options()), 64)
}

type testCodec struct {
	name    string
	encoder pool.Encoder
	decoder pool.Decoder
}

var testCodecs = []testCodec{
	{name: "UDP", encoder: udpCoder.DefaultCoder, decoder: udpCoder.DefaultCoder},
	{name: "TCP", encoder: coder.DefaultCoder, decoder: coder.DefaultCoder},
}

func forEachCodec(t *testing.T, test func(t *testing.T, c testCodec)) {
	t.Helper()
	for _, c := range testCodecs {
		t.Run(c.name, func(t *testing.T) { test(t, c) })
	}
}

// marshalTestRequest encodes a request with the query and the payload.
func marshalTestRequest(t *testing.T, c testCodec, query, payload string) []byte {
	t.Helper()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetMessageID(1)
	request.SetToken(message.Token("tok"))
	require.NoError(t, request.AddQuery(query))
	request.SetBody(bytes.NewReader([]byte(payload)))
	wire, err := request.MarshalWithEncoder(c.encoder)
	require.NoError(t, err)
	return append([]byte(nil), wire...)
}

func unmarshalTestRequest(t *testing.T, c testCodec, msg *pool.Message, query, payload string) {
	t.Helper()
	_, err := msg.UnmarshalWithDecoder(c.decoder, marshalTestRequest(t, c, query, payload))
	require.NoError(t, err)
}

// retainedMessage holds what a caller may keep of a message after handing it
// back: the option table, an option value and the body reader.
type retainedMessage struct {
	options message.Options
	query   []byte
	body    io.ReadSeeker
}

func retainMessage(t *testing.T, msg *pool.Message) retainedMessage {
	t.Helper()
	query, err := msg.GetOptionBytes(message.URIQuery)
	require.NoError(t, err)
	return retainedMessage{options: msg.Options(), query: query, body: msg.Body()}
}

// check reports whether the retained data still holds the query firstQuery
// and, when a body was retained, payload. It reads the body with ReadAt, so
// that it does not move the reader.
func (r retainedMessage) check(payload string) error {
	if string(r.query) != firstQuery {
		return fmt.Errorf("retained query %q", r.query)
	}
	got, err := r.options.GetBytes(message.URIQuery)
	if err != nil || string(got) != firstQuery {
		return fmt.Errorf("retained options query %q: %w", got, err)
	}
	if r.body == nil {
		return nil
	}
	readerAt, ok := r.body.(io.ReaderAt)
	if !ok {
		return fmt.Errorf("retained body %T cannot be read at an offset", r.body)
	}
	gotBody := make([]byte, len(payload)+1)
	n, err := readerAt.ReadAt(gotBody, 0)
	if !errors.Is(err, io.EOF) || string(gotBody[:n]) != payload {
		return fmt.Errorf("retained body %q: %w", gotBody[:n], err)
	}
	return nil
}

func (r retainedMessage) requireUnchanged(t *testing.T, payload string) {
	t.Helper()
	require.NoError(t, r.check(payload))
}

func TestUnmarshalDataRemainsValidAfterReset(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		msg := pool.NewMessage(context.Background())
		unmarshalTestRequest(t, c, msg, firstQuery, "first body")
		retained := retainMessage(t, msg)

		msg.Reset()
		unmarshalTestRequest(t, c, msg, "other query", "other body")
		retained.requireUnchanged(t, "first body")
	})
}

func TestUnmarshalTwiceKeepsEarlierData(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		msg := pool.NewMessage(context.Background())
		unmarshalTestRequest(t, c, msg, firstQuery, "first body")
		retained := retainMessage(t, msg)

		unmarshalTestRequest(t, c, msg, "other query", "other body")
		retained.requireUnchanged(t, "first body")
	})
}

func TestDecodeAndResetAllocations(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		wire := marshalTestRequest(t, c, firstQuery, "first body")
		msg := pool.NewMessage(context.Background())
		allocs := testing.AllocsPerRun(100, func() {
			if _, err := msg.UnmarshalWithDecoder(c.decoder, wire); err != nil {
				panic(err)
			}
			msg.Reset()
		})
		// The copy of the data, the option table and the body reader: Reset
		// itself allocates nothing.
		require.InDelta(t, 3, allocs, 0)
	})
}

func TestSetterOptionsRemainValidAfterReset(t *testing.T) {
	build := func(msg *pool.Message, query, etag string) {
		msg.SetCode(codes.GET)
		require.NoError(t, msg.SetPath("/a/b"))
		require.NoError(t, msg.AddQuery(query))
		require.NoError(t, msg.SetETag([]byte(etag)))
		msg.SetContentFormat(message.AppJSON)
	}

	msg := pool.NewMessage(context.Background())
	build(msg, firstQuery, "etag-1")
	retained := retainMessage(t, msg)
	etag, err := msg.ETag()
	require.NoError(t, err)

	msg.Reset()
	build(msg, "other query", "etag-2")
	retained.requireUnchanged(t, "")
	require.Equal(t, "etag-1", string(etag))
}

func TestCopiedOptionsRemainValidAfterReset(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		newSource := func(query, payload string) *pool.Message {
			src := pool.NewMessage(context.Background())
			unmarshalTestRequest(t, c, src, query, payload)
			return src
		}

		// The reassembled block-wise message copies the options of the first block.
		dst := pool.NewMessage(context.Background())
		dst.ResetOptionsTo(newSource(firstQuery, "first body").Options())
		retained := retainMessage(t, dst)
		dst.Reset()
		dst.ResetOptionsTo(newSource("other query", "other body").Options())
		retained.requireUnchanged(t, "")

		// Q-Block stores and replays messages through Clone.
		dst.Reset()
		require.NoError(t, newSource(firstQuery, "first body").Clone(dst))
		retained = retainMessage(t, dst)
		dst.Reset()
		require.NoError(t, newSource("other query", "other body").Clone(dst))
		retained.requireUnchanged(t, "first body")
	})
}

func TestEmptyOptionValueIsNotNil(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	for range 2 {
		// An option of value 0 takes no bytes, before and after a Reset.
		msg.SetObserve(0)
		opts := msg.Options()
		require.Len(t, opts, 1)
		require.NotNil(t, opts[0].Value)
		require.Empty(t, opts[0].Value)
		msg.Reset()
	}
}

func TestSettersKeepValuesAcrossBufferGrowth(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	for range 2 {
		values := make([]string, 0, 40)
		for i := range 40 {
			v := fmt.Sprintf("value-%02d", i)
			require.NoError(t, msg.AddOptionString(message.URIQuery, v))
			values = append(values, v)
		}
		queries, err := msg.Queries()
		require.NoError(t, err)
		require.Equal(t, values, queries)
		// The next message starts from the sizes of this one.
		msg.Reset()
	}
}

// requireValuesCapped checks that appending to any option value of opts
// cannot write over the value that follows it.
func requireValuesCapped(t *testing.T, opts message.Options) {
	t.Helper()
	require.NotEmpty(t, opts)
	for _, opt := range opts {
		require.Equal(t, len(opt.Value), cap(opt.Value), "option %v", opt.ID)
	}
}

func TestRetainedValuesAreCapped(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		msg := pool.NewMessage(context.Background())
		_, err := msg.UnmarshalWithDecoder(c.decoder, marshalTestRequest(t, c, "a=1", "body"))
		require.NoError(t, err)
		require.NoError(t, msg.AddQuery("b=2"))
		requireValuesCapped(t, msg.Options())
	})

	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.SetPath("/a/b/c"))
	require.NoError(t, msg.AddQuery("x=1"))
	msg.AddOptionBytes(message.ETag, []byte("etag"))
	msg.SetOptionBytes(message.IfMatch, []byte("match"))
	msg.SetContentFormat(message.AppJSON)
	requireValuesCapped(t, msg.Options())
	dst := pool.NewMessage(context.Background())
	dst.ResetOptionsTo(msg.Options())
	requireValuesCapped(t, dst.Options())
}

func TestSetMessageCapsValues(t *testing.T) {
	// Two values that share one caller buffer.
	buf := []byte("ab")
	msg := pool.NewMessage(context.Background())
	msg.SetMessage(message.Message{Options: message.Options{
		{ID: message.URIPath, Value: buf[:1]},
		{ID: message.URIQuery, Value: buf[1:]},
	}})
	requireValuesCapped(t, msg.Options())

	path, err := msg.GetOptionBytes(message.URIPath)
	require.NoError(t, err)
	path = append(path, 'x')
	require.Equal(t, "ax", string(path))
	query, err := msg.GetOptionBytes(message.URIQuery)
	require.NoError(t, err)
	require.Equal(t, "b", string(query))
	require.Equal(t, "ab", string(buf))
}

func TestSetTokenKeepsDecodedData(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		msg := pool.NewMessage(context.Background())
		unmarshalTestRequest(t, c, msg, firstQuery, "first body")
		retained := retainMessage(t, msg)

		// A longer token must not be written over the decoded options and payload.
		msg.SetToken(message.Token("01234567"))
		require.Equal(t, message.Token("01234567"), msg.Token())
		retained.requireUnchanged(t, "first body")
	})
}

func TestSetTokenKeepsCallerToken(t *testing.T) {
	// After SetMessage the token is the caller's slice; a longer token must not
	// be written into the spare capacity behind it.
	data := []byte("token---")
	msg := pool.NewMessage(context.Background())
	msg.SetMessage(message.Message{Code: codes.GET, Token: data[:5]})
	msg.SetToken(message.Token("12345678"))
	require.Equal(t, message.Token("12345678"), msg.Token())
	require.Equal(t, "token---", string(data))

	// A shorter token must not be written over the caller's token either.
	msg.SetMessage(message.Message{Code: codes.GET, Token: data[:5]})
	msg.SetToken(message.Token("ab"))
	require.Equal(t, message.Token("ab"), msg.Token())
	require.Equal(t, "token---", string(data))
}

// TestRetainedDataWhileReused reads data retained from a message while the
// message decodes other data and is reset, so that the race detector reports
// any write to it.
func TestRetainedDataWhileReused(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		other := marshalTestRequest(t, c, "other query", "other body")
		msg := pool.NewMessage(context.Background())
		unmarshalTestRequest(t, c, msg, firstQuery, "first body")
		retained := retainMessage(t, msg)
		msg.Reset()

		done := make(chan struct{})
		readErr := make(chan error, 1)
		go func() {
			for {
				select {
				case <-done:
					readErr <- nil
					return
				default:
				}
				if err := retained.check("first body"); err != nil {
					readErr <- err
					return
				}
			}
		}()
		for range 1000 {
			_, err := msg.UnmarshalWithDecoder(c.decoder, other)
			require.NoError(t, err)
			msg.Reset()
		}
		close(done)
		require.NoError(t, <-readErr)
	})
}

func TestFailedDecodeClearsEarlierData(t *testing.T) {
	forEachCodec(t, func(t *testing.T, c testCodec) {
		msg := pool.NewMessage(context.Background())
		unmarshalTestRequest(t, c, msg, firstQuery, "first body")
		require.NotNil(t, msg.Token())

		// Too short for a header of either coder.
		_, err := msg.UnmarshalWithDecoder(c.decoder, []byte{0xff})
		require.Error(t, err)
		require.Equal(t, codes.Empty, msg.Code())
		require.Nil(t, msg.Token())
		require.Empty(t, msg.Options())
		require.Nil(t, msg.Body())
		require.NotContains(t, msg.String(), "PayloadLen")
	})
}

// growingDecoder decodes numOptions options into a table it allocates itself,
// as a custom Decoder may do instead of returning ErrOptionsTooSmall.
type growingDecoder struct {
	numOptions int
}

func (d growingDecoder) Decode(buf []byte, m *message.Message) (int, error) {
	m.Code = codes.GET
	m.Options = make(message.Options, 0, 2*message.MaxDecodedOptions)
	for range d.numOptions {
		m.Options = append(m.Options, message.Option{ID: message.URIQuery, Value: buf[:1:1]})
	}
	return len(buf), nil
}

func TestDecodeLimitsOptionsOfGrowingDecoder(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	_, err := msg.UnmarshalWithDecoder(growingDecoder{numOptions: message.MaxDecodedOptions}, []byte{'a'})
	require.NoError(t, err)
	require.Len(t, msg.Options(), message.MaxDecodedOptions)

	_, err = msg.UnmarshalWithDecoder(growingDecoder{numOptions: message.MaxDecodedOptions + 1}, []byte{'a'})
	require.ErrorIs(t, err, message.ErrTooManyOptions)
	require.Empty(t, msg.Options())
}

func TestOptionsHintIgnoresDecodedMessages(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	for range 2 {
		require.NoError(t, msg.SetPath("/a/b"))
		msg.Reset()
	}
	require.Equal(t, 2, pool.OptionsHintOf(msg))

	// A decoded message with many options does not raise the hint.
	req := pool.NewMessage(context.Background())
	for i := range 10 {
		req.AddOptionUint32(message.URIQuery, uint32(i))
	}
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	require.NoError(t, err)
	msg.Reset()
	require.Equal(t, 2, pool.OptionsHintOf(msg))
}

func TestValueBufferHintFollowsLastMessage(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.AddOptionString(message.URIQuery, strings.Repeat("a", 200)))
	msg.Reset()
	require.Equal(t, 200, pool.ValueBufferHintOf(msg))

	// A small message after a large one lowers the hint again.
	require.NoError(t, msg.AddOptionString(message.URIQuery, "a=1"))
	msg.Reset()
	require.Equal(t, 3, pool.ValueBufferHintOf(msg))
}

func TestSetupRFC8132Requests(t *testing.T) {
	tests := []struct {
		name  string
		code  codes.Code
		setup func(*pool.Message, string, message.Token, io.ReadSeeker) error
	}{
		{"FETCH", codes.FETCH, func(m *pool.Message, path string, token message.Token, body io.ReadSeeker) error {
			return m.SetupFetch(path, token, message.AppOctets, body)
		}},
		{"PATCH", codes.PATCH, func(m *pool.Message, path string, token message.Token, body io.ReadSeeker) error {
			return m.SetupPatch(path, token, message.AppOctets, body)
		}},
		{"iPATCH", codes.IPATCH, func(m *pool.Message, path string, token message.Token, body io.ReadSeeker) error {
			return m.SetupIPatch(path, token, message.AppOctets, body)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			token := message.Token{1, 2}
			require.NoError(t, tt.setup(req, "/resource", token, bytes.NewReader([]byte("payload"))))
			require.Equal(t, tt.code, req.Code())
			require.Equal(t, token, req.Token())
			path, err := req.Path()
			require.NoError(t, err)
			require.Equal(t, "/resource", path)
			format, err := req.ContentFormat()
			require.NoError(t, err)
			require.Equal(t, message.AppOctets, format)
			body, err := req.ReadBody()
			require.NoError(t, err)
			require.Equal(t, []byte("payload"), body)

			invalidPath := pool.NewMessage(context.Background())
			require.Error(t, tt.setup(invalidPath, strings.Repeat("x", 256), token, bytes.NewReader([]byte("payload"))))
		})
	}

	fetch := pool.NewMessage(context.Background())
	require.NoError(t, fetch.SetupFetch("/resource", message.Token{1}, message.AppOctets, nil))
	require.False(t, fetch.HasOption(message.ContentFormat), "empty FETCH requests do not need Content-Format")

	for _, setup := range []func() error{
		func() error { return fetch.SetupFetch("/resource", message.Token{1}, message.AppOctets, nil) },
		func() error { return fetch.SetupPatch("/resource", message.Token{1}, message.AppOctets, nil) },
		func() error { return fetch.SetupIPatch("/resource", message.Token{1}, message.AppOctets, nil) },
	} {
		require.NoError(t, setup())
		require.False(t, fetch.HasOption(message.ContentFormat), "empty requests do not need Content-Format")
	}
}

func TestPoolAcquireClearsTransientState(t *testing.T) {
	p := pool.New(1, 2048)
	for i := 0; i < 64; i++ {
		msg := p.AcquireMessage(context.Background())
		require.False(t, msg.IsHijacked(), "a recycled message must not retain its previous owner's hijack")
		require.False(t, msg.MatchedByMessageID(), "a recycled message must not retain its previous MID match")
		require.False(t, msg.AnswersRegistration(), "a recycled message must not retain what its previous MID match told")
		require.Zero(t, msg.Sequence(), "a recycled message must not retain its previous sequence")
		require.Zero(t, msg.ResponseProtection(), "a recycled message must not retain how OSCORE accepted it")
		msg.Hijack()
		msg.SetMatchedByMessageID(true)
		msg.SetAnswersRegistration(true)
		msg.SetSequence(uint64(i + 1))
		msg.SetResponseProtection(responseprotection.Verified)
		p.ReleaseMessage(msg)
	}
}

func TestPoolReleaseMessageIfNotHijacked(t *testing.T) {
	p := pool.New(1, 2048)
	for i := 0; i < 64; i++ {
		msg := p.AcquireMessage(context.Background())
		generation := msg.Generation()
		msg.Hijack()
		p.ReleaseMessageIfNotHijacked(msg, generation)
		require.True(t, msg.IsHijacked())
		p.ReleaseMessage(msg)

		next := p.AcquireMessage(context.Background())
		next.SetMessageID(42)
		p.ReleaseMessageIfNotHijacked(msg, generation)
		require.Equal(t, int32(42), next.MessageID(), "stale cleanup must not reset a reused acquisition")
		p.ReleaseMessageIfNotHijacked(next, next.Generation())
	}
}

func TestPoolConcurrentReleaseClaimsMessageOnce(t *testing.T) {
	p := pool.New(2, 2048)
	for i := 0; i < 64; i++ {
		msg := p.AcquireMessage(context.Background())
		generation := msg.Generation()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			p.ReleaseMessage(msg)
		}()
		go func() {
			defer wg.Done()
			<-start
			p.ReleaseMessageIfNotHijacked(msg, generation)
		}()
		close(start)
		wg.Wait()

		first := p.AcquireMessage(context.Background())
		second := p.AcquireMessage(context.Background())
		require.NotSame(t, first, second, "release must not publish the same message twice")
		first.SetMessageID(42)
		second.SetMessageID(43)
		p.ReleaseMessageIfNotHijacked(msg, generation)
		require.Equal(t, int32(42), first.MessageID())
		require.Equal(t, int32(43), second.MessageID())
		p.ReleaseMessage(first)
		p.ReleaseMessage(second)
	}
}

func TestMessageSetPathEmptyAndRoot(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.SetPath("/x"))
	// "" leaves the path unchanged
	require.NoError(t, msg.SetPath(""))
	path, err := msg.Path()
	require.NoError(t, err)
	require.Equal(t, "/x", path)
	// "/" removes the path
	require.NoError(t, msg.SetPath("/"))
	_, err = msg.Path()
	require.ErrorIs(t, err, message.ErrOptionNotFound)

	// SetupGet with "" keeps a path passed in the options
	require.NoError(t, msg.SetupGet("", message.Token{1}, message.Option{ID: message.URIPath, Value: []byte("y")}))
	path, err = msg.Path()
	require.NoError(t, err)
	require.Equal(t, "/y", path)
}

func TestMessageSetPath(t *testing.T) {
	type args struct {
		p string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		want    string
	}{
		{
			name:    "Empty",
			args:    args{p: ""},
			wantErr: true,
		},
		{
			name:    "Empty (slash)",
			args:    args{p: "/"},
			wantErr: true,
		},
		{
			name: "Empty (multiple slashes)",
			args: args{p: "//////////"},
			want: "//////////",
		},
		{
			name: "Basic path",
			args: args{p: testPathABC},
			want: testPathABC,
		},
		{
			name: "Bath with duplicit slashes",
			args: args{p: testPathDuplicateSlashes},
			want: testPathDuplicateSlashes,
		},
		{
			name: "Path without first slash",
			args: args{p: "a/b/c"},
			want: testPathABC,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			err := msg.SetPath(tt.args.p)
			require.NoError(t, err)
			path, err := msg.Path()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, path)
		})
	}
}

var maxURIPathLen = int(message.CoapOptionDefs[message.URIPath].MaxLen)

// URL is split by "/" into URI-Path options, however the maximal length
// of an URI-Path option is 255, so if a path segment is longer than the
// maximal length an error should be returned.
func TestMessageSetPathOptionLength(t *testing.T) {
	size := 4
	// try strings of length [4, 16, .., 65536]
	for i := 0; i < 8; i++ {
		msg := pool.NewMessage(context.Background())
		inPath := net.RandomURLString(size)
		wantErr := size-1 > maxURIPathLen // -1 for the starting '/'
		err := msg.SetPath(inPath)
		if wantErr {
			require.Error(t, err)
			continue
		}
		outPath, err := msg.Path()
		require.NoError(t, err)
		require.Equal(t, inPath, outPath)
		size *= 4
	}
}

func TestMessageSetPathValidLength(t *testing.T) {
	size := 4
	// try strings of length [4, 16, .., 65536]
	for i := 0; i < 8; i++ {
		msg := pool.NewMessage(context.Background())
		inPath := net.RandomValidURLString(size, maxURIPathLen)
		err := msg.SetPath(inPath)
		require.NoError(t, err)
		outPath, err := msg.Path()
		require.NoError(t, err)
		// empty segments are preserved, so the path must round-trip exactly
		require.Equal(t, inPath, outPath)
		size *= 4
	}
}

func TestMessageSetPathResolvesDotSegmentsWhenGrowing(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	// The segment of 300 bytes is resolved away, so the path is valid. The
	// rest does not fit the initial buffer, so SetPath grows it.
	resolved := strings.Repeat("/"+strings.Repeat("y", 200), 10)
	require.NoError(t, msg.SetPath("/"+strings.Repeat("x", 300)+"/.."+resolved))
	path, err := msg.Path()
	require.NoError(t, err)
	require.Equal(t, resolved, path)
}

func TestMessageStringOptionsRejectDotSegments(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.SetOptionString(message.URIPath, "original"))
	originalOptions := append(message.Options(nil), msg.Options()...)
	require.ErrorIs(t, msg.SetOptionString(message.URIPath, ".."), message.ErrInvalidEncoding)
	require.ErrorIs(t, msg.AddOptionString(message.LocationPath, "."), message.ErrInvalidEncoding)
	require.Equal(t, originalOptions, msg.Options())
}

func TestMessageStringOptionsRejectOverlongURIPath(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.SetOptionString(message.URIPath, "original"))
	originalOptions := append(message.Options(nil), msg.Options()...)
	overlongPath := strings.Repeat("x", maxURIPathLen+1)

	err := msg.SetOptionString(message.URIPath, overlongPath)
	require.ErrorIs(t, err, message.ErrInvalidValueLength)
	require.Equal(t, originalOptions, msg.Options())

	err = msg.AddOptionString(message.URIPath, overlongPath)
	require.ErrorIs(t, err, message.ErrInvalidValueLength)
	require.Equal(t, originalOptions, msg.Options())
}

func TestMessageStringOptionsLength(t *testing.T) {
	const unknownOption = message.OptionID(65000)
	tests := []struct {
		name    string
		id      message.OptionID
		value   string
		wantErr bool
	}{
		{name: "URI-Path of 255 bytes", id: message.URIPath, value: strings.Repeat("x", 255)},
		{name: "URI-Path of 256 bytes in 128 runes", id: message.URIPath, value: strings.Repeat("é", 128), wantErr: true},
		{name: "URI-Query of 255 bytes", id: message.URIQuery, value: strings.Repeat("q", 255)},
		{name: "URI-Query of 256 bytes", id: message.URIQuery, value: strings.Repeat("q", 256), wantErr: true},
		{name: "empty URI-Query", id: message.URIQuery},
		{name: "empty URI-Host", id: message.URIHost, wantErr: true},
		{name: "URI-Host of 1 byte", id: message.URIHost, value: "h"},
		{name: "URI-Host of 255 bytes", id: message.URIHost, value: strings.Repeat("h", 255)},
		{name: "URI-Host of 256 bytes", id: message.URIHost, value: strings.Repeat("h", 256), wantErr: true},
		{name: "Location-Path of 255 bytes", id: message.LocationPath, value: strings.Repeat("l", 255)},
		{name: "Location-Path of 256 bytes", id: message.LocationPath, value: strings.Repeat("l", 256), wantErr: true},
		{name: "Location-Query of 256 bytes", id: message.LocationQuery, value: strings.Repeat("q", 256), wantErr: true},
		{name: "Proxy-Uri of 1034 bytes", id: message.ProxyURI, value: strings.Repeat("u", 1034)},
		{name: "Proxy-Uri of 1035 bytes", id: message.ProxyURI, value: strings.Repeat("u", 1035), wantErr: true},
		{name: "empty Proxy-Scheme", id: message.ProxyScheme, wantErr: true},
		{name: "Proxy-Scheme of 1 byte", id: message.ProxyScheme, value: "c"},
		{name: "unknown option of 2000 bytes", id: unknownOption, value: strings.Repeat("v", 2000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, add := range []bool{false, true} {
				msg := pool.NewMessage(context.Background())
				var err error
				if add {
					err = msg.AddOptionString(tt.id, tt.value)
				} else {
					err = msg.SetOptionString(tt.id, tt.value)
				}
				if tt.wantErr {
					require.ErrorIs(t, err, message.ErrInvalidValueLength)
					require.Empty(t, msg.Options())
					continue
				}
				require.NoError(t, err)
				value, err := msg.Options().GetString(tt.id)
				require.NoError(t, err)
				require.Equal(t, tt.value, value)
			}
		})
	}
}

func TestMessageStringOptionsLimitEachValue(t *testing.T) {
	// The limit is per option value: a path of several Uri-Path segments may
	// be longer than 255 bytes (RFC 7252 section 5.10.1).
	msg := pool.NewMessage(context.Background())
	segment := strings.Repeat("s", 255)
	for range 3 {
		require.NoError(t, msg.AddOptionString(message.URIPath, segment))
	}
	path, err := msg.Path()
	require.NoError(t, err)
	require.Equal(t, "/"+segment+"/"+segment+"/"+segment, path)

	// A rejected value leaves the options stored before it.
	originalOptions := append(message.Options(nil), msg.Options()...)
	require.ErrorIs(t, msg.AddOptionString(message.URIQuery, strings.Repeat("q", 256)), message.ErrInvalidValueLength)
	require.ErrorIs(t, msg.SetOptionString(message.URIHost, ""), message.ErrInvalidValueLength)
	require.Equal(t, originalOptions, msg.Options())
}

func TestMessageAddQueryRejectsOverlongQuery(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.AddQuery("a=b"))
	err := msg.AddQuery(strings.Repeat("q", 256))
	require.ErrorIs(t, err, message.ErrInvalidValueLength)
	queries, err := msg.Queries()
	require.NoError(t, err)
	require.Equal(t, []string{"a=b"}, queries)
}

func TestMessageMustSetPath(t *testing.T) {
	type args struct {
		p string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "Basic path",
			args: args{p: testPathABC},
			want: testPathABC,
		},
		{
			name: "Bath with duplicit slashes",
			args: args{p: testPathDuplicateSlashes},
			want: testPathDuplicateSlashes,
		},
		{
			name: "Path without first slash",
			args: args{p: "a/b/c"},
			want: testPathABC,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			msg.MustSetPath(tt.args.p)
			path, err := msg.Path()
			require.NoError(t, err)
			require.Equal(t, tt.want, path)
		})
	}
}

func TestMessageAddQuery(t *testing.T) {
	type args struct {
		queries []string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name:    "Empty query",
			wantErr: true,
		},
		{
			name: "Single query",
			args: args{
				queries: []string{"a"},
			},
		},
		{
			name: "Multiple queries",
			args: args{
				queries: []string{"ab", "cdef", "ghijklmn"},
			},
		},
		{
			name: "Longest query",
			args: args{
				queries: []string{strings.Repeat("q", 255)},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			for _, q := range tt.args.queries {
				require.NoError(t, msg.AddQuery(q))
			}
			queries, err := msg.Queries()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.args.queries, queries)
		})
	}
}

func TestMessageAddETags(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	err := msg.AddETag([]byte{})
	require.Error(t, err)

	opts := make([][]byte, 2)
	opts[0] = []byte{13, 37}
	opts[1] = []byte{14, 42}
	err = msg.AddETag(opts[0])
	require.NoError(t, err)
	err = msg.AddETag(opts[1])
	require.NoError(t, err)

	maxETagPathLen := int(message.CoapOptionDefs[message.ETag].MaxLen)
	err = msg.AddETag([]byte(strings.Repeat("a", maxETagPathLen+1)))
	require.Error(t, err)

	buf := make([][]byte, 0)
	n, err := msg.ETags(buf)
	require.Error(t, err)
	buf = make([][]byte, n)
	n, err = msg.ETags(buf)
	require.NoError(t, err)
	require.Equal(t, len(opts), n)
	for i, v := range opts {
		t.Logf("verifying index: %v", i)
		require.Equal(t, v, buf[i])
	}
}

func TestMessageSetETag(t *testing.T) {
	maxETagPathLen := int(message.CoapOptionDefs[message.ETag].MaxLen)

	type args struct {
		value []byte
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name:    "Empty ETag",
			wantErr: true,
		},
		{
			name: "Basic ETag",
			args: args{
				value: []byte{13, 37},
			},
		},
		{
			name: "Too long ETag",
			args: args{
				value: []byte(strings.Repeat("a", maxETagPathLen+1)),
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			err := msg.SetETag(tt.args.value)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			value, err := msg.ETag()
			require.NoError(t, err)
			require.Equal(t, tt.args.value, value)
		})
	}
}

func TestMessageETag(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.False(t, msg.HasOption(message.ETag))
	_, err := msg.ETag()
	require.Error(t, err)

	etag := []byte{13, 37}
	err = msg.SetETag(etag)
	require.NoError(t, err)
	value, err := msg.ETag()
	require.NoError(t, err)
	require.Equal(t, etag, value)

	msg.Remove(message.ETag)
	require.False(t, msg.HasOption(message.ETag))
	_, err = msg.ETag()
	require.Error(t, err)

	maxETagPathLen := int(message.CoapOptionDefs[message.ETag].MaxLen)
	etag = make([]byte, 0)
	for i := 1; i <= maxETagPathLen; i++ {
		etag = append(etag, byte(i))
		err = msg.SetETag(etag)
		require.NoError(t, err)
	}
	value, err = msg.ETag()
	require.NoError(t, err)
	require.Equal(t, etag, value)
}

func TestMessageEcho(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	value, err := msg.Echo()
	require.ErrorIs(t, err, message.ErrOptionNotFound)
	require.Nil(t, value)

	for size := 1; size <= 40; size++ {
		echo := bytes.Repeat([]byte{byte(size)}, size)
		require.NoError(t, msg.SetEcho(echo))
		echo[0] = 99
		value, err = msg.Echo()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{byte(size)}, size), value)
		require.Len(t, msg.Options(), 1)
	}

	for _, invalid := range [][]byte{nil, {}, make([]byte, 41)} {
		require.ErrorIs(t, msg.SetEcho(invalid), message.ErrInvalidValueLength)
		value, err = msg.Echo()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{40}, 40), value)
	}

	msg.Remove(message.Echo)
	require.False(t, msg.HasOption(message.Echo))
	_, err = msg.Echo()
	require.ErrorIs(t, err, message.ErrOptionNotFound)
}

func TestMessageRequestTags(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	_, err := msg.RequestTag()
	require.ErrorIs(t, err, message.ErrOptionNotFound)

	first := []byte{1, 2}
	require.NoError(t, msg.AddRequestTag(first))
	first[0] = 9
	require.NoError(t, msg.AddRequestTag([]byte{3}))
	value, err := msg.RequestTag()
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2}, value)

	n, err := msg.RequestTags(nil)
	require.Error(t, err)
	require.Equal(t, 2, n)
	values := make([][]byte, n)
	n, err = msg.RequestTags(values)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, [][]byte{{1, 2}, {3}}, values)

	require.ErrorIs(t, msg.AddRequestTag(make([]byte, 9)), message.ErrInvalidValueLength)
	require.ErrorIs(t, msg.SetRequestTag(make([]byte, 9)), message.ErrInvalidValueLength)
	n, err = msg.RequestTags(values)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, [][]byte{{1, 2}, {3}}, values)

	for size := 0; size <= 8; size++ {
		tag := bytes.Repeat([]byte{byte(size)}, size)
		require.NoError(t, msg.SetRequestTag(tag))
		if size > 0 {
			tag[0] = 99
		}
		n, err = msg.RequestTags(values)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, bytes.Repeat([]byte{byte(size)}, size), values[0])
		require.True(t, msg.HasOption(message.RequestTag))
	}

	require.NoError(t, msg.SetRequestTag(nil))
	require.True(t, msg.HasOption(message.RequestTag))
	value, err = msg.RequestTag()
	require.NoError(t, err)
	require.Empty(t, value)
	require.NoError(t, msg.AddRequestTag(nil))
	n, err = msg.RequestTags(values)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	msg.Remove(message.RequestTag)
	require.False(t, msg.HasOption(message.RequestTag))
	_, err = msg.RequestTag()
	require.ErrorIs(t, err, message.ErrOptionNotFound)
}

type malFuncSeeker struct{}

func (m malFuncSeeker) Read([]byte) (int, error) {
	return 0, nil
}

func (m malFuncSeeker) Seek(int64, int) (int64, error) {
	return 0, errors.New("seek error")
}

type malFuncReader struct{}

func (m malFuncReader) Read([]byte) (int, error) {
	return 0, errors.New("read error")
}

func (m malFuncReader) Seek(int64, int) (int64, error) {
	return 0, nil
}

func TestMessageClone(t *testing.T) {
	original := pool.NewMessage(context.Background())
	original.SetMessageID(1)
	original.SetType(message.Confirmable)
	err := original.SetPath("/test")
	require.NoError(t, err)
	require.NoError(t, original.AddQuery("q1"))
	require.NoError(t, original.AddQuery("q2"))
	original.SetBody(bytes.NewReader([]byte("test body")))

	cloned := pool.NewMessage(original.Context())
	err = original.Clone(cloned)
	require.NoError(t, err)

	require.Equal(t, original.MessageID(), cloned.MessageID())
	require.Equal(t, original.Type(), cloned.Type())
	originalPath, err := original.Path()
	require.NoError(t, err)
	clonedPath, err := cloned.Path()
	require.NoError(t, err)
	require.Equal(t, originalPath, clonedPath)
	originalQueries, err := original.Queries()
	require.NoError(t, err)
	clonedQueries, err := cloned.Queries()
	require.NoError(t, err)
	require.Equal(t, originalQueries, clonedQueries)
	originalBody, err := original.ReadBody()
	require.NoError(t, err)
	clonedBody, err := cloned.ReadBody()
	require.NoError(t, err)
	require.Equal(t, originalBody, clonedBody)

	original.SetBody(malFuncSeeker{})
	err = original.Clone(cloned)
	require.Error(t, err)
	require.Equal(t, "seek error", err.Error())

	original.SetBody(malFuncReader{})
	err = original.Clone(cloned)
	require.Error(t, err)
	require.Contains(t, err.Error(), "read error")
}

func TestUnmarshalMessageWithMultipleOptions(t *testing.T) {
	tests := []struct {
		numOptions int
	}{
		{numOptions: 0},
		{numOptions: 8},
		{numOptions: 16},
		{numOptions: 32},
		{numOptions: 64},
		{numOptions: 1023},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("num-options-%v", tt.numOptions), func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			for i := 0; i < 64; i++ {
				req.AddOptionUint32(message.URIQuery, uint32(i))
			}
			data, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			msg := pool.NewMessage(context.Background())
			n, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
			require.NoError(t, err)
			require.Len(t, data, n)
			require.Equal(t, req.Options(), msg.Options())
		})
	}
}

func TestUnmarshalMessageWithZeroOptionCapacity(t *testing.T) {
	req := pool.NewMessage(context.Background())
	require.NoError(t, req.AddOptionString(message.URIPath, "resource"))
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	msg := pool.NewMessage(context.Background())
	msg.SetMessage(message.Message{})
	n, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	require.NoError(t, err)
	require.Len(t, data, n)
	require.Equal(t, req.Options(), msg.Options())
}

func TestMessageResetReleasesOptions(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	for _, numOptions := range []int{40, 20, 1000, 1} {
		req := pool.NewMessage(context.Background())
		for i := 0; i < numOptions; i++ {
			req.AddOptionUint32(message.URIQuery, uint32(i))
		}
		data, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		_, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
		require.NoError(t, err)
		require.Len(t, msg.Options(), numOptions)

		msg.Reset()
		require.Empty(t, msg.Options())
		// The decode table a message keeps in the pool must be neither large
		// nor, through its elements, keep the buffers of earlier messages.
		decodeOptions := pool.DecodeOptionsOf(msg)
		if numOptions > 64 {
			require.Nil(t, decodeOptions)
			continue
		}
		require.LessOrEqual(t, cap(decodeOptions), 64)
		for _, opt := range decodeOptions[:cap(decodeOptions)] {
			require.Nil(t, opt.Value)
		}
	}
}

func TestUnmarshalMessageWithTooManyOptions(t *testing.T) {
	const maxOptions = 1024
	frame := func(numOptions int) []byte {
		body := append([]byte{0xd0, 0x2f}, make([]byte, numOptions-1)...)
		extLen := len(body) - coder.MessageLength14Base
		return append([]byte{0xe0, byte(extLen >> 8), byte(extLen), byte(codes.GET)}, body...)
	}

	msg := pool.NewMessage(context.Background())
	data := frame(maxOptions)
	n, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	require.NoError(t, err)
	require.Len(t, data, n)
	require.Len(t, msg.Options(), maxOptions)

	msg.Reset()
	require.Empty(t, msg.Options())
	require.LessOrEqual(t, cap(msg.Options()), 64)

	for _, numOptions := range []int{maxOptions + 1, 32769} {
		_, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, frame(numOptions))
		require.ErrorIs(t, err, message.ErrTooManyOptions)
		require.LessOrEqual(t, cap(msg.Options()), maxOptions)
		msg.Reset()
	}

	msg.SetMessage(message.Message{})
	_, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, frame(maxOptions))
	require.NoError(t, err)
	require.Len(t, msg.Options(), maxOptions)

	// The limit applies even when the options buffer already exceeds it.
	msg.SetMessage(message.Message{Options: make(message.Options, 2*maxOptions)})
	_, err = msg.UnmarshalWithDecoder(udpCoder.DefaultCoder, append([]byte{0x40, byte(codes.GET), 0, 1, 0xb0}, make([]byte, maxOptions)...))
	require.ErrorIs(t, err, message.ErrTooManyOptions)
}

// etagOptions encodes stored one-byte ETag options followed by skipped empty
// ETag options (an elective option with an invalid length is not stored).
func etagOptions(stored, skipped int) []byte {
	data := make([]byte, 0, 2*stored+skipped)
	for i := range stored {
		if i == 0 {
			data = append(data, byte(message.ETag)<<4|1, 0)
			continue
		}
		data = append(data, 0x01, 0)
	}
	for range skipped {
		data = append(data, 0x00)
	}
	return data
}

func udpFrame(stored, skipped int) []byte {
	return append([]byte{0x40, byte(codes.GET), 0, 1}, etagOptions(stored, skipped)...)
}

func TestUnmarshalOptionLimitCountsStoredOptions(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	data := udpFrame(message.MaxDecodedOptions, 1)
	n, err := msg.UnmarshalWithDecoder(udpCoder.DefaultCoder, data)
	require.NoError(t, err)
	require.Len(t, data, n)
	require.Len(t, msg.Options(), message.MaxDecodedOptions)
}

func TestUnmarshalUDPMessageWithTooManyOptions(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	_, err := msg.UnmarshalWithDecoder(udpCoder.DefaultCoder, udpFrame(message.MaxDecodedOptions+1, 0))
	require.ErrorIs(t, err, message.ErrTooManyOptions)
	require.LessOrEqual(t, cap(msg.Options()), message.MaxDecodedOptions)

	// Options left from earlier use give the buffer a capacity above the
	// limit; decoding clears their length but must not raise the limit.
	msg.Reset()
	for range 2 * message.MaxDecodedOptions {
		msg.AddOptionBytes(message.ETag, []byte{0})
	}
	require.Greater(t, cap(msg.Options()), message.MaxDecodedOptions)
	_, err = msg.UnmarshalWithDecoder(udpCoder.DefaultCoder, udpFrame(message.MaxDecodedOptions+1, 0))
	require.ErrorIs(t, err, message.ErrTooManyOptions)
}

func TestUnmarshalReplacesOptionsFromEarlierDecode(t *testing.T) {
	// tcpFrame encodes a TCP GET frame with stored one-byte ETag options.
	tcpFrame := func(stored int) []byte {
		body := etagOptions(stored, 0)
		frame := make([]byte, 0, 4+len(body))
		switch {
		case len(body) < coder.MessageLength13Base:
			frame = append(frame, byte(len(body))<<4)
		case len(body) < coder.MessageLength14Base:
			frame = append(frame, 0xd0, byte(len(body)-coder.MessageLength13Base))
		default:
			extLen := len(body) - coder.MessageLength14Base
			frame = append(frame, 0xe0, byte(extLen>>8), byte(extLen))
		}
		frame = append(frame, byte(codes.GET))
		return append(frame, body...)
	}
	decoders := map[string]struct {
		decoder pool.Decoder
		frame   func(stored int) []byte
	}{
		"tcp": {decoder: coder.DefaultCoder, frame: tcpFrame},
		"udp": {decoder: udpCoder.DefaultCoder, frame: func(stored int) []byte { return udpFrame(stored, 0) }},
	}
	for name, d := range decoders {
		t.Run(name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			_, err := msg.UnmarshalWithDecoder(d.decoder, d.frame(message.MaxDecodedOptions))
			require.NoError(t, err)
			require.Len(t, msg.Options(), message.MaxDecodedOptions)

			_, err = msg.UnmarshalWithDecoder(d.decoder, d.frame(1))
			require.NoError(t, err)
			require.Equal(t, message.Options{{ID: message.ETag, Value: []byte{0}}}, msg.Options())
		})
	}
}

func TestSetMessagePreservesAliasedOptions(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	require.NoError(t, msg.AddOptionString(message.URIPath, "resource"))
	require.NoError(t, msg.AddOptionString(message.URIQuery, "key=value"))
	options := msg.Options()
	want := append(message.Options(nil), options...)

	msg.SetMessage(message.Message{
		Code:    codes.PUT,
		Options: options,
	})
	require.Equal(t, want, msg.Options())
	require.Equal(t, want, msg.Options())
}

func TestUnmarshalIntoReusedMessage(t *testing.T) {
	for _, tt := range []struct {
		name    string
		decoder pool.Decoder
		encoder pool.Encoder
	}{
		{name: "tcp", decoder: coder.DefaultCoder, encoder: coder.DefaultCoder},
		{name: "udp", decoder: udpCoder.DefaultCoder, encoder: udpCoder.DefaultCoder},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withEverything := pool.NewMessage(context.Background())
			withEverything.SetCode(codes.Content)
			withEverything.SetMessageID(1)
			withEverything.SetType(message.Confirmable)
			withEverything.SetToken(message.Token{0x01, 0x02})
			require.NoError(t, withEverything.SetPath("/stale"))
			withEverything.SetBody(bytes.NewReader([]byte("payload")))
			data, err := withEverything.MarshalWithEncoder(tt.encoder)
			require.NoError(t, err)

			withoutPayload := pool.NewMessage(context.Background())
			withoutPayload.SetCode(codes.Content)
			withoutPayload.SetMessageID(2)
			withoutPayload.SetType(message.Confirmable)
			emptyData, err := withoutPayload.MarshalWithEncoder(tt.encoder)
			require.NoError(t, err)

			msg := pool.NewMessage(context.Background())
			_, err = msg.UnmarshalWithDecoder(tt.decoder, data)
			require.NoError(t, err)
			require.NotNil(t, msg.Token())
			require.NotEmpty(t, msg.Options())
			require.NotNil(t, msg.Body())

			_, err = msg.UnmarshalWithDecoder(tt.decoder, emptyData)
			require.NoError(t, err)
			require.Nil(t, msg.Token())
			require.Empty(t, msg.Options())
			require.Nil(t, msg.Body())
		})
	}
}

func TestMessageSetObserveUses24Bits(t *testing.T) {
	tests := []struct {
		name    string
		observe uint32
		want    uint32
	}{
		{name: "max", observe: message.MaxObserve, want: message.MaxObserve},
		{name: "wrap", observe: message.MaxObserve + 1, want: 0},
		{name: "after-wrap", observe: message.MaxObserve + 6, want: 5},
		{name: "max-uint32", observe: ^uint32(0), want: message.MaxObserve},
	}
	forEachCodec(t, func(t *testing.T, c testCodec) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				msg := pool.NewMessage(context.Background())
				msg.SetCode(codes.Content)
				msg.SetType(message.NonConfirmable)
				msg.SetMessageID(1)
				msg.SetObserve(tt.observe)
				data, err := msg.MarshalWithEncoder(c.encoder)
				require.NoError(t, err)

				received := pool.NewMessage(context.Background())
				_, err = received.UnmarshalWithDecoder(c.decoder, data)
				require.NoError(t, err)
				got, err := received.Observe()
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
			})
		}
	})
}

func TestMessageSetOptionUint32LimitsObserveTo24Bits(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.Content)
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(1)
	msg.SetOptionUint32(message.Observe, message.MaxObserve+6)
	forEachCodec(t, func(t *testing.T, c testCodec) {
		data, err := msg.MarshalWithEncoder(c.encoder)
		require.NoError(t, err)

		received := pool.NewMessage(context.Background())
		_, err = received.UnmarshalWithDecoder(c.decoder, data)
		require.NoError(t, err)
		got, err := received.Observe()
		require.NoError(t, err)
		require.Equal(t, uint32(5), got)
	})
}

func TestSetMessageKeepsSequence(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	msg.SetSequence(7)
	msg.SetMessage(message.Message{Code: codes.GET, Token: message.Token{1}, MessageID: 1, Type: message.Confirmable})
	require.Equal(t, uint64(7), msg.Sequence())
	msg.Reset()
	require.Zero(t, msg.Sequence())
}

func TestOptionUint32SettersPanicOnTooLongValue(t *testing.T) {
	for name, set := range map[string]func(*pool.Message, message.OptionID, uint32){
		"SetOptionUint32": (*pool.Message).SetOptionUint32,
		"AddOptionUint32": (*pool.Message).AddOptionUint32,
	} {
		t.Run(name, func(t *testing.T) {
			msg := pool.NewMessage(context.Background())
			require.Panics(t, func() { set(msg, message.HopLimit, 256) })
			require.False(t, msg.HasOption(message.HopLimit))
			require.NotPanics(t, func() { set(msg, message.HopLimit, 255) })
		})
	}
}
