package responsewriter_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type testClient struct{}

func (testClient) ReleaseMessage(*pool.Message) {}

type releaseRecorder struct {
	released *[]*pool.Message
}

func (c releaseRecorder) ReleaseMessage(m *pool.Message) {
	*c.released = append(*c.released, m)
}

func TestSetMessageReleasesOnlyOverriddenMessage(t *testing.T) {
	var released []*pool.Message
	response := pool.NewMessage(context.Background())
	w := responsewriter.New(response, releaseRecorder{released: &released})

	w.SetMessage(response)
	require.Empty(t, released)
	require.Same(t, response, w.Message())
	require.False(t, w.MessageReplaced())

	replacement := pool.NewMessage(context.Background())
	w.SetMessage(replacement)
	require.Equal(t, []*pool.Message{response}, released)
	require.Same(t, replacement, w.Message())
	require.True(t, w.MessageReplaced())

	w.SetMessage(replacement)
	require.Equal(t, []*pool.Message{response}, released)
	require.Same(t, replacement, w.Message())
}

func TestSetMessageMarksMessageModified(t *testing.T) {
	received := pool.NewMessage(context.Background())
	received.SetCode(codes.Content)
	received.SetModified(false) // as decoding leaves a message
	w := responsewriter.New(pool.NewMessage(context.Background()), testClient{})

	w.SetMessage(received)
	require.True(t, w.Message().IsModified())
}

func TestInstalledRequestIsNotReleasedByTransport(t *testing.T) {
	for name, install := range map[string]func(*responsewriter.ResponseWriter[testClient], *pool.Message){
		"SetMessage": func(w *responsewriter.ResponseWriter[testClient], m *pool.Message) { w.SetMessage(m) },
		"Swap":       func(w *responsewriter.ResponseWriter[testClient], m *pool.Message) { w.Swap(m) },
	} {
		t.Run(name, func(t *testing.T) {
			messages := pool.New(4, 1024)
			request := messages.AcquireMessage(context.Background())
			generation := request.Generation()
			w := responsewriter.New(messages.AcquireMessage(context.Background()), testClient{})

			request.SetCode(codes.Content)
			install(w, request)
			// as the transport does after the handler returned
			messages.ReleaseMessageIfNotHijacked(request, generation)
			require.Equal(t, codes.Content, w.Message().Code())
			require.NotSame(t, request, messages.AcquireMessage(context.Background()))

			messages.ReleaseMessage(w.Message())
			require.Same(t, request, messages.AcquireMessage(context.Background()))
		})
	}
}

func TestSetResponseSuppressedByNoResponse(t *testing.T) {
	token := message.Token{1, 2, 3}
	noResponse4xx := message.Option{ID: message.NoResponse, Value: []byte{8}}

	t.Run("first response", func(t *testing.T) {
		response := pool.NewMessage(context.Background())
		response.SetToken(token)
		w := responsewriter.New(response, testClient{}, noResponse4xx)

		err := w.SetResponse(codes.NotFound, message.TextPlain, nil)
		require.ErrorIs(t, err, noresponse.ErrMessageNotInterested)
		require.False(t, w.Message().IsModified())
		code, observe, discarded := w.Discarded()
		require.True(t, discarded)
		require.Equal(t, codes.NotFound, code)
		require.False(t, observe)
		w.Message().SetObserve(1)
		_, observe, _ = w.Discarded()
		require.True(t, observe)

		require.NoError(t, w.SetResponse(codes.Empty, message.TextPlain, nil))
		_, _, discarded = w.Discarded()
		require.False(t, discarded)
	})

	t.Run("discards earlier response", func(t *testing.T) {
		response := pool.NewMessage(context.Background())
		response.SetToken(token)
		w := responsewriter.New(response, testClient{}, noResponse4xx)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("secret")),
			message.Option{ID: message.ETag, Value: []byte{1}}))
		require.True(t, w.Message().IsModified())

		err := w.SetResponse(codes.Forbidden, message.TextPlain, nil)
		require.ErrorIs(t, err, noresponse.ErrMessageNotInterested)
		require.False(t, w.Message().IsModified())
		require.Equal(t, codes.Empty, w.Message().Code())
		require.Empty(t, w.Message().Options())
		require.Nil(t, w.Message().Body())
		require.Equal(t, token, w.Message().Token())
	})

	t.Run("not suppressed response replaces earlier response", func(t *testing.T) {
		response := pool.NewMessage(context.Background())
		w := responsewriter.New(response, testClient{}, noResponse4xx)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("secret"))))

		require.NoError(t, w.SetResponse(codes.InternalServerError, message.TextPlain, nil))
		require.True(t, w.Message().IsModified())
		require.Equal(t, codes.InternalServerError, w.Message().Code())
	})
}

