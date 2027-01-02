package mux

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

type ResponseWriter = interface {
	SetResponse(code codes.Code, contentFormat message.MediaType, d io.ReadSeeker, opts ...message.Option) error
	Conn() Conn
	SetMessage(m *pool.Message)
	Message() *pool.Message
}

// Discarder is implemented by the ResponseWriter that the connections of this
// module pass to a Handler. Discard throws away the response set so far. When
// none was set, it tells that no separate one follows either; see
// responsewriter.ResponseWriter.Discard.
type Discarder interface {
	Discard()
}

type Handler interface {
	ServeCOAP(w ResponseWriter, r *Message)
}

// The HandlerFunc type is an adapter to allow the use of
// ordinary functions as COAP handlers.  If f is a function
// with the appropriate signature, HandlerFunc(f) is a
// Handler object that calls f.
type HandlerFunc func(w ResponseWriter, r *Message)

type ErrorFunc = func(error)

// ServeCOAP calls f(w, r).
func (f HandlerFunc) ServeCOAP(w ResponseWriter, r *Message) {
	f(w, r)
}

// Router is an COAP request multiplexer. It matches the
// path name of each incoming request against a list of
// registered patterns add calls the handler for the pattern
// with same name.
// The request path is matched exactly as message.Options.Path returns it,
// so empty segments are significant: "/a/" and "/a//b" do not match the
// patterns "/a" and "/a/b".
// A request whose variables would contain the path segment "." or ".." is not
// matched, see RouteParams.
// Router is also safe for concurrent access from multiple goroutines.
type Router struct {
	m              *sync.RWMutex
	middlewares    []MiddlewareFunc // guarded by m
	errors         ErrorFunc        // guarded by m
	defaultHandler Handler          // guarded by m
	z              map[string]Route // guarded by m
	variable       map[string]Route // routes of z with variables, guarded by m
}

type Route struct {
	h            Handler
	pattern      string
	regexMatcher *routeRegexp
}

func (route *Route) GetRouteRegexp() (string, error) {
	if route.regexMatcher.regexp == nil {
		return "", errors.New("mux: route does not have a regexp")
	}
	return route.regexMatcher.regexp.String(), nil
}

// NewRouter allocates and returns a new Router.
func NewRouter() *Router {
	router := &Router{
		errors: func(err error) {
			fmt.Println(err)
		},

		m:        new(sync.RWMutex),
		z:        make(map[string]Route),
		variable: make(map[string]Route),
	}
	router.defaultHandler = HandlerFunc(func(w ResponseWriter, req *Message) {
		if req.Type() == message.Confirmable && req.Code() >= 64 && req.Code() < 192 {
			w.Message().SetType(message.Reset)
			return
		}
		// A response that No-Response suppresses is no error: the peer asked for it.
		if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil && !errors.Is(err, noresponse.ErrMessageNotInterested) {
			router.m.RLock()
			errorHandler := router.errors
			router.m.RUnlock()
			errorHandler(fmt.Errorf("router handler: cannot set response: %w", err))
		}
	})
	return router
}

// SetErrorHandler sets a custom error handler for the default mux handler set in the constructor.
// A nil handler discards the errors.
func (r *Router) SetErrorHandler(h func(error)) {
	if h == nil {
		h = func(error) {
			// Discard the error: the caller asked for no error handler.
		}
	}
	r.m.Lock()
	defer r.m.Unlock()
	r.errors = h
}

// Does path match pattern?
func pathMatch(pattern Route, path string) bool {
	return pattern.regexMatcher.hasLiterals(path) && pattern.regexMatcher.regexp.MatchString(path)
}

// FilterPath checks the unfiltered input path or pattern against a blacklist and transforms them into valid paths
// of the same semantic meaning
func FilterPath(unfiltered string) string {
	if unfiltered == "" {
		return "/"
	}
	return unfiltered
}

// Find a handler on a handler map given a path string
// Most-specific (longest) pattern wins, and of patterns with the same length one
// without variables
func (r *Router) Match(path string, routeParams *RouteParams) (matchedRoute *Route, matchedPattern string) {
	path = FilterPath(path)
	r.m.RLock()
	matchedRoute, matchedPattern = r.matchLocked(path)
	r.m.RUnlock()
	setRouteParams(path, matchedRoute, matchedPattern, routeParams)
	return matchedRoute, matchedPattern
}

