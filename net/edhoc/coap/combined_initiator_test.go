package coap_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	edhoccoap "github.com/plgd-dev/go-coap/v3/net/edhoc/coap"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/require"
)

// TestInitiateCombined: with Combined, Initiate sends only message_1, and the
// first OSCORE request carries message_3 (RFC 9668, Section 3), over UDP and
// TCP. The Responder completes the session on that request, and later
// requests use the context without message_3.
func TestInitiateCombined(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			srv, router := newServer(t, edhoccoap.ResponderConfig{
				Config: config(responderPeer, initiatorPeer, edhoc.Suite2),
			})
			var edhocPosts atomic.Int32
			router.Use(func(next mux.Handler) mux.Handler {
				return mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
					if path, err := r.Path(); err == nil && path == edhoccoap.Path {
						edhocPosts.Add(1)
					}
					next.ServeCOAP(w, r)
				})
			})
			dial := tr.start(t, router, srv.processor)
			clientProcessor := newProcessor(t)
			cc := dial(clientProcessor)
			clientSessions := &established{}
			clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:       edhoccoap.DebugLog(t, "initiator"),
				Config:      config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor:   clientProcessor,
				Combined:    true,
				Established: clientSessions.record,
			})
			require.NoError(t, err)
			require.Equal(t, int32(1), edhocPosts.Load(), "only message_1 is sent to the EDHOC resource")
			serverContexts, _ := srv.sessions.get()
			require.Empty(t, serverContexts, "the Responder completes the session only with message_3")
			clientContexts, _ := clientSessions.get()
			require.Equal(t, []*oscore.Context{clientContext}, clientContexts)

			want := fmt.Sprintf("protected=true kid=%x", clientContext.SenderID())
			require.Equal(t, want, getResource(ctx, t, cc))
			serverContexts, serverPeers := srv.sessions.get()
			require.Len(t, serverContexts, 1)
			require.Equal(t, initiatorPeer.cred.Raw, serverPeers[0].Raw)
			require.Equal(t, clientContext.SenderID(), serverContexts[0].RecipientID())
			require.Equal(t, clientContext.RecipientID(), serverContexts[0].SenderID())

			// A second combined request would find no handshake and fail.
			require.Equal(t, want, getResource(ctx, t, cc))
			require.Equal(t, int32(1), edhocPosts.Load())
			require.Empty(t, srv.errs)
		})
	}
}

// TestInitiateCombinedRejected: when the Responder answers the combined
// request without OSCORE, with an EDHOC error message in a 4.00 because it
// sends message_4 and so cannot complete a session from a combined request
// (RFC 9668, Section 3.3.1), or with a 5.00 because it cannot add its
// context, the client's processor removes the context, over UDP and TCP, and
// a new handshake can use the same C_I. With Outer Block-wise the response
// passes the OSCORE processing again once reassembled.
func TestInitiateCombinedRejected(t *testing.T) {
	trs := append([]transport{{name: "udp outer block-wise", start: startUDPOuterBlockwise}}, transports...)
	for _, tr := range trs {
		for _, test := range []struct {
			name     string
			message4 bool // the Responder sends message_4: 4.00 with an error message
			occupy   bool // a context of the Responder already has C_R: 5.00
		}{
			{name: "error message", message4: true},
			{name: "context not added", occupy: true},
		} {
			t.Run(tr.name+" "+test.name, func(t *testing.T) {
				ctx := testContext(t)
				initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
				srv, router := newServer(t, edhoccoap.ResponderConfig{
					Config:   config(responderPeer, initiatorPeer, edhoc.Suite2),
					Message4: test.message4,
				})
				dial := tr.start(t, router, srv.processor)
				clientProcessor := newProcessor(t)
				cc := dial(clientProcessor)
				initiatorConfig := edhoccoap.InitiatorConfig{
					Debug:     edhoccoap.DebugLog(t, "initiator"),
					Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
					Processor: clientProcessor,
					Combined:  true,
				}
				clientContext, err := edhoccoap.Initiate(ctx, cc, initiatorConfig)
				require.NoError(t, err)
				require.True(t, clientProcessor.HasRecipientID(clientContext.RecipientID()))
				if test.occupy {
					occupant, occupantErr := oscore.NewContext(oscore.ContextConfig{
						MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						SenderID:                     []byte{0x01},
						RecipientID:                  clientContext.SenderID(),
						UnsafeVolatileSenderSequence: true,
						AcceptReplayStateLoss:        true,
					})
					require.NoError(t, occupantErr)
					require.NoError(t, srv.processor.AddContext(occupant))
				}

				// The unprotected response that ends the context answers the
				// request at once, also a 5.00, which go-coap clients would
				// otherwise drop (RFC 8613, Section 8.4).
				getCtx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				resp, getErr := cc.Get(getCtx, "/resource")
				require.NoError(t, getErr)
				wantCode := codes.BadRequest
				if test.occupy {
					wantCode = codes.InternalServerError
				}
				require.Equal(t, wantCode, resp.Code())
				require.False(t, clientProcessor.HasRecipientID(clientContext.RecipientID()), "the context is removed")
				_, err = cc.Get(ctx, "/resource")
				require.ErrorIs(t, err, oscore.ErrNoSecurityContext)

				connID := clientContext.RecipientID()
				initiatorConfig.ConnID = func() ([]byte, error) { return connID, nil }
				_, err = edhoccoap.Initiate(ctx, cc, initiatorConfig)
				require.NoError(t, err, "a new handshake can use the same C_I")
			})
		}
	}
}

