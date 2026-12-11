package udp_test

import (
	"bytes"
	"context"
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

// The observer of a FETCH resource gets the whole body of each notification
// sent in blocks: it fetches the rest of a notification with Block2
// continuations (RFC 7959 section 2.6), whose responses are not notifications.
func TestFetchObserveNotificationInBlocksReachesTheObserverWhole(t *testing.T) {
	query := []byte(`{"q":1}`)
	registration := bytes.Repeat([]byte{'A'}, 40)
	notification := bytes.Repeat([]byte{'B'}, 40)

	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	notify := make(chan func(), 1)
	sd := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			obs, errO := r.Options().Observe()
			if r.Code() != codes.FETCH || errO != nil || obs != 0 || isBlock2Continuation(r) {
				return
			}
			cc := w.Conn()
			token := append(message.Token(nil), r.Token()...)
			select {
			case notify <- func() {
				msg := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(msg)
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetContentFormat(message.TextPlain)
				msg.SetObserve(3)
				msg.SetBody(bytes.NewReader(notification))
				assert.NoError(t, cc.WriteMessage(msg))
			}:
			default:
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(registration),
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
	bodies := make(chan []byte, 8)
	obs, err := cc.DoObserve(req, func(r *pool.Message) {
		body, errR := r.ReadBody()
		assert.NoError(t, errR)
		bodies <- body
	})
	require.NoError(t, err)
	defer func() {
		cancelCtx, cancelCancel := context.WithTimeout(context.Background(), time.Second)
		defer cancelCancel()
		_ = obs.Cancel(cancelCtx)
	}()

	receive := func() []byte {
		select {
		case body := <-bodies:
			return body
		case <-ctx.Done():
			require.FailNow(t, "no notification")
			return nil
		}
	}
	require.Equal(t, registration, receive())
	(<-notify)()
	require.Equal(t, notification, receive())
}

func isBlock2Continuation(r *pool.Message) bool {
	block, err := r.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	_, num, _, err := blockwise.DecodeBlockOption(block)
	return err == nil && num > 0
}
