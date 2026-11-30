package writecontext_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	tcpClient "github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/require"
)

const tcpTransport = "tcp"

type startedConn struct {
	net.Conn
	started chan struct{}
}

type startedDTLSConn struct {
	*startedConn
}

func (c *startedDTLSConn) ConnectionState() (dtls.State, bool) { return dtls.State{}, true }

type expiredContext struct {
	context.Context
	deadline time.Time
}

func (c expiredContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *startedConn) Write(data []byte) (int, error) {
	close(c.started)
	return c.Conn.Write(data)
}

func TestTransportWriteExpiredCustomContext(t *testing.T) {
	for _, transport := range []string{tcpTransport, "udp"} {
		t.Run(transport, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := expiredContext{Context: parent, deadline: time.Now().Add(-time.Second)}
			var write func() error
			switch transport {
			case tcpTransport:
				raw, peer := net.Pipe()
				defer peer.Close()
				conn := coapNet.NewConn(raw)
				defer conn.Close()
				write = func() error { return conn.WriteWithContext(ctx, []byte("frame")) }
			case "udp":
				conn, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
				require.NoError(t, err)
				defer conn.Close()
				addr := conn.LocalAddr().(*net.UDPAddr)
				write = func() error { return conn.WriteWithContext(ctx, addr, []byte("frame")) }
			}
			result := make(chan error, 1)
			go func() { result <- write() }()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(time.Second):
				t.Fatal("write blocked waiting for the context to cancel")
			}
		})
	}
}

func TestStreamSessionWriteCauses(t *testing.T) {
	const (
		dtlsTransport   = "dtls"
		requestCancel   = "request cancel"
		requestDeadline = "request deadline"
		inheritedClose  = "session close inherited by request"
		serverTimeout   = "server timeout"
		sessionClose    = "session close"
	)
	for _, transport := range []string{tcpTransport, dtlsTransport} {
		for _, cause := range []string{requestDeadline, serverTimeout, requestCancel, sessionClose, inheritedClose} {
			t.Run(transport+"/"+cause, func(t *testing.T) {
				raw, peer := net.Pipe()
				defer peer.Close()
				started := make(chan struct{})
				startedTransport := &startedConn{Conn: raw, started: started}
				var transportConn net.Conn = startedTransport
				if transport == dtlsTransport {
					transportConn = &startedDTLSConn{startedConn: startedTransport}
				}
				conn := coapNet.NewConn(transportConn)
				defer conn.Close()
				var write func(*pool.Message) error
				var closeSession func() error
				var sessionCtx context.Context
				switch transport {
				case tcpTransport:
					session := tcpClient.NewSession(context.Background(), conn, 1024, nil, true, false, nil, nil, 1024, pool.New(0, 0))
					write, closeSession = session.WriteMessage, session.Close
					sessionCtx = session.Context()
				case dtlsTransport:
					session := dtlsServer.NewSession(context.Background(), conn, 1024, 1024, false)
					write, closeSession = session.WriteMessage, session.Close
					sessionCtx = session.Context()
				}
				defer func() { require.NoError(t, closeSession()) }()
				parent := context.Background()
				if cause == inheritedClose {
					parent = sessionCtx
				}
				reqCtx, cancelReq := context.WithCancel(parent)
				defer cancelReq()
				if cause == requestDeadline {
					var cancel context.CancelFunc
					reqCtx, cancel = context.WithTimeout(reqCtx, 200*time.Millisecond)
					defer cancel()
				}
				if cause == serverTimeout {
					var cancel func()
					reqCtx, cancel = writecontext.New(reqCtx, context.Background(), 200*time.Millisecond)
					defer cancel()
				}
				req := pool.NewMessage(reqCtx)
				req.SetCode(codes.GET)
				if transport == dtlsTransport {
					req.SetType(message.Confirmable)
					req.SetMessageID(42)
				}
				done := make(chan error, 1)
				go func() { done <- write(req) }()
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("write did not start")
				}
				switch cause {
				case requestCancel:
					cancelReq()
				case sessionClose, inheritedClose:
					require.NoError(t, closeSession())
				}
				select {
				case err := <-done:
					switch cause {
					case requestDeadline:
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.NotErrorIs(t, err, context.Canceled)
						require.NotErrorIs(t, err, coapNet.ErrWriteTimeout)
					case serverTimeout:
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.ErrorIs(t, err, coapNet.ErrWriteTimeout)
					case requestCancel:
						require.ErrorIs(t, err, context.Canceled)
					case sessionClose, inheritedClose:
						require.ErrorIs(t, err, net.ErrClosed)
						require.ErrorIs(t, err, context.Canceled)
					}
					checkCtx, cancel := context.WithCancel(context.Background())
					cancel()
					checkErr := conn.WriteWithContext(checkCtx, []byte("frame"))
					if transport == dtlsTransport {
						require.ErrorIs(t, checkErr, coapNet.ErrConnectionIsClosed)
					} else {
						require.ErrorIs(t, checkErr, context.Canceled)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("write did not stop")
				}
			})
		}
	}
}