// TestInitiateCombinedFirstRequestOnClosedConnection: when the connection
// is closed before the first request, that request sends nothing, so it gives
// message_3 back, over UDP and TCP, and the first request on a new connection
// carries it and completes the session.
func TestInitiateCombinedFirstRequestOnClosedConnection(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			srv, router := newServer(t, edhoccoap.ResponderConfig{
				Config: config(responderPeer, initiatorPeer, edhoc.Suite2),
			})
			dial := tr.start(t, router, srv.processor)
			clientProcessor := newProcessor(t)
			cc := dial(clientProcessor)
			clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Combined:  true,
			})
			require.NoError(t, err)

			closer, ok := cc.(interface{ Close() error })
			require.True(t, ok)
			require.NoError(t, closer.Close())
			_, err = cc.Get(ctx, "/resource")
			require.Error(t, err)
			serverContexts, _ := srv.sessions.get()
			require.Empty(t, serverContexts)

			want := fmt.Sprintf("protected=true kid=%x", clientContext.SenderID())
			require.Equal(t, want, getResource(ctx, t, dial(clientProcessor)))
			serverContexts, _ = srv.sessions.get()
			require.Len(t, serverContexts, 1)
		})
	}
}

// unusedClient fails the test if Initiate sends a request.
type unusedClient struct{ t *testing.T }

func (c unusedClient) Post(context.Context, string, message.MediaType, io.ReadSeeker, ...message.Option) (*pool.Message, error) {
	c.t.Error("unexpected request")
	return nil, errors.New("unexpected request")
}

// TestInitiateCombinedWithMessage4: a combined request cannot carry message_4,
// so Initiate rejects the configuration before sending anything.
func TestInitiateCombinedWithMessage4(t *testing.T) {
	initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
	_, err := edhoccoap.Initiate(testContext(t), unusedClient{t}, edhoccoap.InitiatorConfig{
		Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
		Processor: newProcessor(t),
		Combined:  true,
		Message4:  true,
	})
	require.ErrorContains(t, err, "Combined cannot be used with Message4")
}

