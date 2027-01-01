// Package connctx holds the context of a connection and the values stored in
// it, without growing a chain of context.WithValue layers when a key is set
// repeatedly.
package connctx

import (
	"context"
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

// New returns a Context whose current context is parent without its message
// values (see WithoutMessageValues). Values stored by Set are layered on top of
// it; parent still provides cancellation and the deadline.
func New(parent context.Context) *Context {
	if parent == nil {
		panic("cannot create context from nil parent")
	}
	parent = WithoutMessageValues(parent)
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
// comparable. Unlike context.WithValue, it also panics if the dynamic value of
// key cannot be compared, such as a struct holding a slice in an interface
// field: once stored, such a key would make every later lookup of a key of
// its type panic.
func (c *Context) Set(key, val interface{}) {
	if key == nil {
		panic("nil key")
	}
	if !reflect.TypeOf(key).Comparable() || !canCompare(key) {
		panic("key is not comparable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var parent *context.Context
	var old []keyValue
	if c.values == nil {
		parent = c.cur.Load()
	} else {
		parent = c.values.parent.Load()
		old = c.values.values
	}
	values := make([]keyValue, 0, len(old)+1)
	for _, kv := range old {
		if kv.key != key {
			values = append(values, kv)
		}
	}
	values = append(values, keyValue{key: key, val: val})
	next := &valuesCtx{values: values}
	next.parent.Store(parent)
	c.values = next
	var ctx context.Context = next
	c.cur.Store(&ctx)
}

// canCompare reports whether key can be compared with ==: a key of a
// comparable type can still hold a value that cannot be compared in an
// interface field, and hashing it, as comparing it, panics.
func canCompare(key interface{}) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	_ = map[interface{}]struct{}{key: {}}
	return true
}

type keyValue struct {
	key, val interface{}
}

// valuesCtx is a context that carries an immutable set of values on top of a
// parent, which provides the deadline, cancellation and all other values.
type valuesCtx struct {
	// parent is set once before the valuesCtx is published.
	parent atomic.Pointer[context.Context]
	// values are never changed after the valuesCtx is published.
	values []keyValue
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
// Keys are compared with ==, as context.WithValue compares them, so a key of
// a type that no stored key has is passed to the parent without being hashed
// or compared.
func (c *valuesCtx) Value(key interface{}) interface{} {
	for _, kv := range c.values {
		if kv.key == key {
			return kv.val
		}
	}
	return c.parentCtx().Value(key)
}

func (c *valuesCtx) String() string {
	return contextName(c.parentCtx()) + ".WithConnValues"
}

// MessageKey marks a context key whose value belongs to one message or
// exchange, such as the OSCORE identity of a request. The type of every such key
// embeds it.
type MessageKey struct{}

func (MessageKey) messageKey() {
	// The method only identifies the key (see withoutMessageValues.Value).
}

// WithoutMessageValues returns ctx without the values whose keys embed
// MessageKey. A connection may be created with the context of a message, e.g.
// when a handler dials with that of its request. The contexts of the messages of
// the connection descend from the one of the connection, so they would take
// what is known of the other message for their own. It returns nil for nil.
func WithoutMessageValues(ctx context.Context) context.Context {
	switch ctx.(type) {
	case nil, *valuesCtx, *withoutMessageValues:
		// New has already hidden the message values below a valuesCtx.
		return ctx
	}
	c := &withoutMessageValues{}
	c.parent.Store(&ctx)
	return c
}

// withoutMessageValues is a valuesCtx without values of its own that hides the
// message values of its parent.
type withoutMessageValues struct{ valuesCtx }

func (c *withoutMessageValues) Value(key any) any {
	if _, ok := key.(interface{ messageKey() }); ok {
		return nil
	}
	return c.valuesCtx.Value(key)
}

func (c *withoutMessageValues) String() string {
	return contextName(c.parentCtx())
}

func contextName(c context.Context) string {
	if s, ok := c.(interface{ String() string }); ok {
		return s.String()
	}
	return reflect.TypeOf(c).String()
}
