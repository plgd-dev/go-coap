package tcp

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noResponseSuccess is the No-Response value that suppresses 2.xx responses
// (RFC 7967 §2.1).
const noResponseSuccess = 2

// A response that the No-Response option suppresses after the handler set
// another response sends nothing over TCP, also when the handler modifies the
// message afterwards.
func TestServerNoResponseDiscardsEarlierResponse(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	s := NewServer(
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			path, errH := r.Path()
			if errH == nil && path == "/ping" {
				errH = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("pong")))
			} else if errH == nil {
				errH = respondThenSuppress(w, path == "/observe")
			}
			assert.NoError(t, errH)
		}),
	)
	var wg sync.WaitGroup
	defer func() {
		s.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = conn.Close()
	}()
	c := &rawTCPClient{t: t, conn: conn}
	csm := pool.NewMessage(ctx)
	csm.SetCode(codes.CSM)
	c.write(csm)

	var token byte
	send := func(path string, opts ...message.Option) message.Token {
		token++
		req := pool.NewMessage(ctx)
		req.SetCode(codes.GET)
		req.SetToken(message.Token{token})
		require.NoError(t, req.SetPath(path))
		for _, o := range opts {
			req.AddOptionUint32(o.ID, uint32(o.Value[0]))
		}
		c.write(req)
		return req.Token()
	}
	noResponse := message.Option{ID: message.NoResponse, Value: []byte{noResponseSuccess}}
	for _, path := range []string{"/a", "/observe"} {
		send(path, noResponse)
		// Messages over TCP are ordered, so the first one the server sends
		// after the suppressed response answers the next request.
		ping := send("/ping")
		resp := c.read(ctx)
		require.Equal(t, ping, resp.Token(), "%v: got %v", path, resp)
		require.Equal(t, codes.Content, resp.Code())
	}
}

// respondThenSuppress sets a response, then one that the No-Response option
// suppresses, and with observe modifies the message afterwards.
func respondThenSuppress(w *responsewriter.ResponseWriter[*client.Conn], observe bool) error {
	if err := w.SetResponse(codes.NotFound, message.TextPlain, bytes.NewReader([]byte("earlier")), message.Option{ID: message.ETag, Value: []byte{1}}); err != nil {
		return err
	}
	if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("suppressed"))); err == nil {
		return errors.New("response not suppressed")
	}
	if observe {
		w.Message().SetObserve(5)
	}
	return nil
}
