package mux_test

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/stretchr/testify/require"
)

func TestRouterDispatchMiddlewareForInvalidPaths(t *testing.T) {
	const defaultHandler = "default"
	tests := []struct {
		name        string
		path        [][]byte
		wantHandler string
	}{
		{name: "slash in segment", path: [][]byte{[]byte("route/child")}, wantHandler: defaultHandler},
		{name: "invalid UTF-8", path: [][]byte{{0xff, 0xfe}}, wantHandler: defaultHandler},
		{name: "valid matching route", path: [][]byte{[]byte("route"), []byte("child")}, wantHandler: "route"},
		{name: "valid missing route", path: [][]byte{[]byte("unknown")}, wantHandler: defaultHandler},
		{name: "empty path", wantHandler: "root"},
		{name: "single empty segment", path: [][]byte{{}}, wantHandler: "root"},
		{name: "trailing empty segment", path: [][]byte{[]byte("route"), []byte("child"), {}}, wantHandler: defaultHandler},
		{name: "repeated empty segment", path: [][]byte{[]byte("route"), {}, []byte("child")}, wantHandler: defaultHandler},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := mux.NewRouter()
			var calls []string
			r.DefaultHandleFunc(func(mux.ResponseWriter, *mux.Message) { calls = append(calls, defaultHandler) })
			r.HandleFunc("/route/child", func(mux.ResponseWriter, *mux.Message) { calls = append(calls, "route") })
			r.HandleFunc("/", func(mux.ResponseWriter, *mux.Message) { calls = append(calls, "root") })
			for _, name := range []string{"first", "second"} {
				r.Use(func(next mux.Handler) mux.Handler {
					return mux.HandlerFunc(func(w mux.ResponseWriter, req *mux.Message) {
						calls = append(calls, name+" before")
						next.ServeCOAP(w, req)
						calls = append(calls, name+" after")
					})
				})
			}
			msg := pool.NewMessage(context.Background())
			for _, segment := range tt.path {
				msg.AddOptionBytes(message.URIPath, segment)
			}
			req := &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)}
			r.ServeCOAP(nil, req)
			require.Equal(t, []string{
				"first before", "second before", tt.wantHandler, "second after", "first after",
			}, calls)
			if tt.wantHandler == defaultHandler {
				require.Empty(t, req.RouteParams.PathTemplate)
			}
		})
	}
}

func TestRouterDoesNotMatchDotPathSegments(t *testing.T) {
	for _, segment := range []string{".", ".."} {
		t.Run(segment, func(t *testing.T) {
			r := mux.NewRouter()
			var matched, defaulted bool
			r.DefaultHandleFunc(func(mux.ResponseWriter, *mux.Message) { defaulted = true })
			r.HandleFunc("/fw/{model}/{file}", func(mux.ResponseWriter, *mux.Message) {
				matched = true
			})

			msg := pool.NewMessage(context.Background())
			msg.AddOptionBytes(message.URIPath, []byte("fw"))
			msg.AddOptionBytes(message.URIPath, []byte(segment))
			msg.AddOptionBytes(message.URIPath, []byte("psk"))
			r.ServeCOAP(nil, &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)})
			require.False(t, matched)
			require.True(t, defaulted)
		})
	}
}

// TestRouterVariablesHoldNoDotSegment checks that a variable of a part of a
// segment gets neither "." nor ".." as a path segment, and that the request
// then goes to the default handler instead of a less specific route.
func TestRouterVariablesHoldNoDotSegment(t *testing.T) {
	const (
		fallback = "/{rest:.*}"
		device   = "/dev-{id}/{resource}"
	)
	tests := []struct {
		pattern string
		path    string
		vars    map[string]string // nil when the route must not match
	}{
		{pattern: device, path: "/dev-../keys"},
		{pattern: device, path: "/dev-./keys"},
		{pattern: "/dev-{id:.*}", path: "/dev-.."},
		{pattern: "/{name}.d/{file}", path: "/...d/keys"},
		{pattern: "/static{rest:.*}", path: "/static../a/b"},
		{pattern: "/static{rest:.*}", path: "/static./a/b"},
		{pattern: "/{first:.*}-end", path: "/a/..-end"},
		{pattern: "/{x}{y}-end", path: "/..-end"},

		{pattern: device, path: "/dev-1.2/..keys", vars: map[string]string{"id": "1.2", "resource": "..keys"}},
		{pattern: device, path: "/dev-.../k", vars: map[string]string{"id": "...", "resource": "k"}},
		{pattern: "/{a:[0-9]+}{sep:[.-]}{b:[0-9]+}", path: "/1.2", vars: map[string]string{"a": "1", "sep": ".", "b": "2"}},
		{pattern: "/{a:[0-9]+}{sep:[.-]}{b:[0-9]+}", path: "/1-2", vars: map[string]string{"a": "1", "sep": "-", "b": "2"}},
		{pattern: "/fixed../{file}", path: "/fixed../a", vars: map[string]string{"file": "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+" "+tt.path, func(t *testing.T) {
			r := mux.NewRouter()
			var handler string
			r.DefaultHandleFunc(func(mux.ResponseWriter, *mux.Message) { handler = "default" })
			r.HandleFunc(tt.pattern, func(mux.ResponseWriter, *mux.Message) { handler = tt.pattern })
			r.HandleFunc(fallback, func(mux.ResponseWriter, *mux.Message) { handler = fallback })
			wantHandler, wantPattern := tt.pattern, tt.pattern
			if tt.vars == nil {
				wantHandler, wantPattern = "default", ""
			}

			var params mux.RouteParams
			route, pattern := r.Match(tt.path, &params)
			require.Equal(t, tt.vars != nil, route != nil)
			require.Equal(t, wantPattern, pattern)
			require.Equal(t, tt.vars, params.Vars)

			msg := pool.NewMessage(context.Background())
			msg.MustSetPath(tt.path)
			req := &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)}
			r.ServeCOAP(nil, req)
			require.Equal(t, wantHandler, handler)
			require.Equal(t, tt.vars, req.RouteParams.Vars)
		})
	}
}

func TestRouterInvalidPathMiddlewareCanReject(t *testing.T) {
	r := mux.NewRouter()
	r.DefaultHandleFunc(func(mux.ResponseWriter, *mux.Message) { t.Error("default handler should not run") })
	var called bool
	r.Use(func(mux.Handler) mux.Handler {
		return mux.HandlerFunc(func(mux.ResponseWriter, *mux.Message) { called = true })
	})
	msg := pool.NewMessage(context.Background())
	msg.AddOptionBytes(message.URIPath, []byte("invalid/path"))
	r.ServeCOAP(nil, &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)})
	require.True(t, called)
}

func TestRouterInvalidPathWithNilDefaultHandler(t *testing.T) {
	r := mux.NewRouter()
	r.DefaultHandle(nil)
	msg := pool.NewMessage(context.Background())
	msg.AddOptionBytes(message.URIPath, []byte("invalid/path"))
	require.NotPanics(t, func() {
		r.ServeCOAP(nil, &mux.Message{Message: msg, RouteParams: new(mux.RouteParams)})
	})
}
