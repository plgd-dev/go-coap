// Package connctx holds the context of a connection and the values stored in
// it, without growing a chain of context.WithValue layers when a key is set
// repeatedly.
package connctx

import (
	"context"
	"maps"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

// Context owns the context of a connection. Context returns the current
// context without locking; Set publishes a new one that carries all stored
// values on top of the parent given to New.
type Context struct {
	// mu serializes Set so that concurrent calls do not lose values.
	mu sync.Mutex
	// values is the context published by the last Set; nil before the first
	// Set. Guarded by mu.
	values *valuesCtx
	cur    atomic.Pointer[context.Context]
}

// New returns a Context whose current context is parent. Values stored by Set
// are layered on top of parent, which also provides cancellation and the
// deadline.
func New(parent context.Context) *Context {
	if parent == nil {
		panic("cannot create context from nil parent")
	}
	c := &Context{}
	c.cur.Store(&parent)
	return c
}

// Context returns the current context. It returns nil for a nil Context.
func (c *Context) Context() context.Context {
	if c == nil {
		return nil
	}
	return *c.cur.Load()
}

// Set stores val under key in the context. Setting a key again replaces its
// value, so the context returned by Context is always a single layer of values
// on top of the parent given to New. Each Set copies the stored values, so the
// number of distinct keys is meant to stay small.
//
// Like context.WithValue, Set panics if key is nil or its type is not
// comparable. It also panics if key is of a comparable type but its dynamic
// value is not hashable, such as a struct holding a slice in an interface
// field.
func (c *Context) Set(key, val interface{}) {
	if key == nil {
		panic("nil key")
	}
	if !reflect.TypeOf(key).Comparable() {
		panic("key is not comparable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var parent *context.Context
	var old map[interface{}]interface{}
	if c.values == nil {
		parent = c.cur.Load()
	} else {
		parent = c.values.parent.Load()
		old = c.values.values
	}
	values := make(map[interface{}]interface{}, len(old)+1)
	maps.Copy(values, old)
	values[key] = val
	next := &valuesCtx{values: values}
	next.parent.Store(parent)
	c.values = next
	var ctx context.Context = next
	c.cur.Store(&ctx)
}

// valuesCtx is a context that carries an immutable set of values on top of a
// parent, which provides the deadline, cancellation and all other values.
type valuesCtx struct {
	// parent is set once before the valuesCtx is published.
	parent atomic.Pointer[context.Context]
	values map[interface{}]interface{}
}

func (c *valuesCtx) parentCtx() context.Context {
	return *c.parent.Load()
}

func (c *valuesCtx) Deadline() (time.Time, bool) {
	return c.parentCtx().Deadline()
}

func (c *valuesCtx) Done() <-chan struct{} {
	return c.parentCtx().Done()
}

func (c *valuesCtx) Err() error {
	return c.parentCtx().Err()
}

// Value returns the value stored by Set for key, or else the parent's value.
// A key of a non-comparable type is passed to the parent directly, like
// context.WithValue does.
func (c *valuesCtx) Value(key interface{}) interface{} {
	if key != nil && reflect.TypeOf(key).Comparable() {
		if v, ok := c.values[key]; ok {
			return v
		}
	}
	return c.parentCtx().Value(key)
}

func (c *valuesCtx) String() string {
	return contextName(c.parentCtx()) + ".WithConnValues"
}

func contextName(c context.Context) string {
	if s, ok := c.(interface{ String() string }); ok {
		return s.String()
	}
	return reflect.TypeOf(c).String()
}