// matchLocked returns the route whose pattern matches the filtered path most
// closely. The caller holds r.m.
func (r *Router) matchLocked(path string) (matchedRoute *Route, matchedPattern string) {
	n := 0
	if route, ok := r.z[path]; ok && len(route.regexMatcher.varsN) == 0 {
		n = len(path)
		matchedRoute = &route
		matchedPattern = path
	}
	for pattern, route := range r.variable {
		if !pathMatch(route, path) {
			continue
		}
		if matchedRoute == nil || len(pattern) > n {
			n = len(pattern)
			r := route
			matchedRoute = &r
			matchedPattern = pattern
		}
	}
	// This is checked only for the selected route: a less specific one must not
	// serve the request instead.
	if matchedRoute != nil && matchedRoute.regexMatcher.hasDotSegment(path) {
		return nil, ""
	}
	return matchedRoute, matchedPattern
}

// setRouteParams fills routeParams for a matched route; it does nothing when
// no route matched.
func setRouteParams(path string, matchedRoute *Route, matchedPattern string, routeParams *RouteParams) {
	if matchedRoute == nil {
		return
	}
	routeParams.Path = path
	if routeParams.Vars == nil {
		routeParams.Vars = make(map[string]string)
	}
	routeParams.PathTemplate = matchedPattern
	matchedRoute.regexMatcher.extractRouteParams(path, routeParams)
}

// Handle adds a handler to the Router for pattern.
func (r *Router) Handle(pattern string, handler Handler) error {
	pattern = FilterPath(pattern)

	if handler == nil {
		return errors.New("nil handler")
	}

	routeRegex, err := newRouteRegexp(pattern)
	if err != nil {
		return err
	}

	r.m.Lock()
	route := Route{h: handler, pattern: pattern, regexMatcher: routeRegex}
	r.z[pattern] = route
	if len(routeRegex.varsN) > 0 {
		r.variable[pattern] = route
	}
	r.m.Unlock()
	return nil
}

// DefaultHandle set default handler to the Router
func (r *Router) DefaultHandle(handler Handler) {
	r.m.Lock()
	defer r.m.Unlock()
	r.defaultHandler = handler
}

// HandleFunc adds a handler function to the Router for pattern.
// This function will panic if the pattern parameter is invalid. If the APP provides 'user defined patterns' better
// use Handle(), which will return an error.
func (r *Router) HandleFunc(pattern string, handler func(w ResponseWriter, r *Message)) {
	if err := r.Handle(pattern, HandlerFunc(handler)); err != nil {
		panic(fmt.Errorf("cannot handle pattern(%v): %w", pattern, err))
	}
}

// DefaultHandleFunc set a default handler function to the Router.
func (r *Router) DefaultHandleFunc(handler func(w ResponseWriter, r *Message)) {
	r.DefaultHandle(HandlerFunc(handler))
}

// HandleRemove deregistrars the handler specific for pattern from the Router.
func (r *Router) HandleRemove(pattern string) error {
	pattern = FilterPath(pattern)
	r.m.Lock()
	defer r.m.Unlock()
	if _, ok := r.z[pattern]; ok {
		delete(r.z, pattern)
		delete(r.variable, pattern)
		return nil
	}
	return errors.New("pattern is not registered in")
}

// GetRoute obtains route from the pattern it has been assigned
func (r *Router) GetRoute(pattern string) *Route {
	pattern = FilterPath(pattern)
	r.m.RLock()
	defer r.m.RUnlock()
	if route, ok := r.z[pattern]; ok {
		return &route
	}
	return nil
}

func (r *Router) GetRoutes() map[string]Route {
	r.m.RLock()
	defer r.m.RUnlock()
	return maps.Clone(r.z)
}

// ServeCOAP dispatches the request to the handler whose
// pattern most closely matches the request message. If DefaultServeMux
// is used the correct thing for DS queries is done: a possible parent
// is sought.
// If no handler is found or the request path is invalid, the default handler
// is used. Middleware is applied to the selected handler.
func (r *Router) ServeCOAP(w ResponseWriter, req *Message) {
	path, err := req.Options().Path()
	validPath := err == nil || errors.Is(err, message.ErrOptionNotFound)
	path = FilterPath(path)
	// The route, the default handler and the middleware chain come from one
	// snapshot, so a request never pairs a route with a chain from another
	// configuration (e.g. a new route without the middleware added before it).
	var matchedRoute *Route
	var matchedPattern string
	r.m.RLock()
	h := r.defaultHandler
	middlewares := r.middlewares
	if validPath {
		matchedRoute, matchedPattern = r.matchLocked(path)
	}
	r.m.RUnlock()
	if matchedRoute != nil {
		setRouteParams(path, matchedRoute, matchedPattern, req.RouteParams)
		h = matchedRoute.h
	}
	if h == nil {
		return
	}

	for i := len(middlewares) - 1; i >= 0; i-- {
		h = middlewares[i].Middleware(h)
	}
	h.ServeCOAP(w, req)
}
