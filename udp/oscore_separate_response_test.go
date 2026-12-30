package udp_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func startOSCORESeparateResponseServer(t *testing.T, allowPlaintext bool, handler func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message)) string {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", allowPlaintext)),
		options.WithHandlerFunc(handler),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- srv.Serve(listener) }()
	t.Cleanup(func() {
		srv.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "OSCORE server did not stop")
		}
	})
	return listener.LocalAddr().String()
}

// writeLater writes a 2.05 response with token and body from another
// goroutine, as a separate response (RFC 7252 section 5.2.2), and reports the
// result of the write.
func writeLater(cc *client.Conn, token message.Token, observe int64, body string, written chan<- error) {
	writeLaterWithContext(cc.Context(), cc, token, observe, body, written)
}

// writeLaterWithContext is writeLater of a response with the context ctx.
func writeLaterWithContext(ctx context.Context, cc *client.Conn, token message.Token, observe int64, body string, written chan<- error) {
	token = append(message.Token(nil), token...)
	go func() {
		time.Sleep(20 * time.Millisecond)
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetType(message.NonConfirmable)
		resp.SetToken(token)
		if observe >= 0 {
			resp.SetObserve(uint32(observe))
		}
		resp.SetBody(bytes.NewReader([]byte(body)))
		written <- cc.WriteMessage(resp)
	}()
}

// TestOSCORESeparateResponseIsProtected checks that a response that the
// application writes after the handler of a protected request returned is
// protected with that request, whatever the plaintext policy.
func TestOSCORESeparateResponseIsProtected(t *testing.T) {
	for _, allowPlaintext := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowPlaintext=%v", allowPlaintext), func(t *testing.T) {
			written := make(chan error, 1)
			addr := startOSCORESeparateResponseServer(t, allowPlaintext, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				writeLater(w.Conn(), req.Token(), -1, "separate", written)
			})
			cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/separate")
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, "separate", string(body))
			require.NoError(t, <-written)
		})
	}
}

// TestOSCORENotificationAfterDeregistrationIsRefused checks that a
// notification written after the protected observation was deregistered is
// refused, not sent in plaintext, whatever the plaintext policy.
func TestOSCORENotificationAfterDeregistrationIsRefused(t *testing.T) {
	for _, allowPlaintext := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowPlaintext=%v", allowPlaintext), func(t *testing.T) {
			deregistered := make(chan *client.Conn, 1)
			var token message.Token
			addr := startOSCORESeparateResponseServer(t, allowPlaintext, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				observe, errO := req.Observe()
				if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
					t.Errorf("set response: %v", errS)
					return
				}
				if errO != nil {
					return
				}
				if observe == 0 {
					token = append(message.Token(nil), req.Token()...)
					w.Message().SetObserve(0)
					return
				}
				deregistered <- w.Conn()
			})
			cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
			require.NoError(t, err)
			require.NoError(t, observation.Cancel(ctx))
			var serverConn *client.Conn
			select {
			case serverConn = <-deregistered:
			case <-ctx.Done():
				require.Fail(t, "the deregistration did not reach the server")
			}
			// The handler of the deregistration has returned, and its
			// response was protected, once the next request is answered.
			_, err = cc.Get(ctx, "/sync")
			require.NoError(t, err)
			written := make(chan error, 1)
			writeLater(serverConn, token, 5, "late", written)
			require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
		})
	}
}

