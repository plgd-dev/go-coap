// Package stoponcancel stops a server when its context is cancelled.
package stoponcancel

import "context"

// Start calls stop once ctx is cancelled, also when ctx has already been
// cancelled, and returns a function that releases the registration. If stop has
// been started, the returned function waits for it to return, so nothing that
// stop does runs after it.
func Start(ctx context.Context, stop func()) (release func()) {
	stopped := make(chan struct{})
	unregister := context.AfterFunc(ctx, func() {
		defer close(stopped)
		stop()
	})
	return func() {
		if !unregister() {
			<-stopped
		}
	}
}
