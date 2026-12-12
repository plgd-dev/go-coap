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

func TestSetResponseWithoutBodyDiscardsEarlierBody(t *testing.T) {
	response := pool.NewMessage(context.Background())
	w := responsewriter.New(response, testClient{})
	require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("secret"))))

	require.NoError(t, w.SetResponse(codes.Forbidden, message.TextPlain, nil))
	require.Equal(t, codes.Forbidden, w.Message().Code())
	require.Empty(t, w.Message().Options())
	require.Nil(t, w.Message().Body())
}