// TestOSCOREStrictEndpointRefusesUnknownResponse checks that an endpoint that
// accepts no plaintext requests does not send a response that answers no
// protected request it knows in plaintext.
func TestOSCOREStrictEndpointRefusesUnknownResponse(t *testing.T) {
	connCh := make(chan *client.Conn, 1)
	addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		select {
		case connCh <- w.Conn():
		default:
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); errS != nil {
			t.Errorf("set response: %v", errS)
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = cc.Get(ctx, "/a")
	require.NoError(t, err)
	written := make(chan error, 1)
	writeLater(<-connCh, message.Token("unknown"), -1, "secret", written)
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
}

// TestOSCOREPlaintextRequestKeepsProtectedSeparateResponse checks that a
// plaintext request with the token of a protected request that waits for a
// separate response is not handled, so that a response written for the token
// answers the protected request only, and is protected.
func TestOSCOREPlaintextRequestKeepsProtectedSeparateResponse(t *testing.T) {
	type pending struct {
		conn  *client.Conn
		token message.Token
	}
	protectedCh := make(chan pending, 1)
	plainHandled := make(chan struct{}, 1)
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if path, _ := req.Path(); path == plainPath {
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("plain"))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			plainHandled <- struct{}{}
			return
		}
		protectedCh <- pending{conn: w.Conn(), token: append(message.Token(nil), req.Token()...)}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, errG := cc.Get(ctx, "/separate")
		if errG != nil {
			got <- result{err: errG}
			return
		}
		defer cc.ReleaseMessage(resp)
		body, errB := resp.ReadBody()
		got <- result{body: string(body), err: errB}
	}()
	var p pending
	select {
	case p = <-protectedCh:
	case <-ctx.Done():
		require.Fail(t, "the protected request did not reach the server")
	}
	raw := cc.AcquireMessage(ctx)
	raw.SetCode(codes.GET)
	raw.SetType(message.NonConfirmable)
	raw.SetMessageID(0x7e7e)
	raw.SetToken(p.token)
	require.NoError(t, raw.SetPath("/plain"))
	require.NoError(t, cc.Session().WriteMessage(raw))
	cc.ReleaseMessage(raw)
	select {
	case <-plainHandled:
		require.Fail(t, "the plaintext request with the token of the protected one was handled")
	case <-time.After(100 * time.Millisecond):
	}
	written := make(chan error, 1)
	writeLater(p.conn, p.token, -1, "separate", written)
	require.NoError(t, <-written)
	r := <-got
	require.NoError(t, r.err)
	require.Equal(t, "separate", r.body)
}

// TestOSCORESeparateDeregistrationResponseIsProtected checks that a separate
// response to a protected deregistration is protected for the
// deregistration, not as a notification of the observation it ends.
func TestOSCORESeparateDeregistrationResponseIsProtected(t *testing.T) {
	var token message.Token
	written := make(chan error, 1)
	addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		observe, errO := req.Observe()
		if errO == nil && observe == 1 {
			writeLater(w.Conn(), token, -1, "bye", written)
			return
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		if errO == nil && observe == 0 {
			token = append(message.Token(nil), req.Token()...)
			w.Message().SetObserve(0)
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
	require.NoError(t, <-written)
}

// TestOSCOREWriteAfterAnsweredRequestIsRefused checks that once a protected
// request is answered, by its handler or by a separate response, a later
// response with its token is refused, not sent in plaintext.
func TestOSCOREWriteAfterAnsweredRequestIsRefused(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate=%v", separate), func(t *testing.T) {
			first := make(chan error, 1)
			late := make(chan error, 1)
			addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				conn, token := w.Conn(), append(message.Token(nil), req.Token()...)
				if separate {
					writeLater(conn, token, -1, "first", first)
				} else if errS := w.SetResponse(codes.ServiceUnavailable, message.TextPlain, bytes.NewReader([]byte("busy"))); errS != nil {
					t.Errorf("set response: %v", errS)
				}
				go func() {
					if separate {
						if errW := <-first; errW != nil {
							late <- errW
							return
						}
					}
					time.Sleep(100 * time.Millisecond)
					writeLater(conn, token, -1, "late", late)
				}()
			})
			cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/a")
			require.NoError(t, err)
			cc.ReleaseMessage(resp)
			require.ErrorIs(t, <-late, oscore.ErrOSCORERequired)
		})
	}
}

