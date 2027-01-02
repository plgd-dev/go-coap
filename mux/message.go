package mux

import "github.com/plgd-dev/go-coap/v3/message/pool"

// RouteParams contains all the information related to a route
type RouteParams struct {
	Path string
	// Vars holds the values of the route variables. They come from the peer, so
	// check them before they become part of a path or a file name. A value has
	// no path segment "." or "..", but what a handler joins it with may form
	// one. A variable with its own pattern can be a single ".".
	Vars         map[string]string
	PathTemplate string
}

// Message contains message with sequence number.
type Message struct {
	*pool.Message
	RouteParams *RouteParams
}
