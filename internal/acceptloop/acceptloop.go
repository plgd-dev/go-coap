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
	coapNet "github.com/plgd-dev/go-coap/v3/net"
)

// Listener accepts connections.
type Listener interface {
	AcceptWithContext(ctx context.Context) (net.Conn, error)
}

// closeNotifier is a Listener that reports when it has been closed, as the
// coapNet listeners do. Run, which does not call Accept while the server is
// full, learns from it that the listener was closed in the meantime.
type closeNotifier interface {
	Done() <-chan struct{}
}

// untilClosed returns a context that also ends when l is closed, if l reports
// it, and a function that releases it.
func untilClosed(ctx context.Context, l Listener) (context.Context, context.CancelFunc) {
	n, ok := l.(closeNotifier)
	if !ok {
		return ctx, func() {
			// Nothing to release: ctx is returned as it is.
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-n.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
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
	// MaxConnectionsPerHost bounds the connections of one remote host served at
	// once; zero means no limit.
	MaxConnectionsPerHost uint32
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
// no slot is free by then. A connection of a remote host that is served
// MaxConnectionsPerHost connections is closed once accepted, before its
// handshake or, if the last slot of the host was taken meanwhile, after it:
// waiting for a slot of its host, it would hold up the other hosts. Each
// connection is handled in its own goroutine, which wg counts. If l has a Done
// method, as the coapNet listeners do, Run also returns when l is closed while
// it waits for a free slot; otherwise it notices the closure only once a slot
// is freed and Accept fails.
func Run(ctx context.Context, l Listener, wg *sync.WaitGroup, cfg Config) {
	// Waiting for a free slot ends when the listener is closed too, since no
	// Accept is pending to report it.
	waitCtx, stopWaiting := untilClosed(ctx, l)
	defer stopWaiting()
	state := &loop{
		wg:      wg,
		cfg:     cfg,
		pending: handshake.NewPending(cfg.MaxPendingHandshakes),
		hosts:   connlimit.NewHosts(cfg.MaxConnectionsPerHost, cfg.Errors),
		limit:   connlimit.New(cfg.MaxConnections, cfg.Errors),
	}
	for {
		// While the server is full, accept nothing: new connections wait in
		// the listener's backlog, which bounds them, instead of being
		// accepted, handshaken and closed.
		if !state.limit.WaitFree(waitCtx) {
			state.waitEnded(ctx)
			return
		}
		rw, err := l.AcceptWithContext(ctx)
		if !cfg.CheckAcceptError(err) {
			return
		}
		if err != nil || rw == nil {
			continue
		}
		if !state.start(ctx, waitCtx, rw) {
			return
		}
	}
}

// loop is the state of Run.
type loop struct {
	wg      *sync.WaitGroup
	cfg     Config
	pending *handshake.Pending
	hosts   *connlimit.Hosts
	limit   *connlimit.Limiter
}

// waitEnded handles the end of a wait for a free slot. If ctx has not ended,
// the listener was closed during the wait, which no Accept reported: it is
// reported to CheckAcceptError as Accept would have, so that the server stops
// and cancels the pending handshakes before it waits for them.
func (l *loop) waitEnded(ctx context.Context) {
	if ctx.Err() == nil {
		l.cfg.CheckAcceptError(coapNet.ErrListenerIsClosed)
	}
}

// start starts handling an accepted connection and reports whether to keep
// accepting. Its handshake, if any, is bound to ctx; waitCtx bounds the wait
// for a free slot.
func (l *loop) start(ctx, waitCtx context.Context, rw net.Conn) bool {
	// Refused before the wait below, which would keep it open while the server
	// is full, and before it is admitted to the handshakes, where it could
	// evict the pending one of another host.
	host := l.hosts.RemoteHost(rw)
	if !l.hosts.Admit(rw, host) {
		return true
	}
	// The free slot seen before Accept may have been taken while Accept was
	// blocked: hold this one connection, not yet handshaken, until a slot
	// frees up.
	if !l.limit.WaitFree(waitCtx) {
		_ = rw.Close()
		l.waitEnded(ctx)
		return false
	}
	h, ok := rw.(handshake.Conn)
	if !ok {
		// No handshake: take the slot here, so that the next WaitFree sees it.
		if release := l.acquire(rw, host); release != nil {
			l.wg.Add(1)
			go func() {
				defer l.wg.Done()
				defer release()
				l.cfg.Serve(rw)
			}()
		}
		return true
	}
	// The wait can be long, and the host may have reached its limit meanwhile:
	// checked again, which avoids a handshake that would be thrown away and
	// could evict a pending one of another host.
	if !l.hosts.Admit(rw, host) {
		return true
	}
	attempt := l.pending.Admit(ctx, h)
	if attempt == nil {
		_ = rw.Close()
		return false
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.serve(rw, host, attempt)
	}()
	return true
}

func (l *loop) serve(rw net.Conn, host string, attempt *handshake.Attempt) {
	if err := attempt.Run(l.cfg.HandshakeTimeout); err != nil {
		l.cfg.Errors(fmt.Errorf("%v: handshake failed: %w", rw.RemoteAddr(), err))
		return
	}
	release := l.acquire(rw, host)
	if release == nil {
		return
	}
	defer release()
	l.cfg.Serve(rw)
}

// acquire takes a slot of the server and one of host, the remote host of rw, and
// returns the function that frees both. If one of them is not free, it closes
// rw, reports the refusal and returns nil.
func (l *loop) acquire(rw net.Conn, host string) (release func()) {
	return l.hosts.Acquire(rw, host, l.limit)
}