func TestDiscardKeepsSuppressedResponse(t *testing.T) {
	w := responsewriter.New(pool.NewMessage(context.Background()), testClient{}, message.Option{ID: message.NoResponse, Value: []byte{8}})
	require.ErrorIs(t, w.SetResponse(codes.NotFound, message.TextPlain, nil, message.Option{ID: message.Observe}), noresponse.ErrMessageNotInterested)
	w.Discard()
	code, observe, discarded := w.Discarded()
	require.True(t, discarded)
	require.True(t, observe)
	require.Equal(t, codes.NotFound, code)
}

func TestDiscard(t *testing.T) {
	w := responsewriter.New(pool.NewMessage(context.Background()), testClient{})
	_, _, discarded := w.Discarded()
	require.False(t, discarded)

	w.Discard()
	code, _, discarded := w.Discarded()
	require.True(t, discarded)
	require.Equal(t, codes.Empty, code)

	require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state")),
		message.Option{ID: message.Observe, Value: []byte{1}}))
	w.Discard()
	code, observe, discarded := w.Discarded()
	require.True(t, discarded)
	require.Equal(t, codes.Content, code)
	require.True(t, observe)
	require.False(t, w.Message().IsModified())
	require.Equal(t, codes.Empty, w.Message().Code())
	require.Empty(t, w.Message().Options())
	require.Nil(t, w.Message().Body())

	w.Message().SetCode(codes.RequestEntityTooLarge)
	_, _, discarded = w.Discarded()
	require.False(t, discarded)
}

func TestSetResponseWithoutBodyDiscardsEarlierBody(t *testing.T) {
	response := pool.NewMessage(context.Background())
	w := responsewriter.New(response, testClient{})
	require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("secret"))))

	require.NoError(t, w.SetResponse(codes.Forbidden, message.TextPlain, nil))
	require.Equal(t, codes.Forbidden, w.Message().Code())
	require.Empty(t, w.Message().Options())
	require.Nil(t, w.Message().Body())
}

func TestSetRequestOptionsReplacesNoResponse(t *testing.T) {
	noResponse4xx := message.Option{ID: message.NoResponse, Value: []byte{8}}
	noResponse2xx := message.Option{ID: message.NoResponse, Value: []byte{2}}

	t.Run("adds No-Response missing from New", func(t *testing.T) {
		w := responsewriter.New(pool.NewMessage(context.Background()), testClient{})
		w.SetRequestOptions(message.Option{ID: message.URIPath, Value: []byte("a")}, noResponse4xx)

		err := w.SetResponse(codes.NotFound, message.TextPlain, nil)
		require.ErrorIs(t, err, noresponse.ErrMessageNotInterested)
		require.False(t, w.Message().IsModified())
		require.Equal(t, codes.Empty, w.Message().Code())
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		require.Equal(t, codes.Content, w.Message().Code())
	})

	t.Run("replaces No-Response from New", func(t *testing.T) {
		w := responsewriter.New(pool.NewMessage(context.Background()), testClient{}, noResponse4xx)
		w.SetRequestOptions(noResponse2xx)

		require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
		require.Equal(t, codes.NotFound, w.Message().Code())
		require.ErrorIs(t, w.SetResponse(codes.Content, message.TextPlain, nil), noresponse.ErrMessageNotInterested)
	})

	t.Run("options without No-Response remove it", func(t *testing.T) {
		w := responsewriter.New(pool.NewMessage(context.Background()), testClient{}, noResponse4xx)
		w.SetRequestOptions()

		require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
		require.Equal(t, codes.NotFound, w.Message().Code())
	})

	t.Run("keeps response set earlier", func(t *testing.T) {
		w := responsewriter.New(pool.NewMessage(context.Background()), testClient{})
		require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, bytes.NewReader([]byte("missing"))))
		w.SetRequestOptions(noResponse4xx)

		require.True(t, w.Message().IsModified())
		require.Equal(t, codes.NotFound, w.Message().Code())
	})
}
