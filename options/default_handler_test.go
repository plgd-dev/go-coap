package options_test

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	tcpClient "github.com/plgd-dev/go-coap/v3/tcp/client"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// handleWith returns a function that passes a request to h and returns the
// response h set.
func handleWith[C responsewriter.Client](h func(*responsewriter.ResponseWriter[C], *pool.Message)) func(req *pool.Message) *pool.Message {
	return func(req *pool.Message) *pool.Message {
		var cc C
		resp := pool.NewMessage(context.Background())
		h(responsewriter.New(resp, cc, req.Options()...), req)
		return resp
	}
}

// captureStdout returns what f prints to the standard output.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	func() {
		stdout := os.Stdout
		// Also when f ends the test.
		defer func() {
			os.Stdout = stdout
			_ = w.Close()
		}()
		os.Stdout = w
		f()
	}()
	printed, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(printed)
}

// A default handler answers with 4.04. When the No-Response option of the
// request suppresses it (RFC 7967), nothing is sent and nothing is printed.
func TestDefaultHandlerSuppressedResponseIsNotPrinted(t *testing.T) {
	for name, handle := range map[string]func(*pool.Message) *pool.Message{
		"udp server":  handleWith(udpServer.DefaultConfig.Handler),
		"udp client":  handleWith(udpClient.DefaultConfig.Handler),
		"dtls server": handleWith(dtlsServer.DefaultConfig.Handler),
		"dtls client": handleWith(dtls.DefaultConfig.Handler),
		"tcp server":  handleWith(tcpServer.DefaultConfig.Handler),
		"tcp client":  handleWith(tcpClient.DefaultConfig.Handler),
		"mux router":  handleWith(mux.ToHandler[*udpClient.Conn](mux.NewRouter())),
	} {
		t.Run(name, func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.GET)
			require.Equal(t, codes.NotFound, handle(req).Code())

			req.SetOptionUint32(message.NoResponse, 8) // no 4.xx
			printed := captureStdout(t, func() {
				require.Equal(t, codes.Empty, handle(req).Code())
			})
			require.Empty(t, printed)
		})
	}
}