// TestInitiateCombinedObserveCancelRejected: when the first request protected
// with a combined context is the cancellation of an observation registered
// with an earlier context, an unprotected error to it ends the new context,
// over UDP and TCP, so no request is left with a context whose message_3 is
// spent. Only a cancellation that the application sends itself uses the new
// context: Cancel uses that of the registration, and fails without it.
func TestInitiateCombinedObserveCancelRejected(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			// The Responder sends message_4, so it answers a combined
			// request with an EDHOC error message in a 4.00.
			srv, router := newServer(t, edhoccoap.ResponderConfig{
				Config:   config(responderPeer, initiatorPeer, edhoc.Suite2),
				Message4: true,
			})
			require.NoError(t, router.Handle("/obs", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("v"))); err != nil {
					t.Errorf("set response: %v", err)
				}
				if observe, err := r.Options().Observe(); err == nil && observe == 0 {
					w.Message().SetObserve(2)
				}
			})))
			dial := tr.start(t, router, srv.processor)
			clientProcessor := newProcessor(t)
			cc := dial(clientProcessor)
			first, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Message4:  true,
			})
			require.NoError(t, err)
			observer, ok := cc.(interface {
				Observe(ctx context.Context, path string, observeFunc func(*pool.Message), opts ...message.Option) (client.Observation, error)
				AcquireMessage(ctx context.Context) *pool.Message
				ReleaseMessage(m *pool.Message)
				Do(req *pool.Message) (*pool.Message, error)
			})
			require.True(t, ok)
			notified := make(chan struct{}, 4)
			obs, err := observer.Observe(ctx, "/obs", func(*pool.Message) {
				select {
				case notified <- struct{}{}:
				default:
				}
			})
			require.NoError(t, err)
			select {
			case <-notified:
			case <-ctx.Done():
				require.Fail(t, "no notification")
			}

			// The client re-keys with a combined handshake; the cancellation
			// it sends itself is the first request of the new context.
			require.NoError(t, clientProcessor.RemoveContextInstance(first))
			combined, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Combined:  true,
			})
			require.NoError(t, err)
			require.True(t, clientProcessor.HasRecipientID(combined.RecipientID()))
			cancelCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			registration, ok := obs.(interface{ Request() message.Message })
			require.True(t, ok)
			cancellation := observer.AcquireMessage(cancelCtx)
			defer observer.ReleaseMessage(cancellation)
			cancellation.SetType(message.Confirmable)
			cancellation.SetCode(codes.GET)
			cancellation.SetToken(registration.Request().Token)
			require.NoError(t, cancellation.SetPath("/obs"))
			cancellation.SetObserve(1)
			_, _ = observer.Do(cancellation)
			require.Eventually(t, func() bool { return !clientProcessor.HasRecipientID(combined.RecipientID()) },
				2*time.Second, 10*time.Millisecond, "the context whose message_3 the rejected cancellation carried is removed")
			require.ErrorIs(t, obs.Cancel(ctx), oscore.ErrNoSecurityContext)
		})
	}
}

// dropFirstResource makes router leave the first request to /resource
// unanswered, and answer /other as /resource. It reports how many requests to
// /resource and to /other arrived. The client limits parallel requests per
// path, so a second request to /other is held back by nothing else.
func dropFirstResource(t *testing.T, router *mux.Router) (resource, other *atomic.Int32) {
	resource, other = &atomic.Int32{}, &atomic.Int32{}
	router.Use(func(next mux.Handler) mux.Handler {
		return mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
			path, err := r.Path()
			if err == nil && path == "/resource" && resource.Add(1) == 1 {
				return
			}
			if err == nil && path == "/other" {
				other.Add(1)
			}
			next.ServeCOAP(w, r)
		})
	})
	router.HandleFunc("/other", func(w mux.ResponseWriter, r *mux.Message) {
		info, _ := oscore.RequestInfoFromContext(r.Context())
		reply := fmt.Sprintf("protected=%v kid=%x", info.Protected, info.RecipientID)
		if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(reply))); err != nil {
			t.Errorf("set response: %v", err)
		}
	})
	return resource, other
}

// getOther gets /other and returns its body, or the error.
func getOther(ctx context.Context, cc testClient) string {
	resp, err := cc.Get(ctx, "/other")
	if err != nil {
		return err.Error()
	}
	body, err := resp.ReadBody()
	if err != nil {
		return err.Error()
	}
	return string(body)
}

