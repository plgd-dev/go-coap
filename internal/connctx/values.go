// Package connctx stores values in a connection context without growing its
// chain of context.WithValue layers when a key is set repeatedly.
package connctx

import (
	"context"
	"sync"
	"sync/atomic"
)

// Values tracks the values stored in a connection context. The zero value is
// ready to use.
type Values struct {
	mu sync.Mutex
	// parent is the context held before the first Set; it is held the same
	// way as the connection context it extends.
	parent atomic.Pointer[context.Context]
	values map[interface{}]interface{}
}

// Set stores val under key in the context held by ctx. Setting a key again
// replaces its value, so the context chain is bounded by the number of distinct
// keys. The context held by ctx before the first Set is used as the parent of
// all values and must not be replaced by other means afterwards.
func (v *Values) Set(ctx *atomic.Pointer[context.Context], key, val interface{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	parent := v.parent.Load()
	if parent == nil {
		parent = ctx.Load()
		v.parent.Store(parent)
	}
	c := context.WithValue(*parent, key, val)
	for k, kv := range v.values {
		if k != key {
			c = context.WithValue(c, k, kv)
		}
	}
	if v.values == nil {
		v.values = make(map[interface{}]interface{})
	}
	v.values[key] = val
	ctx.Store(&c)
}
