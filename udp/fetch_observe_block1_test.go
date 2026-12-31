package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A FETCH Observe registration whose body is sent in Block1 blocks is
// reassembled and handed to the handler once, which registers the
// observation (RFC 7959 section 2.3 and 2.5, RFC 8132 section 2.4).
func TestFetchObserveRegistrationInBlock1BlocksIsRegistered(t *testing.T) {
	query := bytes.Repeat([]byte("q"), 50)
	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	var handled sync.Mutex
	var queries [][]byte
	sd := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			obs, errO := r.Options().Observe()
			if r.Code() != codes.FETCH || errO != nil || obs > 1 {
				return
			}
			body, errR := r.ReadBody()
			if errR != nil {
				t.Errorf("read request body: %v", errR)
				return
			}
			handled.Lock()
			queries = append(queries, body)
			handled.Unlock()
			if obs == 1 {
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("deregistered"))))
				return
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("registered")),
				message.Option{ID: message.Observe, Value: []byte{2}}))
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		wg.Wait()
	}()

	cc, err := udp.Dial(ld.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader(query))
	bodies := make(chan string, 8)
	obs, err := cc.DoObserve(req, func(r *pool.Message) {
		body, errR := r.ReadBody()
		if errR != nil {
			t.Errorf("read response body: %v", errR)
		}
		bodies <- r.Code().String() + ":" + string(body)
	})
	require.NoError(t, err)
	select {
	case body := <-bodies:
		require.Equal(t, "Content:registered", body)
	case <-ctx.Done():
		require.FailNow(t, "no registration response")
	}
	require.False(t, obs.Canceled())
	handled.Lock()
	require.Equal(t, [][]byte{query}, queries)
	handled.Unlock()

	// The deregistration repeats the body in blocks with the same token.
	require.NoError(t, obs.Cancel(ctx))
	handled.Lock()
	defer handled.Unlock()
	require.Equal(t, [][]byte{query, query}, queries)
}

// The registration of a body sent in blocks may go on after DoObserve returned,
// when the caller already uses its body for other data.
func TestDoObserveDoesNotReadBodyAfterReturn(t *testing.T) {
	for _, test := range []struct {
		name   string
		answer func(mid []byte) []byte
	}{
		{name: "2.05 with Observe", answer: func(mid []byte) []byte { return []byte{0x61, 0x45, mid[0], mid[1], 1, 0x61, 1} }},
		{name: "4.04 with Observe", answer: func(mid []byte) []byte { return []byte{0x61, 0x84, mid[0], mid[1], 1, 0x61, 1} }},
		{name: "Reset", answer: func(mid []byte) []byte { return []byte{0x70, 0, mid[0], mid[1]} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer func() { _ = peer.Close() }()
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
			cc, err := udp.Dial(peer.LocalAddr().String())
			require.NoError(t, err)
			defer func() {
				_ = cc.Close()
				<-cc.Done()
			}()

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			body := bytes.Repeat([]byte("A"), 2000)
			req, err := cc.NewFetchRequest(ctx, "/obs", message.AppJSON, bytes.NewReader(body))
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetObserve(0)
			req.SetToken(message.Token{1})
			go func() {
				block0 := make([]byte, 2048)
				_, errR := peer.Read(block0)
				assert.NoError(t, errR)
				_, errW := peer.WriteTo(test.answer(block0[2:4]), cc.LocalAddr())
				assert.NoError(t, errW)
			}()
			_, _ = cc.DoObserve(req, func(*pool.Message) {})
			copy(body, bytes.Repeat([]byte("B"), len(body)))

			_, err = peer.WriteTo([]byte{0x51, 0x5f, 0, 1, 1, 0xd1, 14, 0x0e}, cc.LocalAddr()) // NON 2.31, Block1 0/1/1024
			require.NoError(t, err)
			block1 := make([]byte, 2048)
			n, err := peer.Read(block1)
			require.NoError(t, err)
			require.True(t, bytes.HasSuffix(block1[:n], bytes.Repeat([]byte("A"), 2000-1024)))
		})
	}
}