// TestInitiateCombinedHoldsRequestsUntilFirstIsAnswered: while the request
// that carries message_3 is not answered, another request with the context
// is held back, as sent before it, it could reach the Responder before the
// Responder has the context (RFC 9668, Section 3.2.1). It goes once the
// first request ends, here when its context ends, over UDP and TCP.
func TestInitiateCombinedHoldsRequestsUntilFirstIsAnswered(t *testing.T) {
	for _, tr := range parallelTransports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			srv, router := newServer(t, edhoccoap.ResponderConfig{
				Config: config(responderPeer, initiatorPeer, edhoc.Suite2),
			})
			arrived, other := dropFirstResource(t, router)
			dial := tr.start(t, router, srv.processor)
			clientProcessor := newProcessor(t)
			cc := dial(clientProcessor)
			clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Combined:  true,
			})
			require.NoError(t, err)

			firstCtx, cancelFirst := context.WithCancel(ctx)
			first := make(chan error, 1)
			go func() {
				_, getErr := cc.Get(firstCtx, "/resource")
				first <- getErr
			}()
			require.Eventually(t, func() bool { return arrived.Load() == 1 }, 5*time.Second, 5*time.Millisecond)

			second := make(chan string, 1)
			go func() { second <- getOther(ctx, cc) }()
			time.Sleep(200 * time.Millisecond)
			require.Zero(t, other.Load(), "the second request is held back while the first is not answered")

			cancelFirst()
			require.ErrorIs(t, <-first, context.Canceled)
			select {
			case got := <-second:
				require.Equal(t, fmt.Sprintf("protected=true kid=%x", clientContext.SenderID()), got)
			case <-time.After(5 * time.Second):
				t.Fatal("the second request is still held back after the first ended")
			}
		})
	}
}

// TestInitiateCombinedHeldRequestsEndWithConnection: a request held back
// while the request that carries message_3 is not answered ends when its
// connection closes, and the close of the connection of the first request
// ends the hold for requests on other connections, over UDP and TCP.
func TestInitiateCombinedHeldRequestsEndWithConnection(t *testing.T) {
	for _, tr := range parallelTransports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			srv, router := newServer(t, edhoccoap.ResponderConfig{
				Config: config(responderPeer, initiatorPeer, edhoc.Suite2),
			})
			arrived, other := dropFirstResource(t, router)
			dial := tr.start(t, router, srv.processor)
			clientProcessor := newProcessor(t)
			cc := dial(clientProcessor)
			clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Combined:  true,
			})
			require.NoError(t, err)

			// Both wait without a deadline of their own.
			first, held := make(chan error, 1), make(chan error, 1)
			go func() {
				_, getErr := cc.Get(context.Background(), "/resource")
				first <- getErr
			}()
			require.Eventually(t, func() bool { return arrived.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
			go func() {
				_, getErr := cc.Get(context.Background(), "/other")
				held <- getErr
			}()
			time.Sleep(100 * time.Millisecond)
			require.Zero(t, other.Load(), "the second request is held back while the first is not answered")

			closer, ok := cc.(interface{ Close() error })
			require.True(t, ok)
			require.NoError(t, closer.Close())
			for name, ch := range map[string]chan error{"first": first, "held": held} {
				select {
				case getErr := <-ch:
					require.Error(t, getErr, name)
				case <-time.After(5 * time.Second):
					t.Fatalf("the %s request did not end with its connection", name)
				}
			}

			// The Responder has the context from message_3 of the first
			// request.
			getCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			require.Equal(t, fmt.Sprintf("protected=true kid=%x", clientContext.SenderID()), getResource(getCtx, t, dial(clientProcessor)))
		})
	}
}

// pingPath is the path of the request the server sends to the client in
// TestInitiateCombinedHeldRequestDoesNotBlockReader.
const pingPath = "/ping"

// startWithClientRouter is tr.start of parallelTransports with clientRouter
// serving the requests the client receives.
func startWithClientRouter(t *testing.T, name string, router *mux.Router, processor *oscore.Processor, clientRouter *mux.Router) func(*oscore.Processor) testClient {
	t.Helper()
	if name == tcpName {
		return startTCPWith(t, router, processor,
			options.WithLimitClientParallelRequest(4), options.WithLimitClientEndpointParallelRequest(4),
			options.WithMux(clientRouter))
	}
	return startUDPWith(t, router, processor, false,
		options.WithLimitClientParallelRequest(4), options.WithLimitClientEndpointParallelRequest(4),
		options.WithTransmission(4, 2*time.Second, 4), options.WithMux(clientRouter))
}