// TestOSCORENotificationOfRefusedRegistrationIsRefused checks that a
// notification written for a protected registration that the handler did not
// accept is refused, not sent in plaintext.
func TestOSCORENotificationOfRefusedRegistrationIsRefused(t *testing.T) {
	answered := make(chan pendingSeparateResponse, 1)
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("no observe"))); errS != nil {
			t.Errorf("set response: %v", errS)
		}
		if path, _ := req.Path(); path == "/observe" {
			answered <- pendingSeparateResponse{conn: w.Conn(), token: append(message.Token(nil), req.Token()...)}
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	if err == nil {
		defer func() { _ = observation.Cancel(ctx) }()
	}
	p := <-answered
	// The handler of the registration has returned once the next request is
	// answered.
	resp, err := cc.Get(ctx, "/sync")
	require.NoError(t, err)
	cc.ReleaseMessage(resp)
	written := make(chan error, 1)
	writeLater(p.conn, p.token, 5, "notification", written)
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
}

// TestOSCOREBlockwiseSeparateResponseIsProtected checks that a separate
// response larger than a block reaches the client, block by block, protected.
func TestOSCOREBlockwiseSeparateResponseIsProtected(t *testing.T) {
	// The context of the response may be that of a request of another peer, as
	// when that request made the application answer this one: the blocks still
	// go to the client that the response is protected for.
	other := oscore.ContextWithRequestInfo(context.Background(), oscore.RequestInfo{Protected: true, RecipientID: []byte("other")})
	for _, test := range []struct {
		name           string
		allowPlaintext bool
		ctx            context.Context
	}{
		{name: "allowPlaintext=false", ctx: context.Background()},
		{name: "allowPlaintext=true", allowPlaintext: true, ctx: context.Background()},
		{name: "context of another peer", ctx: other},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := strings.Repeat("0123456789", 500)
			written := make(chan error, 1)
			addr := startOSCORESeparateResponseServer(t, test.allowPlaintext, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				if path, _ := req.Path(); path == "/large" {
					if _, errB := req.Options().GetUint32(message.Block2); errB != nil {
						writeLaterWithContext(test.ctx, w.Conn(), req.Token(), -1, body, written)
						return
					}
				}
				t.Errorf("the handler got %v: the blocks of the separate response were not served", req)
			})
			cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/large")
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			got, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, body, string(got))
			require.NoError(t, <-written)
		})
	}
}

