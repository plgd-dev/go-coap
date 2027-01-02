package server

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/stopwait"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
)

// request is the CSM that a client has to send first, and an empty GET.
var request = []byte{0x00, 0xe1, 0x00, 0x01}

func newStopServer() stopwait.Server {
	s := New()
	var reported atomic.Int32
	s.cfg.Errors = func(error) { reported.Add(1) }
	return stopwait.Server{
		ContextErr:   s.ctx.Err,
		Serve:        func(l *stopwait.SlowCloseListener) error { return s.Serve(l) },
		Served:       s.core.Served,
		Cancel:       s.cancel,
		Stop:         s.Stop,
		Reported:     reported.Load,
		SetOnNewConn: func(f func()) { s.cfg.OnNewConn = func(*client.Conn) { f() } },
		SetHandler: func(f func()) {
			s.cfg.Handler = func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) { f() }
		},
		Request: request,
	}
}

func TestServerStopWaitsForListenerClose(t *testing.T) {
	stopwait.TestStopWaitsForListenerClose(t, newStopServer())
}

func TestServerStopCancelsBeforeClose(t *testing.T) {
	stopwait.TestStopCancelsBeforeClose(t, newStopServer())
}

func TestServerStopFromCallback(t *testing.T) {
	stopwait.TestStopFromCallback(t, newStopServer)
}

func TestServerCloseErrorPrefix(t *testing.T) {
	stopwait.TestCloseErrorPrefix(t, "tcp", request, func(rw net.Conn, report func(error)) {
		s := New()
		s.reportCloseError = report
		s.serveConnection(connections.New(), rw)
	})
}
