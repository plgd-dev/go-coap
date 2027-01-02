package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	coapClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// useAllMessageIDs uses each message ID of cc once.
func useAllMessageIDs(cc interface{ GetMessageID() int32 }) {
	for range 1 << 16 {
		cc.GetMessageID()
	}
}

func startMessageIDServer(t *testing.T, handler mux.HandlerFunc, opts ...udpServer.Option) string {
	l, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(append([]udpServer.Option{options.WithMux(handler)}, opts...)...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(l)
	}()
	t.Cleanup(func() {
		s.Stop()
		<-done
		_ = l.Close()
	})
	return l.LocalAddr().String()
}

func dialMessageIDs(t *testing.T, addr string, opts ...udp.Option) *client.Conn {
	cc, err := udp.Dial(addr, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func requireMessageIDsInUse(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, client.ErrMessageIDsInUse)
	var notSent *coapClient.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
}

// A message that would repeat a message ID within the exchange lifetime is not
// sent, as the peer would take it for a duplicate (RFC 7252 section 4.4).
func TestMessageIDIsNotReusedEarly(t *testing.T) {
	handled := make(chan struct{}, 8)
	addr := startMessageIDServer(t, func(w mux.ResponseWriter, _ *mux.Message) {
		handled <- struct{}{}
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cc := dialMessageIDs(t, addr)
	useAllMessageIDs(cc)
	_, err := cc.Get(ctx, "/a")
	requireMessageIDsInUse(t, err)
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		req, errR := cc.NewGetRequest(ctx, "/a")
		require.NoError(t, errR)
		req.SetType(typ)
		requireMessageIDsInUse(t, cc.WriteMessage(req))
		if typ == message.NonConfirmable {
			requireMessageIDsInUse(t, cc.WriteMulticastMessage(req, &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: 5683}))
		}
		cc.ReleaseMessage(req)
	}
	require.Empty(t, handled)
	require.NoError(t, cc.Context().Err())

	// A ping is sent and answered nevertheless.
	require.NoError(t, cc.Ping(ctx))

	// An ID that the application chose is its own business.
	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetMessageID(1)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	cc.ReleaseMessage(resp)

	reusing := dialMessageIDs(t, addr, options.WithMessageIDReuse())
	useAllMessageIDs(reusing)
	resp, err = reusing.Get(ctx, "/a")
	require.NoError(t, err)
	reusing.ReleaseMessage(resp)
}

// A transfer in blocks fails at once when there is no message ID for its next
// block, and the connection stays open.
func TestMessageIDsInUseEndTransfer(t *testing.T) {
	body := bytes.Repeat([]byte{1}, 4096)
	for _, upload := range []bool{false, true} {
		name := map[bool]string{false: "download", true: "upload"}[upload]
		t.Run(name, func(t *testing.T) {
			var cc *client.Conn
			var blocks atomic.Int32
			addr := startMessageIDServer(t, func(w mux.ResponseWriter, _ *mux.Message) {
				useAllMessageIDs(cc)
				_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body))
			}, options.WithProcessReceivedMessageFunc(func(r *pool.Message, sc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
				if r.HasOption(message.Block1) {
					blocks.Add(1)
					useAllMessageIDs(cc)
				}
				sc.ProcessReceivedMessageWithHandler(r, handler)
			}))
			cc = dialMessageIDs(t, addr)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			if upload {
				_, err = cc.Put(ctx, "/a", message.AppOctets, bytes.NewReader(body))
				require.Equal(t, int32(1), blocks.Load(), "the upload ends after its first block")
			} else {
				_, err = cc.Get(ctx, "/a")
			}
			require.ErrorIs(t, err, client.ErrMessageIDsInUse)
			require.NoError(t, cc.Context().Err())
		})
	}
}

// A message that a processor sets in place of the one of the handler, without a
// message ID, is sent when it is a reply. A request is not sent. The connection
// stays open.
func TestMessageIDsInUseProcessorReplacesMessage(t *testing.T) {
	for _, code := range []codes.Code{codes.Content, codes.GET} {
		t.Run(code.String(), func(t *testing.T) {
			var server atomic.Pointer[client.Conn]
			failed := make(chan error, 1)
			addr := startMessageIDServer(t, func(w mux.ResponseWriter, _ *mux.Message) {
				_ = w.SetResponse(codes.Content, message.TextPlain, nil)
			}, options.WithProcessReceivedMessageFunc(func(r *pool.Message, sc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
				server.Store(sc)
				sc.ProcessReceivedMessageWithHandler(r, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					handler(w, r)
					useAllMessageIDs(sc)
					m := sc.AcquireMessage(sc.Context())
					m.SetCode(code)
					m.SetToken(r.Token())
					m.SetType(message.NonConfirmable)
					w.SetMessage(m)
				})
			}), options.WithErrors(func(err error) {
				select {
				case failed <- err:
				default:
				}
			}))
			cc := dialMessageIDs(t, addr)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := cc.NewGetRequest(ctx, "/a")
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetType(message.NonConfirmable)
			if code == codes.Content {
				resp, errD := cc.Do(req)
				require.NoError(t, errD)
				cc.ReleaseMessage(resp)
			} else {
				require.NoError(t, cc.WriteMessage(req))
				select {
				case err = <-failed:
				case <-ctx.Done():
					err = ctx.Err()
				}
				require.ErrorIs(t, err, client.ErrMessageIDsInUse)
			}
			require.NoError(t, server.Load().Context().Err())
		})
	}
}

// A response to a Non-confirmable request, which has a message ID of the server,
// is sent also when the server has no unused one.
func TestMessageIDsInUseDoNotStopResponse(t *testing.T) {
	addr := startMessageIDServer(t, func(w mux.ResponseWriter, _ *mux.Message) {
		cc, ok := w.Conn().(interface{ GetMessageID() int32 })
		require.True(t, ok)
		useAllMessageIDs(cc)
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	})
	cc := dialMessageIDs(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 2 {
		req, err := cc.NewGetRequest(ctx, "/a")
		require.NoError(t, err)
		req.SetType(message.NonConfirmable)
		resp, err := cc.Do(req)
		require.NoError(t, err)
		require.Equal(t, codes.Content, resp.Code())
		cc.ReleaseMessage(resp)
		cc.ReleaseMessage(req)
	}
}
