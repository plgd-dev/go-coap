// Package acceptloop runs the accept loop that the TCP and DTLS servers share.
package acceptloop

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connlimit"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
)

// Listener accepts connections.
type Listener interface {
	AcceptWithContext(ctx context.Context) (net.Conn, error)
}

// Limits bounds the connections Run handles.
type Limits struct {
	// MaxPendingHandshakes and HandshakeTimeout bound the handshakes of
	// connections that have one (handshake.Conn).
	MaxPendingHandshakes uint32
	HandshakeTimeout     time.Duration
	// MaxConnections bounds the connections served at once; zero means no
	// limit.
	MaxConnections uint32
}

// Config configures Run.
type Config struct {
	Limits
	// CheckAcceptError reports whether to keep accepting after an accept that
	// returned err, which may be nil.
	CheckAcceptError func(err error) bool
	// Errors receives failed handshakes and refused connections.
	Errors func(error)
	// Serve serves a connection whose handshake, if any, has completed. It
	// runs in its own goroutine and holds a connection slot until it returns.
	Serve func(net.Conn)
}

// Run accepts connections from l until ctx ends or CheckAcceptError returns
// false. While the server serves MaxConnections connections it accepts none,
// so new connections wait in the listener's backlog; one accepted just as the
// last slot was taken waits, not yet handshaken, until a slot is freed. A
// connection without a handshake takes its slot when accepted. One with a
// handshake takes a slot only once the handshake has completed, so handshakes,
// which MaxPendingHandshakes bounds, cannot use up the slots; it is closed if
// no slot is free by then. Each connection is handled in its own goroutine,
// which wg counts.
func Run(ctx context.Context, l Listener, wg *sync.WaitGroup, cfg Config) {
	pending := handshake.NewPending(cfg.MaxPendingHandshakes)
	limit := connlimit.New(cfg.MaxConnections, cfg.Errors)
	for {
		// While the server is full, accept nothing: new connections wait in
		// the listener's backlog, which bounds them, instead of being
		// accepted, handshaken and closed.
		if !limit.WaitFree(ctx) {
			return
		}
		rw, err := l.AcceptWithContext(ctx)
		if !cfg.CheckAcceptError(err) {
			return
		}
		if err != nil || rw == nil {
			continue
		}
		// The free slot seen before Accept may have been taken while Accept
		// was blocked: hold this one connection, not yet handshaken, until a
		// slot frees up.
		if !limit.WaitFree(ctx) {
			_ = rw.Close()
			return
		}
		h, ok := rw.(handshake.Conn)
		if !ok {
			// No handshake: take the slot here, so that the next WaitFree
			// sees it.
			if !limit.Acquire(rw) {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer limit.Release()
				cfg.Serve(rw)
			}()
			continue
		}
		attempt := pending.Admit(ctx, h)
		if attempt == nil {
			_ = rw.Close()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			serve(rw, attempt, limit, cfg)
		}()
	}
}

func serve(rw net.Conn, attempt *handshake.Attempt, limit *connlimit.Limiter, cfg Config) {
	if err := attempt.Run(cfg.HandshakeTimeout); err != nil {
		cfg.Errors(fmt.Errorf("%v: handshake failed: %w", rw.RemoteAddr(), err))
		return
	}
	if !limit.Acquire(rw) {
		return
	}
	defer limit.Release()
	cfg.Serve(rw)
}
