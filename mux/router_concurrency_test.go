package mux_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/stretchr/testify/require"
)

const (
	handlerCall    = "handler"
	middlewareCall = "middleware"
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

func newRouterRequest(path string) *mux.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.GET)
	msg.SetType(message.NonConfirmable)
	msg.AddOptionBytes(message.URIPath, []byte(path))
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
			r.ServeCOAP(nil, newRouterRequest("a"))
			w := &failingResponseWriter{msg: pool.NewMessage(context.Background())}
			r.ServeCOAP(w, newRouterRequest("missing"))
		}
	}()
	wg.Wait()
	require.Equal(t, int64(n), routed.Load())
}

// A middleware added by Use applies to requests dispatched after it.
func TestRouterUseAppliesToLaterRequests(t *testing.T) {
	r := mux.NewRouter()
	var calls []string
	r.HandleFunc("/a", func(mux.ResponseWriter, *mux.Message) { calls = append(calls, handlerCall) })
	r.ServeCOAP(nil, newRouterRequest("a"))
	r.Use(func(next mux.Handler) mux.Handler {
		return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
			calls = append(calls, middlewareCall)
			next.ServeCOAP(w, req)
		})
	})
	r.ServeCOAP(nil, newRouterRequest("a"))
	require.Equal(t, []string{handlerCall, middlewareCall, handlerCall}, calls)
}

// Handlers, middleware and the error handler may configure the router while
// a request is dispatched: no lock is held while they run, and a middleware
// added during a request applies from the next request on.
func TestRouterReconfigureDuringDispatch(t *testing.T) {
	r := mux.NewRouter()
	var calls []string
	added := false
	r.HandleFunc("/a", func(mux.ResponseWriter, *mux.Message) {
		calls = append(calls, handlerCall)
		if added {
			return
		}
		added = true
		r.Use(func(next mux.Handler) mux.Handler {
			return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
				calls = append(calls, middlewareCall)
				next.ServeCOAP(w, req)
			})
		})
		r.HandleFunc("/b", func(mux.ResponseWriter, *mux.Message) {})
		r.DefaultHandleFunc(func(mux.ResponseWriter, *mux.Message) {})
		r.SetErrorHandler(nil)
	})
	r.SetErrorHandler(func(error) {
		r.SetErrorHandler(func(error) {})
		r.Use(func(next mux.Handler) mux.Handler { return next })
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeCOAP(nil, newRouterRequest("a"))
		r.ServeCOAP(nil, newRouterRequest("a"))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "reconfiguring the router from a handler deadlocked")
	}
	require.Equal(t, []string{handlerCall, middlewareCall, handlerCall}, calls)
}

// The default handler's error path may reconfigure the router, and a nil
// error handler discards the error.
func TestRouterErrorHandlerMayReconfigure(t *testing.T) {
	r := mux.NewRouter()
	var reported atomic.Int64
	r.SetErrorHandler(func(error) {
		reported.Add(1)
		r.SetErrorHandler(nil)
		r.Use(func(next mux.Handler) mux.Handler { return next })
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			w := &failingResponseWriter{msg: pool.NewMessage(context.Background())}
			r.ServeCOAP(w, newRouterRequest("missing"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "reconfiguring the router from the error handler deadlocked")
	}
	require.Equal(t, int64(1), reported.Load())
}