// TestOSCORENotificationAfterCancelObservationIsRefused checks that a
// notification written after the server application canceled a protected
// observation is refused, not sent in plaintext.
func TestOSCORENotificationAfterCancelObservationIsRefused(t *testing.T) {
	registered := make(chan pendingSeparateResponse, 1)
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		if observe, errO := req.Observe(); errO == nil && observe == 0 {
			w.Message().SetObserve(0)
			registered <- pendingSeparateResponse{conn: w.Conn(), token: append(message.Token(nil), req.Token()...)}
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	require.NoError(t, err)
	defer func() { _ = observation.Cancel(ctx) }()
	p := <-registered
	resp, err := cc.Get(ctx, "/sync")
	require.NoError(t, err)
	cc.ReleaseMessage(resp)
	p.conn.CancelObservation(p.token)
	written := make(chan error, 1)
	writeLater(p.conn, p.token, 5, "notification", written)
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
}

type pendingSeparateResponse struct {
	conn  *client.Conn
	token message.Token
}

// TestOSCOREPlaintextThenProtectedRequestRefusesSeparateResponse checks that
// when a plaintext and then a protected request with the same token both wait
// for a separate response, a response written for the token is refused rather
// than protected for the protected request, which it may not answer.
func TestOSCOREPlaintextThenProtectedRequestRefusesSeparateResponse(t *testing.T) {
	plain := make(chan pendingSeparateResponse, 1)
	protected := make(chan struct{}, 1)
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if path, _ := req.Path(); path == plainPath {
			plain <- pendingSeparateResponse{conn: w.Conn(), token: append(message.Token(nil), req.Token()...)}
			return
		}
		protected <- struct{}{}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, err := message.GetToken()
	require.NoError(t, err)
	raw := cc.AcquireMessage(ctx)
	raw.SetCode(codes.GET)
	raw.SetType(message.NonConfirmable)
	raw.SetMessageID(0x7e7f)
	raw.SetToken(token)
	require.NoError(t, raw.SetPath("/plain"))
	require.NoError(t, cc.Session().WriteMessage(raw))
	cc.ReleaseMessage(raw)
	p := <-plain
	req, err := cc.NewGetRequest(ctx, "/protected")
	require.NoError(t, err)
	req.SetToken(token)
	go func() {
		resp, errD := cc.Do(req)
		if errD == nil {
			cc.ReleaseMessage(resp)
		}
	}()
	select {
	case <-protected:
	case <-ctx.Done():
		require.Fail(t, "the protected request did not reach the server")
	}
	written := make(chan error, 1)
	writeLater(p.conn, p.token, -1, "which one", written)
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
}

// TestOSCOREDeregistrationCanceledByServerGetsSeparateResponse checks that a
// deregistration whose handler cancels the observation and answers later
// still gets its protected answer.
func TestOSCOREDeregistrationCanceledByServerGetsSeparateResponse(t *testing.T) {
	var (
		token  message.Token
		server *client.Conn
	)
	written := make(chan error, 1)
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		observe, errO := req.Observe()
		if errO == nil && observe == 1 {
			server = w.Conn()
			w.Conn().CancelObservation(token)
			writeLater(w.Conn(), token, -1, "bye", written)
			return
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		if errO == nil && observe == 0 {
			token = append(message.Token(nil), req.Token()...)
			w.Message().SetObserve(0)
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
	require.NoError(t, <-written)
	// The observation stays ended: answered requests do not push it out, so a
	// late notification is refused, not sent in plaintext.
	for range client.MaxOSCOREProtectedTokens + 10 {
		resp, errG := cc.Get(ctx, "/a")
		require.NoError(t, errG)
		cc.ReleaseMessage(resp)
	}
	late := make(chan error, 1)
	writeLater(server, token, 9, "late", late)
	require.ErrorIs(t, <-late, oscore.ErrOSCORERequired)
}

// TestOSCORENotificationDuringDeregistrationIsSent checks that a notification
// written while the handler of a protected deregistration has not answered it
// is protected for the observation, not refused.
func TestOSCORENotificationDuringDeregistrationIsSent(t *testing.T) {
	var token message.Token
	notified := make(chan error, 1)
	addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		observe, errO := req.Observe()
		if errO == nil && observe == 1 {
			conn := w.Conn()
			go func() {
				resp := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(resp)
				resp.SetCode(codes.Content)
				resp.SetType(message.NonConfirmable)
				resp.SetToken(token)
				resp.SetObserve(7)
				resp.SetBody(bytes.NewReader([]byte("notification")))
				errN := conn.WriteMessage(resp)
				notified <- errN
				done := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(done)
				done.SetCode(codes.Content)
				done.SetType(message.NonConfirmable)
				done.SetToken(token)
				done.SetBody(bytes.NewReader([]byte("bye")))
				if errD := conn.WriteMessage(done); errD != nil {
					t.Errorf("answer the deregistration: %v", errD)
				}
			}()
			return
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		if errO == nil && observe == 0 {
			token = append(message.Token(nil), req.Token()...)
			w.Message().SetObserve(0)
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
	require.NoError(t, <-notified)
}

// TestOSCOREEndedObservationSurvivesAnsweredRequests checks that answered
// requests do not push out the record of an observation that ended, so that a
// late notification is still refused.
func TestOSCOREEndedObservationSurvivesAnsweredRequests(t *testing.T) {
	deregistered := make(chan pendingSeparateResponse, 1)
	var token message.Token
	addr := startOSCORESeparateResponseServer(t, true, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		observe, errO := req.Observe()
		switch {
		case errO == nil && observe == 0:
			token = append(message.Token(nil), req.Token()...)
			w.Message().SetObserve(0)
		case errO == nil && observe == 1:
			deregistered <- pendingSeparateResponse{conn: w.Conn(), token: token}
		}
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
	p := <-deregistered
	for range client.MaxOSCOREProtectedTokens + 10 {
		resp, errG := cc.Get(ctx, "/a")
		require.NoError(t, errG)
		cc.ReleaseMessage(resp)
	}
	written := make(chan error, 1)
	writeLater(p.conn, p.token, 9, "late", written)
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
}

// TestOSCOREOuterBlockwiseWriteAfterAnsweredRequestIsRefused checks that a
// response written after the handler answered a protected request sent in
// Outer Block-wise blocks is refused, not sent in plaintext.
func TestOSCOREOuterBlockwiseWriteAfterAnsweredRequestIsRefused(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	late := make(chan error, 1)
	srv := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if errS := w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("stored"))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			conn, token := w.Conn(), append(message.Token(nil), req.Token()...)
			go func() {
				time.Sleep(100 * time.Millisecond)
				writeLater(conn, token, -1, "late", late)
			}()
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- srv.Serve(listener) }()
	defer func() {
		srv.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Post(ctx, "/upload", message.TextPlain, bytes.NewReader([]byte(strings.Repeat("0123456789", 500))))
	require.NoError(t, err)
	cc.ReleaseMessage(resp)
	require.ErrorIs(t, <-late, oscore.ErrOSCORERequired)
}

// TestOSCOREOuterBlockwiseSeparateResponseIsProtected checks that a separate
// response to a protected request sent in Outer Block-wise blocks is
// protected, whatever the plaintext policy: the request is known to be
// protected only once it is reassembled and unprotected.
func TestOSCOREOuterBlockwiseSeparateResponseIsProtected(t *testing.T) {
	for _, allowPlaintext := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowPlaintext=%v", allowPlaintext), func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			written := make(chan error, 1)
			srv := udp.NewServer(
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", allowPlaintext)),
				options.WithOSCOREOuterBlockwise(),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
					writeLater(w.Conn(), req.Token(), -1, "separate", written)
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- srv.Serve(listener) }()
			defer func() {
				srv.Stop()
				require.NoError(t, <-serverDone)
			}()
			cc, err := udp.Dial(listener.LocalAddr().String(),
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
				options.WithOSCOREOuterBlockwise(),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := cc.Post(ctx, "/upload", message.TextPlain, bytes.NewReader([]byte(strings.Repeat("0123456789", 500))))
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, "separate", string(body))
			require.NoError(t, <-written)
		})
	}
}

// TestOSCORENotificationRightAfterRegistrationIsSent checks that a
// notification written as soon as the handler of a protected registration
// returns is protected for the new observation, not refused because the
// registration is no longer pending while its observation is being recorded.
func TestOSCORENotificationRightAfterRegistrationIsSent(t *testing.T) {
	const registrations = 200
	notified := make(chan error, registrations)
	addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
			return
		}
		observe, errO := req.Observe()
		if errO != nil || observe != 0 {
			return
		}
		w.Message().SetObserve(0)
		token := append(message.Token(nil), req.Token()...)
		conn := w.Conn()
		returned := make(chan struct{})
		defer close(returned)
		go func() {
			<-returned
			resp := conn.AcquireMessage(conn.Context())
			defer conn.ReleaseMessage(resp)
			resp.SetCode(codes.Content)
			resp.SetType(message.NonConfirmable)
			resp.SetToken(token)
			resp.SetObserve(2)
			resp.SetBody(bytes.NewReader([]byte("notification")))
			notified <- conn.WriteMessage(resp)
		}()
	})
	cc, err := udp.Dial(addr, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	for range registrations {
		// The notification may be sealed after the response to the registration
		// but arrive first; the client then drops the response, whose Partial
		// IV is lower (RFC 8613 section 7.4.1), and the registration fails.
		// Only the server side is checked here.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		observation, errO := cc.Observe(ctx, "/observe", func(*pool.Message) {})
		require.NoError(t, <-notified)
		if errO == nil {
			_ = observation.Cancel(ctx)
		}
		cancel()
	}
}
