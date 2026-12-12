package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const retainedTimeout = 8 * time.Second

// retainedData is what a handler or a client may keep of a message after the
// pool takes it back: the option table, the body reader and their contents.
type retainedData struct {
	options message.Options
	body    io.ReadSeeker
	format  message.MediaType
	payload string
}

func (r retainedData) check() error {
	got, err := r.options.GetUint32(message.ContentFormat)
	if err != nil || message.MediaType(got) != r.format {
		return fmt.Errorf("retained content format %v: %w", got, err)
	}
	buf := make([]byte, len(r.payload)+1)
	n, err := r.body.(io.ReaderAt).ReadAt(buf, 0)
	if !errors.Is(err, io.EOF) || string(buf[:n]) != r.payload {
		return fmt.Errorf("retained body %q: %w", buf[:n], err)
	}
	return nil
}

type retainedTransport struct {
	name  string
	serve func(t *testing.T, router *mux.Router) (addr string, stop func())
	dial  func(addr string) (*client.Conn, error)
}

// runRetainedServer runs serve until the returned function stops it and
// closes the listener.
func runRetainedServer(t *testing.T, serve func() error, stop func(), listener io.Closer) func() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, serve())
	}()
	return func() {
		stop()
		wg.Wait()
		_ = listener.Close()
	}
}

func serveRetainedUDP(t *testing.T, router *mux.Router, opts ...server.Option) (string, func()) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(append([]server.Option{options.WithMux(router)}, opts...)...)
	return l.LocalAddr().String(), runRetainedServer(t, func() error { return s.Serve(l) }, s.Stop, l)
}

func retainedTransports(t *testing.T) []retainedTransport {
	//nolint:staticcheck // The options-based DTLS config is not needed for a test PSK.
	dtlsCfg := &piondtls.Config{
		PSK: func([]byte) ([]byte, error) {
			return []byte{0xAB, 0xC1, 0x23}, nil
		},
		PSKIdentityHint: []byte("Pion DTLS Server"),
		CipherSuites:    []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
	}
	return []retainedTransport{
		{
			name: "UDP",
			serve: func(t *testing.T, router *mux.Router) (string, func()) {
				return serveRetainedUDP(t, router)
			},
			dial: func(addr string) (*client.Conn, error) { return udp.Dial(addr) },
		},
		{
			name: "OSCORE",
			serve: func(t *testing.T, router *mux.Router) (string, func()) {
				return serveRetainedUDP(t, router, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
			},
			dial: func(addr string) (*client.Conn, error) {
				return udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			},
		},
		{
			name: "DTLS",
			serve: func(t *testing.T, router *mux.Router) (string, func()) {
				l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", dtlsCfg)
				require.NoError(t, err)
				s := dtls.NewServer(options.WithMux(router))
				return l.Addr().String(), runRetainedServer(t, func() error { return s.Serve(l) }, s.Stop, l)
			},
			dial: func(addr string) (*client.Conn, error) { return dtls.Dial(addr, dtlsCfg) },
		},
	}
}

// TestRetainedMessageDataAfterRelease keeps the options and body of the first
// request a server handles and of the first response a client receives, and
// checks that the messages that reuse them from the pools do not change them.
func TestRetainedMessageDataAfterRelease(t *testing.T) {
	for _, tr := range retainedTransports(t) {
		t.Run(tr.name, func(t *testing.T) {
			var mutex sync.Mutex
			var serverRetained []retainedData
			handler := mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				ct, err := r.ContentFormat()
				if err != nil {
					t.Errorf("content format: %v", err)
					return
				}
				payload, err := io.ReadAll(r.Body())
				if err != nil {
					t.Errorf("read body: %v", err)
					return
				}
				mutex.Lock()
				if serverRetained == nil {
					serverRetained = append(serverRetained, retainedData{options: r.Options(), body: r.Body(), format: ct, payload: string(payload)})
				}
				mutex.Unlock()
				assert.NoError(t, w.SetResponse(codes.Content, ct, bytes.NewReader(append([]byte("re: "), payload...))))
			})
			router := mux.NewRouter()
			require.NoError(t, router.Handle("/r", handler))
			addr, stop := tr.serve(t, router)
			defer stop()
			cc, err := tr.dial(addr)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, cc.Close())
				<-cc.Done()
			}()

			post := func(format message.MediaType, payload string) retainedData {
				ctx, cancel := context.WithTimeout(context.Background(), retainedTimeout)
				defer cancel()
				resp, errP := cc.Post(ctx, "/r", format, bytes.NewReader([]byte(payload)))
				require.NoError(t, errP)
				defer cc.ReleaseMessage(resp)
				return retainedData{options: resp.Options(), body: resp.Body(), format: format, payload: "re: " + payload}
			}
			clientRetained := post(message.TextPlain, "first body")
			for i := range 20 {
				post(message.AppJSON, fmt.Sprintf(`{"other":%d}`, i))
			}

			require.NoError(t, clientRetained.check())
			mutex.Lock()
			defer mutex.Unlock()
			require.Len(t, serverRetained, 1)
			require.NoError(t, serverRetained[0].check())
		})
	}
}
