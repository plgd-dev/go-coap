package udp_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// An application may end the context of a notification once WriteMessage has
// returned: the observer still gets the whole body, and not only once it asks
// for the payloads that are missing, which it does after a minute here.
func TestQBlockNotificationContextEndsAfterWrite(t *testing.T) {
	t.Parallel()
	for _, secure := range []bool{false, true} {
		for _, protected := range []bool{false, true} {
			for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
				t.Run(fmt.Sprintf("secure=%t/oscore=%t/%v", secure, protected, typ), func(t *testing.T) {
					t.Parallel()
					testQBlockNotificationContextEndsAfterWrite(t, secure, protected, typ)
				})
			}
		}
	}
}

func testQBlockNotificationContextEndsAfterWrite(t *testing.T, secure, protected bool, typ message.Type) {
	type observer struct {
		cc    mux.Conn
		token message.Token
		ctx   context.Context
	}
	observers := make(chan observer, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		if err := w.SetResponse(codes.Content, message.TextPlain, strings.NewReader("initial")); err != nil {
			t.Error(err)
		}
		w.Message().SetObserve(10)
		observers <- observer{cc: w.Conn(), token: bytes.Clone(r.Token()), ctx: r.Context()}
	})))
	config := qblock.DefaultConfig()
	config.NonReceiveTimeout = time.Minute
	clientOpts := []udp.Option{
		options.WithQBlockwise(options.QBlockwiseOnly), options.WithQBlockwiseConfig(config),
		options.WithBlockwise(true, blockwise.SZX128, time.Minute),
	}
	if protected {
		clientOpts = append(clientOpts, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	}
	addr := startQNotificationServer(t, secure, protected, router)
	cc := qDialWithOptions(t, addr, secure, clientOpts...)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	bodies := make(chan []byte, 4)
	_, err := cc.Observe(ctx, "/observe", func(notification *pool.Message) {
		body, errR := notification.ReadBody()
		if errR != nil {
			t.Error(errR)
		}
		bodies <- body
	})
	require.NoError(t, err)
	receive := func() []byte {
		select {
		case body := <-bodies:
			return body
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the observer did not get the whole body")
			return nil
		}
	}
	require.Equal(t, "initial", string(receive()))
	o := <-observers
	// The last notification ends the observation.
	for i, code := range []codes.Code{codes.Content, codes.Content, codes.NotFound} {
		body := bytes.Repeat([]byte{byte('a' + i)}, 5*128)
		notifyCtx, cancelNotify := context.WithTimeout(o.ctx, 10*time.Second)
		notification := o.cc.AcquireMessage(notifyCtx)
		notification.SetCode(code)
		notification.SetType(typ)
		notification.SetToken(o.token)
		if code == codes.Content {
			notification.SetObserve(uint32(11 + i))
		}
		notification.SetBody(bytes.NewReader(body))
		err = o.cc.WriteMessage(notification)
		cancelNotify()
		o.cc.ReleaseMessage(notification)
		require.NoError(t, err)
		require.Equal(t, body, receive())
	}
	require.NoError(t, o.cc.Context().Err())
}

func startQNotificationServer(t *testing.T, secure, protected bool, router *mux.Router) string {
	t.Helper()
	done := make(chan error, 1)
	if secure {
		listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(
			piondtls.WithPSK(qLibcoapPSKCallback), piondtls.WithPSKIdentityHint([]byte("qblock-test")),
			piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_GCM_SHA256)))
		require.NoError(t, err)
		opts := []dtlsServer.Option{
			options.WithMux(router), options.WithQBlockwise(options.QBlockwiseOnly),
			options.WithBlockwise(true, blockwise.SZX128, time.Minute),
		}
		if protected {
			opts = append(opts, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
		}
		server := dtls.NewServer(opts...)
		go func() { done <- server.Serve(listener) }()
		t.Cleanup(func() { server.Stop(); require.NoError(t, listener.Close()); requireServed(t, <-done) })
		return listener.Addr().String()
	}
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	opts := []udpServer.Option{
		options.WithMux(router), options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Minute),
	}
	if protected {
		opts = append(opts, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
	}
	server := udp.NewServer(opts...)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); require.NoError(t, listener.Close()); requireServed(t, <-done) })
	return listener.LocalAddr().String()
}
