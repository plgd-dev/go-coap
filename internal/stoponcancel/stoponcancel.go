// Package stoponcancel stops a server when its context is cancelled.
package stoponcancel

import (
	"context"
	"sync"
)

// Start calls stop once ctx is cancelled, also when ctx has already been
// cancelled, and returns a function that releases the registration. If stop has
// been started, the returned function waits for it to return, so nothing that
// stop does runs after it. The returned function may be called more than once,
// but not from stop.
//
// A server passes its own context, which its Stop cancels: a Stop that is not
// caused by the cancellation then makes Start run stop once more, which is
// harmless as Stop is idempotent.
func Start(ctx context.Context, stop func()) (release func()) {
	stopped := make(chan struct{})
	unregister := context.AfterFunc(ctx, func() {
		defer close(stopped)
		stop()
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			if !unregister() {
				<-stopped
			}
		})
	}
}
