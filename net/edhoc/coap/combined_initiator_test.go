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
			clientProcessor := newProcessor(t, nil)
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
				clientProcessor := newProcessor(t, nil)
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
			clientProcessor := newProcessor(t, nil)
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
		Processor: newProcessor(t, nil),
		Combined:  true,
		Message4:  true,
	})
	require.ErrorContains(t, err, "Combined cannot be used with Message4")
}

// TestInitiateCombinedObserveCancelRejected: when the first request protected
// with a combined context is the cancellation of an observation registered
// with an earlier context, an unprotected error to it ends the new context,
// over UDP and TCP, so no request is left with a context whose message_3 is
// spent.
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
			clientProcessor := newProcessor(t, nil)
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
			// is the first request of the new context.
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
			_ = obs.Cancel(cancelCtx)
			require.Eventually(t, func() bool { return !clientProcessor.HasRecipientID(combined.RecipientID()) },
				2*time.Second, 10*time.Millisecond, "the context whose message_3 the rejected cancellation carried is removed")
		})
	}
}
