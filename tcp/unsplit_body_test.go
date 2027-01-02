package tcp

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	coapClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

const unsplitLimit = 2048

// startUnsplitServer starts a server that answers with a body of the size that
// its path asks for, and returns its address and the errors it reports.
func startUnsplitServer(t *testing.T, opts ...server.Option) (string, <-chan error) {
	t.Helper()
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	errs := make(chan error, 16)
	opts = append([]server.Option{
		options.WithErrors(func(err error) { errs <- err }),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			size := unsplitLimit
			if path, _ := r.Path(); path == "/over" {
				size++
			}
			if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, size))); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}),
	}, opts...)
	s := NewServer(opts...)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
		_ = l.Close()
	})
	return l.Addr().String(), errs
}

// A response over the limit is not sent whole to a peer that did not announce
// Block-Wise-Transfer: the peer gets 5.00 and the connection goes on.
func TestUnsplitResponseOverLimitIsRefused(t *testing.T) {
	get := func(t *testing.T, c *rawTCPClient, path string, block2 bool) *pool.Message {
		t.Helper()
		req := pool.NewMessage(t.Context())
		require.NoError(t, req.SetupGet(path, message.Token{1}))
		if block2 {
			value, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
			require.NoError(t, err)
			req.SetOptionUint32(message.Block2, value)
		}
		c.write(req)
		return c.read(t.Context())
	}
	requireBody := func(t *testing.T, resp *pool.Message, code codes.Code, size int) {
		t.Helper()
		body, err := resp.ReadBody()
		require.NoError(t, err)
		require.Equal(t, code, resp.Code())
		require.Len(t, body, size)
	}
	dial := func(t *testing.T, addr string, announce bool) *rawTCPClient {
		t.Helper()
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		c := &rawTCPClient{t: t, conn: conn}
		csm := pool.NewMessage(t.Context())
		csm.SetCode(codes.CSM)
		if announce {
			csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
		}
		c.write(csm)
		return c
	}
	limit := options.WithMaxUnsplitBodySize(unsplitLimit)

	t.Run("no limit", func(t *testing.T) {
		addr, _ := startUnsplitServer(t)
		requireBody(t, get(t, dial(t, addr, false), "/over", false), codes.Content, unsplitLimit+1)
	})
	t.Run("not announced", func(t *testing.T) {
		addr, errs := startUnsplitServer(t, limit)
		c := dial(t, addr, false)
		requireBody(t, get(t, c, "/over", false), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
		requireBody(t, get(t, c, "/fits", false), codes.Content, unsplitLimit)
		require.Empty(t, errs)
	})
	t.Run("blocks over the limit", func(t *testing.T) {
		// The limit is for whole bodies, not for the blocks a peer asks for.
		addr, errs := startUnsplitServer(t, options.WithMaxUnsplitBodySize(512))
		requireBody(t, get(t, dial(t, addr, false), "/over", true), codes.Content, 1024)
		require.Empty(t, errs)
	})
	t.Run("Block1 in the response", func(t *testing.T) {
		// Block1 of a response tells nothing about its own body.
		addr, errs := startUnsplitServer(t, limit, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, unsplitLimit+1)),
				message.Option{ID: message.Block1, Value: []byte{6}})
		}))
		requireBody(t, get(t, dial(t, addr, false), "/", false), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
	})
	t.Run("announced while the handler runs", func(t *testing.T) {
		// Block-wise did not take the request, so it does not split the response.
		// That holds also when a processor replaces the context of the request.
		// The first CSM announces nothing, a later one does.
		handling, announced := make(chan struct{}), make(chan struct{}, 2)
		addr, errs := startUnsplitServer(t, limit,
			options.WithOnNewConn(func(cc *client.Conn) {
				cc.SetTCPSignalReceivedHandler(func(code codes.Code) {
					if code == codes.CSM {
						announced <- struct{}{}
					}
				})
			}),
			options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				close(handling)
				<-announced
				_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, unsplitLimit+1)))
			}),
			options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
				cc.ProcessReceivedMessageWithHandler(r, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					r.SetContext(context.Background())
					handler(w, r)
				})
			}))
		c := dial(t, addr, false)
		<-announced
		req := pool.NewMessage(t.Context())
		require.NoError(t, req.SetupGet("/", message.Token{1}))
		c.write(req)
		<-handling
		csm := pool.NewMessage(t.Context())
		csm.SetCode(codes.CSM)
		csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
		c.write(csm)
		requireBody(t, c.read(t.Context()), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
	})
	t.Run("handler of a processor", func(t *testing.T) {
		// The processor replaces the response that the connection prepared.
		addr, errs := startUnsplitServer(t, limit,
			options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, _ config.HandlerFunc[*client.Conn]) {
				cc.ProcessReceivedMessageWithHandler(r, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, unsplitLimit+1)))
				})
			}))
		requireBody(t, get(t, dial(t, addr, false), "/", false), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
	})
	t.Run("context replaced", func(t *testing.T) {
		// A processor may drop the context of the request.
		for name, opts := range map[string][]server.Option{"limit": {limit}, "no limit": nil} {
			addr, errs := startUnsplitServer(t, append(opts,
				options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
					r.SetContext(nil) //nolint:staticcheck
					cc.ProcessReceivedMessageWithHandler(r, handler)
				}))...)
			c := dial(t, addr, false)
			requireBody(t, get(t, c, "/fits", false), codes.Content, unsplitLimit)
			if name == "no limit" {
				requireBody(t, get(t, c, "/over", false), codes.Content, unsplitLimit+1)
				continue
			}
			requireBody(t, get(t, c, "/over", false), codes.InternalServerError, 0)
			require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
		}
	})
	t.Run("handler of a processor, announced", func(t *testing.T) {
		// Nothing splits the response, although the peer announced blocks. One
		// that fits in a block need not be split.
		addr, errs := startUnsplitServer(t, options.WithMaxUnsplitBodySize(512),
			options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, _ config.HandlerFunc[*client.Conn]) {
				cc.ProcessReceivedMessageWithHandler(r, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					size := 1024
					if path, _ := r.Path(); path == "/over" {
						size++
					}
					_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, size)))
				})
			}))
		c := dial(t, addr, true)
		requireBody(t, get(t, c, "/fits", false), codes.Content, 1024)
		requireBody(t, get(t, c, "/over", false), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
	})
	t.Run("nothing to send", func(t *testing.T) {
		// A message without a response code is not written, whatever its body.
		addr, errs := startUnsplitServer(t, limit, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if path, _ := r.Path(); path == "/fits" {
				_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, unsplitLimit)))
				return
			}
			w.Message().SetBody(bytes.NewReader(make([]byte, unsplitLimit+1)))
		}))
		c := dial(t, addr, false)
		req := pool.NewMessage(t.Context())
		require.NoError(t, req.SetupGet("/over", message.Token{2}))
		c.write(req)
		requireBody(t, get(t, c, "/fits", false), codes.Content, unsplitLimit)
		require.Empty(t, errs)
	})
	t.Run("announced", func(t *testing.T) {
		addr, errs := startUnsplitServer(t, limit)
		requireBody(t, get(t, dial(t, addr, true), "/over", false), codes.Content, 1024)
		require.Empty(t, errs)
	})
	t.Run("block-wise disabled", func(t *testing.T) {
		addr, errs := startUnsplitServer(t, limit, options.WithBlockwise(false, blockwise.SZX1024, time.Second))
		requireBody(t, get(t, dial(t, addr, true), "/over", false), codes.InternalServerError, 0)
		require.ErrorIs(t, <-errs, blockwise.ErrRequestEntityTooLarge)
	})
}

// A request, or a message written with WriteMessage, over the limit is not sent
// to a peer that did not announce Block-Wise-Transfer.
func TestUnsplitRequestOverLimitIsNotSent(t *testing.T) {
	addr, _ := startUnsplitServer(t)
	cc, err := Dial(addr, options.WithMaxUnsplitBodySize(unsplitLimit))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	requireNotSent := func(err error) {
		t.Helper()
		require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
		var notSent *coapClient.RequestNotSentError
		require.ErrorAs(t, err, &notSent)
	}
	over := bytes.NewReader(make([]byte, unsplitLimit+1))
	_, err = cc.Post(ctx, "/", message.AppOctets, over)
	requireNotSent(err)

	msg := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(msg)
	require.NoError(t, msg.SetupPost("/", message.Token{2}, message.AppOctets, over))
	requireNotSent(cc.WriteMessage(msg))
	// Block2 of a request tells nothing about its own body.
	msg.SetOptionUint32(message.Block2, 6)
	requireNotSent(cc.WriteMessage(msg))

	resp, err := cc.Post(ctx, "/", message.AppOctets, bytes.NewReader(make([]byte, unsplitLimit)))
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
}
