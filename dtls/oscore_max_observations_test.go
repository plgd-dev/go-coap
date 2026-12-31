package dtls_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// TestOSCOREMaxObservationsOption checks that a server and a client accept as
// many protected observations as the option allows, and answer the registration
// after them without Observe.
func TestOSCOREMaxObservationsOption(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	serverConns := make(chan *client.Conn, 1)
	var refused atomic.Int32
	commonOptions := func(answered chan<- *client.Conn) (options.HandlerFuncOpt[client.HandlerFunc], options.ErrorsOpt, options.OSCOREMaxObservationsOpt) {
		return options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				if errS := w.SetResponse(codes.Content, message.TextPlain, strings.NewReader("state")); errS != nil {
					t.Errorf("set response: %v", errS)
				}
				w.Message().SetObserve(2)
				select {
				case answered <- w.Conn():
				default:
				}
			}), options.WithErrors(func(err error) {
				if strings.Contains(err.Error(), "too many OSCORE observations") {
					refused.Add(1)
				}
			}), options.WithOSCOREMaxObservations(1)
	}
	handler, errorsOpt, limit := commonOptions(serverConns)
	server := dtls.NewServer(options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")), handler, errorsOpt, limit)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	handler, errorsOpt, limit = commonOptions(nil)
	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(), options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")), handler, errorsOpt, limit)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	observeTwice := func(observer *client.Conn) {
		t.Helper()
		refused.Store(0)
		accepted, err := observer.Observe(ctx, "/accepted", func(*pool.Message) {})
		require.NoError(t, err)
		require.False(t, accepted.Canceled())
		over, err := observer.Observe(ctx, "/over", func(*pool.Message) {})
		require.NoError(t, err)
		require.True(t, over.Canceled())
		require.False(t, accepted.Canceled())
		require.Equal(t, int32(1), refused.Load())
	}
	observeTwice(cc)
	observeTwice(<-serverConns)
}
