package mux

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func newTestRouter(patterns ...string) *Router {
	r := NewRouter()
	for _, pattern := range patterns {
		r.HandleFunc(pattern, func(ResponseWriter, *Message) {})
	}
	return r
}

// The number of regexps that a request runs must not grow with the number of
// routes: only the route that has the text of the path runs its regexp.
func TestRouterMatchRunsNoRegexpOfOtherRoutes(t *testing.T) {
	const routes = 100
	long := strings.Repeat("x", 255)
	var all strings.Builder
	for i := range routes {
		fmt.Fprintf(&all, "/res%03d", i)
	}
	for _, test := range []struct {
		format string
		path   string
		want   string
	}{
		{format: "/dev/%03d", path: "/dev/002", want: "/dev/002"},
		{format: "/dev/%03d", path: "/dev/" + long},
		{format: "/{device}/res%03d", path: "/" + long + "/res002", want: "/{device}/res002"},
		{format: "/res%03d/{device}", path: "/res002/" + long, want: "/res002/{device}"},
		{format: "/{device}/res%03d/{item}", path: "/a/res002/" + long, want: "/{device}/res002/{item}"},
		{format: "/{device}/res%03d", path: "/" + long + "/other"},
		{format: "/res%03d/{rest:.+}", path: "/res002" + all.String() + "/", want: "/res002/{rest:.+}"},
		{format: "/{rest:.+}/res%03d", path: all.String() + "/res002", want: "/{rest:.+}/res002"},
	} {
		t.Run(test.format+"/"+test.want, func(t *testing.T) {
			patterns := make([]string, 0, routes)
			for i := range routes {
				patterns = append(patterns, fmt.Sprintf(test.format, i))
			}
			r := newTestRouter(patterns...)
			for pattern, route := range r.GetRoutes() {
				if pattern == test.want {
					continue
				}
				// Running the regexp panics, and so does any use of a route
				// without variables, which is found by its path.
				if len(route.regexMatcher.varsN) == 0 {
					r.z[pattern] = Route{}
				}
				route.regexMatcher.regexp = nil
			}
			var pattern string
			require.NotPanics(t, func() { _, pattern = r.Match(test.path, new(RouteParams)) })
			require.Equal(t, test.want, pattern)
		})
	}
}

// Two patterns with the same length.
const (
	literalPattern  = "/abc"
	variablePattern = "/{b}"
)

func TestRouterMatchPrefersLongestThenLiteralPattern(t *testing.T) {
	for _, test := range []struct {
		name     string
		patterns []string
		path     string
		want     string
	}{
		{name: "same length", patterns: []string{variablePattern, literalPattern}, path: literalPattern, want: literalPattern},
		{name: "longer variable", patterns: []string{"/{long}", literalPattern}, path: literalPattern, want: "/{long}"},
		{name: "longer literal", patterns: []string{variablePattern, literalPattern + "d"}, path: literalPattern + "d", want: literalPattern + "d"},
		{name: "pattern as path", patterns: []string{variablePattern}, path: variablePattern, want: variablePattern},
		{name: "pattern as path that it does not match", patterns: []string{"/{b:[0-9]+}"}, path: "/{b:[0-9]+}"},
		{name: "overlapping text around a variable", patterns: []string{"/a{b}a"}, path: "/a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, pattern := newTestRouter(test.patterns...).Match(test.path, new(RouteParams))
			require.Equal(t, test.want, pattern)
		})
	}
}

func TestRouterMatchAfterHandleRemove(t *testing.T) {
	r := newTestRouter(variablePattern, literalPattern)
	for _, want := range []string{literalPattern, variablePattern, ""} {
		_, pattern := r.Match(literalPattern, new(RouteParams))
		require.Equal(t, want, pattern)
		if want != "" {
			require.NoError(t, r.HandleRemove(want))
		}
	}
}
