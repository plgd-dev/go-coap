// Package closeonce closes a server's listener once and makes every Stop wait
// for that close.
package closeonce

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// Closer runs a close function once. The zero value is ready to use.
type Closer struct {
	once sync.Once
	mu   sync.Mutex
	err  error
	// calls counts the calls of Close, so a test can see callers that wait.
	calls atomic.Int32
}

// Close calls closeFn on the first call only. Every call, also a concurrent
// one, returns only once closeFn has returned, and exactly one call returns
// its error. closeFn must not call Close of the same Closer: it would wait for
// itself.
func (c *Closer) Close(closeFn func() error) error {
	c.calls.Add(1)
	c.once.Do(func() {
		err := closeFn()
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.err
	c.err = nil
	return err
}

// StopListener closes, through c, the listener that take returns, if any, and
// reports an error of that close to errs. Every call returns only once the
// first close has finished.
func StopListener[L io.Closer](c *Closer, take func() L, errs func(error)) {
	err := c.Close(func() error {
		l := take()
		if any(l) == nil {
			return nil
		}
		return l.Close()
	})
	if err != nil {
		errs(fmt.Errorf("cannot close listener: %w", err))
	}
}
