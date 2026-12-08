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
// false. A connection is closed at once if the server serves MaxConnections
// connections already. Otherwise its handshake, if it has one, runs, and the
// connection is served if a slot is still free when the handshake completes:
// only connections that completed their handshake take a slot, so handshakes,
// which MaxPendingHandshakes bounds, cannot use up the slots. Each connection
// is handled in its own goroutine, which wg counts.
func Run(ctx context.Context, l Listener, wg *sync.WaitGroup, cfg Config) {
	pending := handshake.NewPending(cfg.MaxPendingHandshakes)
	limit := connlimit.New(cfg.MaxConnections, cfg.Errors)
	for {
		rw, err := l.AcceptWithContext(ctx)
		if !cfg.CheckAcceptError(err) {
			return
		}
		if err != nil || rw == nil {
			continue
		}
		// Refuse before the handshake when the server is full anyway.
		if !limit.Admit(rw) {
			continue
		}
		var attempt *handshake.Attempt
		if h, ok := rw.(handshake.Conn); ok {
			attempt = pending.Admit(ctx, h)
			if attempt == nil {
				_ = rw.Close()
				return
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			serve(rw, attempt, limit, cfg)
		}()
	}
}

func serve(rw net.Conn, attempt *handshake.Attempt, limit *connlimit.Limiter, cfg Config) {
	if attempt != nil {
		if err := attempt.Run(cfg.HandshakeTimeout); err != nil {
			cfg.Errors(fmt.Errorf("%v: handshake failed: %w", rw.RemoteAddr(), err))
			return
		}
	}
	if !limit.Acquire(rw) {
		return
	}
	defer limit.Release()
	cfg.Serve(rw)
}
