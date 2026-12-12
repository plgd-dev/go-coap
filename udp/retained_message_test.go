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
// pool takes it back: the token, the option table, option values and the body
// reader, with copies of their contents to compare against.
type retainedData struct {
	token   message.Token
	options message.Options
	query   []byte
	body    io.ReadSeeker

	wantToken   string
	wantFormat  message.MediaType
	wantQuery   string
	wantPayload string
}

func retain(t *testing.T, msg interface {
	Token() message.Token
	Options() message.Options
	Body() io.ReadSeeker
}, payload string,
) retainedData {
	t.Helper()
	r := retainedData{token: msg.Token(), options: msg.Options(), body: msg.Body(), wantPayload: payload}
	r.wantToken = string(r.token)
	format, err := r.options.GetUint32(message.ContentFormat)
	require.NoError(t, err)
	r.wantFormat = message.MediaType(format)
	if query, errQ := r.options.GetBytes(message.URIQuery); errQ == nil {
		r.query = query
		r.wantQuery = string(query)
	}
	return r
}

func (r retainedData) check() error {
	if string(r.token) != r.wantToken {
		return fmt.Errorf("retained token %x, want %x", r.token, r.wantToken)
	}
	got, err := r.options.GetUint32(message.ContentFormat)
	if err != nil || message.MediaType(got) != r.wantFormat {
		return fmt.Errorf("retained content format %v: %w", got, err)
	}
	if string(r.query) != r.wantQuery {
		return fmt.Errorf("retained query %q, want %q", r.query, r.wantQuery)
	}
	if path, errP := r.options.GetBytes(message.URIPath); errP == nil && string(path) != "r" {
		return fmt.Errorf("retained path %q", path)
	}
	readerAt, ok := r.body.(io.ReaderAt)
	if !ok {
		return fmt.Errorf("retained body %T cannot be read at an offset", r.body)
	}
	buf := make([]byte, len(r.wantPayload)+1)
	n, err := readerAt.ReadAt(buf, 0)
	if !errors.Is(err, io.EOF) || string(buf[:n]) != r.wantPayload {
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
// closes the listener. A server stopped before it starts serving returns
// ErrServerClosed.
func runRetainedServer(t *testing.T, serve func() error, stop func(), listener io.Closer) func() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := serve(); err != nil && !errors.Is(err, coapNet.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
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

// TestRetainedMessageDataAfterRelease keeps the token, options and body of the
// first request a server handles and of the first response a client receives,
// and checks that the messages that reuse them from the pools do not change
// them.
func TestRetainedMessageDataAfterRelease(t *testing.T) {
	for _, tr := range retainedTransports(t) {
		t.Run(tr.name, func(t *testing.T) {
			var mutex sync.Mutex
			var serverRetained []retainedData
			handler := mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				payload, err := io.ReadAll(r.Body())
				if err != nil {
					t.Errorf("read body: %v", err)
					return
				}
				ct, err := r.ContentFormat()
				if err != nil {
					t.Errorf("content format: %v", err)
					return
				}
				mutex.Lock()
				if serverRetained == nil {
					serverRetained = append(serverRetained, retain(t, r.Message, string(payload)))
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

			post := func(format message.MediaType, query, payload string) retainedData {
				ctx, cancel := context.WithTimeout(context.Background(), retainedTimeout)
				defer cancel()
				resp, errP := cc.Post(ctx, "/r", format, bytes.NewReader([]byte(payload)),
					message.Option{ID: message.URIQuery, Value: []byte(query)})
				require.NoError(t, errP)
				defer cc.ReleaseMessage(resp)
				return retain(t, resp, "re: "+payload)
			}
			clientRetained := post(message.TextPlain, "q=first", "first body")
			for i := range 20 {
				post(message.AppJSON, fmt.Sprintf("q=%d", i), fmt.Sprintf(`{"other":%d}`, i))
			}

			require.NoError(t, clientRetained.check())
			mutex.Lock()
			retained := serverRetained
			mutex.Unlock()
			require.Len(t, retained, 1)
			require.Equal(t, "q=first", retained[0].wantQuery)
			require.NoError(t, retained[0].check())
		})
	}
}
