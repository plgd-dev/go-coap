package mux_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/stretchr/testify/require"
)

// failingResponseWriter refuses every response, so the default handler
// reports an error.
type failingResponseWriter struct {
	msg *pool.Message
}

func (w *failingResponseWriter) SetResponse(codes.Code, message.MediaType, io.ReadSeeker, ...message.Option) error {
	return errors.New("refused")
}
func (w *failingResponseWriter) Conn() mux.Conn             { return nil }
func (w *failingResponseWriter) SetMessage(m *pool.Message) { w.msg = m }
func (w *failingResponseWriter) Message() *pool.Message     { return w.msg }

func newRouterRequest(t *testing.T, path string) *mux.Message {
	t.Helper()
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.GET)
	msg.SetType(message.NonConfirmable)
	require.NoError(t, msg.SetPath(path))
	return &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)}
}

// Use and SetErrorHandler may be called while the router serves requests.
// Run with -race.
func TestRouterConfigurationWhileServing(t *testing.T) {
	r := mux.NewRouter()
	var routed atomic.Int64
	r.HandleFunc("/a", func(mux.ResponseWriter, *mux.Message) { routed.Add(1) })

	const n = 200
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range n {
			r.Use(func(next mux.Handler) mux.Handler { return next })
		}
	}()
	go func() {
		defer wg.Done()
		for range n {
			r.SetErrorHandler(func(error) {})
		}
	}()
	go func() {
		defer wg.Done()
		for range n {
			r.ServeCOAP(nil, newRouterRequest(t, "/a"))
			w := &failingResponseWriter{msg: pool.NewMessage(context.Background())}
			r.ServeCOAP(w, newRouterRequest(t, "/missing"))
		}
	}()
	wg.Wait()
	require.Equal(t, int64(n), routed.Load())
}

// A middleware added by Use applies to requests dispatched after it.
func TestRouterUseAppliesToLaterRequests(t *testing.T) {
	r := mux.NewRouter()
	var calls []string
	r.HandleFunc("/a", func(mux.ResponseWriter, *mux.Message) { calls = append(calls, "handler") })
	r.ServeCOAP(nil, newRouterRequest(t, "/a"))
	r.Use(func(next mux.Handler) mux.Handler {
		return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
			calls = append(calls, "middleware")
			next.ServeCOAP(w, req)
		})
	})
	r.ServeCOAP(nil, newRouterRequest(t, "/a"))
	require.Equal(t, []string{"handler", "middleware", "handler"}, calls)
}