// isPingOrWellKnownEDHOC accepts the requests to pingPath and those that
// oscore.IsWellKnownEDHOC accepts.
func isPingOrWellKnownEDHOC(request message.Message) bool {
	if oscore.IsWellKnownEDHOC(request) {
		return true
	}
	path, err := request.Options.Path()
	return err == nil && path == pingPath
}

// TestInitiateCombinedHeldRequestDoesNotBlockReader: a request held back
// while the request that carries message_3 is not answered, sent from a
// handler of the client, hands over the reader of received messages before
// it waits, so the response to the first request is still read, over UDP and
// TCP. Otherwise, over TCP, the held request would wait for a response that
// the blocked reader cannot deliver, until its context ends; a UDP client
// opens OSCORE responses as it receives them, before its handlers.
func TestInitiateCombinedHeldRequestDoesNotBlockReader(t *testing.T) {
	for _, tr := range parallelTransports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			// The server sends its request to the client without OSCORE: a
			// response or a request protected with the new context would show
			// the client that the server has the context, and end the hold.
			srv, router := newServerAllowing(t, edhoccoap.ResponderConfig{
				Config: config(responderPeer, initiatorPeer, edhoc.Suite2),
			}, isPingOrWellKnownEDHOC)
			// The server answers the first request to /resource late, and
			// meanwhile sends a request to the client over the connection.
			var resources atomic.Int32
			var answered, pingArrived atomic.Bool
			pinged := make(chan error, 1)
			router.Use(func(next mux.Handler) mux.Handler {
				return mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
					if path, err := r.Path(); err != nil || path != "/resource" || resources.Add(1) != 1 {
						next.ServeCOAP(w, r)
						return
					}
					conn := w.Conn()
					go func() {
						time.Sleep(100 * time.Millisecond)
						pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_, err := conn.Get(pingCtx, pingPath)
						pinged <- err
					}()
					time.Sleep(300 * time.Millisecond)
					if !pingArrived.Load() {
						t.Error("the client did not handle the server's request before the first request is answered")
					}
					answered.Store(true)
					next.ServeCOAP(w, r)
				})
			})
			router.HandleFunc("/other", func(w mux.ResponseWriter, r *mux.Message) {
				if !answered.Load() {
					t.Error("the request to /other is not held back until the first request is answered")
				}
				info, _ := oscore.RequestInfoFromContext(r.Context())
				if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(fmt.Sprintf("protected=%v kid=%x", info.Protected, info.RecipientID)))); err != nil {
					t.Errorf("set response: %v", err)
				}
			})

			// The client's handler sends a request with the new context, held
			// back until the first request is answered, on the reader.
			held := make(chan string, 1)
			clientRouter := mux.NewRouter()
			var cc testClient
			clientRouter.HandleFunc(pingPath, func(w mux.ResponseWriter, r *mux.Message) {
				if info, _ := oscore.RequestInfoFromContext(r.Context()); info.Protected {
					t.Error("the server's request is protected")
				}
				pingArrived.Store(true)
				heldCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				held <- getOther(heldCtx, cc)
				if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("pong"))); err != nil {
					t.Errorf("set response: %v", err)
				}
			})
			dial := startWithClientRouter(t, tr.name, router, srv.processor, clientRouter)
			clientProcessor := newProcessorAllowing(t, nil, isPingOrWellKnownEDHOC)
			cc = dial(clientProcessor)
			clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
				Combined:  true,
			})
			require.NoError(t, err)

			want := fmt.Sprintf("protected=true kid=%x", clientContext.SenderID())
			start := time.Now()
			require.Equal(t, want, getResource(ctx, t, cc))
			require.Less(t, time.Since(start), 2*time.Second, "the response to the first request is read while the held request waits")
			select {
			case got := <-held:
				require.Equal(t, want, got)
			case <-time.After(5 * time.Second):
				t.Fatal("the held request did not complete")
			}
			select {
			case err := <-pinged:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the client did not answer the server's request")
			}
		})
	}
}
