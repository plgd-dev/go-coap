package handlerlimit_test

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/handlerlimit"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type testClient struct{}

func (testClient) ReleaseMessage(*pool.Message) {}

func TestWrap(t *testing.T) {
	noResponse := message.Option{ID: message.NoResponse, Value: []byte{16}}
	for name, test := range map[string]struct {
		code    codes.Code
		reached bool
		options []message.Option
		want    codes.Code
	}{
		"handled":                {code: codes.GET, want: codes.Content},
		"request":                {code: codes.GET, reached: true, want: codes.ServiceUnavailable},
		"suppressed response":    {code: codes.GET, reached: true, options: []message.Option{noResponse}},
		"response to no request": {code: codes.Content, reached: true},
	} {
		t.Run(name, func(t *testing.T) {
			var reported []error
			handler := handlerlimit.Wrap(func(w *responsewriter.ResponseWriter[testClient], _ *pool.Message) {
				require.False(t, test.reached, "the handler was called")
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			}, func() bool { return test.reached }, func(err error) { reported = append(reported, err) })
			w := responsewriter.New(pool.NewMessage(context.Background()), testClient{}, test.options...)
			r := pool.NewMessage(context.Background())
			r.SetCode(test.code)
			handler(w, r)
			require.Equal(t, test.want, w.Message().Code())
			if !test.reached {
				require.Empty(t, reported)
				return
			}
			require.Len(t, reported, 1)
			require.ErrorIs(t, reported[0], handlerlimit.ErrTooManyHandlers)
		})
	}
	require.Nil(t, handlerlimit.Wrap[testClient](nil, nil, nil))
}
