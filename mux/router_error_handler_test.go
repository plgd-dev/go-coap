package mux_test

import (
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/stretchr/testify/require"
)

// suppressingResponseWriter suppresses every response, as No-Response does.
type suppressingResponseWriter struct {
	failingResponseWriter
}

func (w *suppressingResponseWriter) SetResponse(codes.Code, message.MediaType, io.ReadSeeker, ...message.Option) error {
	return noresponse.ErrMessageNotInterested
}

// The error handler gets a failure to set the default response, but not its
// suppression by No-Response.
func TestRouterErrorHandlerSkipsSuppressedResponse(t *testing.T) {
	var reported []error
	r := mux.NewRouter()
	r.SetErrorHandler(func(err error) { reported = append(reported, err) })

	r.ServeCOAP(&suppressingResponseWriter{}, newRouterRequest("a"))
	require.Empty(t, reported)

	r.ServeCOAP(&failingResponseWriter{}, newRouterRequest("a"))
	require.Len(t, reported, 1)
	require.ErrorContains(t, reported[0], "refused")
}
