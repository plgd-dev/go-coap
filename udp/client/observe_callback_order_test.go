package client_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConnObserveCallbackWaitingForResponseKeepsOrder checks that an Observe
// callback can wait for a response while the server sends further
// notifications: the response is processed, and the callbacks for the later
// notifications neither overlap the waiting callback nor run out of order.
func TestConnObserveCallbackWaitingForResponseKeepsOrder(t *testing.T) {
	for _, tt := range []struct {
		name string
		// wait sends a request from the first callback and waits for its response.
		wait func(ctx context.Context, cc *client.Conn) error
	}{
		{name: "get", wait: func(ctx context.Context, cc *client.Conn) error {
			resp, err := cc.Get(ctx, "/other")
			if err == nil {
				cc.ReleaseMessage(resp)
			}
			return err
		}},
		{name: "observe", wait: func(ctx context.Context, cc *client.Conn) error {
			// Closing the connection ends the observation.
			_, err := cc.Observe(ctx, "/other", func(*pool.Message) {
				// no-op
			})
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnObserveCallbackWaitingForResponseKeepsOrder(t, tt.wait)
		})
	}
}

func testConnObserveCallbackWaitingForResponseKeepsOrder(t *testing.T, wait func(ctx context.Context, cc *client.Conn) error) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	var observeToken atomic.Value
	serverErrs := make(chan error, 4)
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, errP := r.Path()
		if errP != nil {
			serverErrs <- errP
			return
		}
		if path == testObservePath {
			observeToken.Store(r.Token())
			errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("1")))
			if errS == nil {
				w.Message().SetObserve(1)
			}
			if errS != nil {
				serverErrs <- errS
			}
			return
		}
		// The callback waits for this response: send notifications 2 and 3
		// before it.
		token, _ := observeToken.Load().(message.Token)
		for _, seq := range []uint32{2, 3} {
			notification := w.Conn().AcquireMessage(r.Context())
			notification.SetCode(codes.Content)
			notification.SetType(message.NonConfirmable)
			notification.SetMessageID(w.Conn().GetMessageID())
			notification.SetToken(token)
			notification.SetObserve(seq)
			notification.SetContentFormat(message.TextPlain)
			notification.SetBody(bytes.NewReader([]byte{byte('0' + seq)}))
			errW := w.Conn().WriteMessage(notification)
			w.Conn().ReleaseMessage(notification)
			if errW != nil {
				serverErrs <- errW
				return
			}
		}
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("other")))
		if errS == nil && r.HasOption(message.Observe) {
			w.Message().SetObserve(1)
		}
		if errS != nil {
			serverErrs <- errS
		}
	}))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var running atomic.Int32
	var mutex sync.Mutex
	var seen []uint32
	overlapped := atomic.Bool{}
	waitErr := make(chan error, 1)
	last := make(chan struct{})
	_, err = cc.Observe(ctx, testObservePath, func(n *pool.Message) {
		if running.Add(1) != 1 {
			overlapped.Store(true)
		}
		defer running.Add(-1)
		seq, errO := n.Observe()
		if errO != nil {
			return
		}
		mutex.Lock()
		seen = append(seen, seq)
		mutex.Unlock()
		switch seq {
		case 1:
			waitErr <- wait(ctx, cc)
		case 3:
			close(last)
		}
	})
	require.NoError(t, err)

	select {
	case errW := <-waitErr:
		require.NoError(t, errW)
	case <-ctx.Done():
		require.FailNow(t, "the callback did not receive its response")
	}
	select {
	case <-last:
	case <-ctx.Done():
		require.FailNow(t, "the last notification was not delivered")
	}
	require.False(t, overlapped.Load(), "Observe callbacks overlapped")
	mutex.Lock()
	defer mutex.Unlock()
	// Notification 2 is superseded by notification 3 when both arrive before
	// the first callback returns; the response can be processed before
	// notification 3 is, and then notification 2 is delivered first. Either
	// way the callbacks run in order.
	if len(seen) == 3 {
		require.Equal(t, []uint32{1, 2, 3}, seen)
	} else {
		require.Equal(t, []uint32{1, 3}, seen)
	}
	require.Empty(t, serverErrs)
}

// TestConnObserveAcknowledgesNotificationBeforeKeptCallbacks checks that the
// acknowledgement of a confirmable notification is sent once its own callback
// returns, without waiting for the callback of a notification kept meanwhile:
// otherwise the server could retransmit it until it gives up on the client
// (RFC 7641, Section 4.5).
func TestConnObserveAcknowledgesNotificationBeforeKeptCallbacks(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	require.NoError(t, conn.SetDeadline(deadline))

	var peer *net.UDPAddr
	read := func() *pool.Message {
		buf := make([]byte, 1500)
		n, addr, errR := conn.ReadFromUDP(buf)
		require.NoError(t, errR)
		peer = addr
		msg := pool.NewMessage(context.Background())
		_, errR = msg.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, errR)
		return msg
	}
	write := func(msg *pool.Message) {
		data, errM := msg.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		_, errM = conn.WriteToUDP(data, peer)
		require.NoError(t, errM)
	}
	// respond answers req: piggybacked if it is confirmable.
	respond := func(req *pool.Message, observe int64) {
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		if req.Type() == message.Confirmable {
			resp.SetType(message.Acknowledgement)
			resp.SetMessageID(req.MessageID())
		} else {
			resp.SetType(message.NonConfirmable)
			resp.SetMessageID(int32(uint16(req.MessageID() + 100)))
		}
		if observe >= 0 {
			resp.SetObserve(uint32(observe))
		}
		write(resp)
	}
	notify := func(token message.Token, messageID int32, observe uint32) {
		n := pool.NewMessage(context.Background())
		n.SetCode(codes.Content)
		n.SetType(message.Confirmable)
		n.SetMessageID(messageID)
		n.SetToken(token)
		n.SetObserve(observe)
		write(n)
	}
	requireAck := func(messageID int32) {
		ack := read()
		require.Equal(t, message.Acknowledgement, ack.Type())
		require.Equal(t, codes.Empty, ack.Code())
		require.Equal(t, messageID, ack.MessageID())
	}

	cc, err := udp.Dial(conn.LocalAddr().String())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

	waiting := make(chan struct{})
	waitErr := make(chan error, 1)
	thirdStarted := make(chan struct{})
	releaseThird := make(chan struct{})
	registered := make(chan error, 1)
	go func() {
		_, errO := cc.Observe(ctx, "/obs", func(n *pool.Message) {
			seq, errS := n.Observe()
			if errS != nil {
				return
			}
			switch seq {
			case 2:
				// Waiting for a response lets the client dispatch
				// notification 3 while this callback runs.
				close(waiting)
				resp, errG := cc.Get(ctx, "/wait")
				if errG == nil {
					cc.ReleaseMessage(resp)
				}
				waitErr <- errG
			case 3:
				close(thirdStarted)
				select {
				case <-releaseThird:
				case <-ctx.Done():
				}
			}
		})
		registered <- errO
	}()

	registration := read()
	token := registration.Token()
	respond(registration, 1)
	require.NoError(t, <-registered)

	const firstMID, secondMID = 1000, 1001
	notify(token, firstMID, 2)
	select {
	case <-waiting:
	case <-ctx.Done():
		require.FailNow(t, "notification 2 was not delivered")
	}
	get := read()
	require.Equal(t, codes.GET, get.Code())
	// Notification 3 arrives while the callback of notification 2 runs: it
	// is kept and acknowledged at once.
	notify(token, secondMID, 3)
	requireAck(secondMID)
	respond(get, -1)
	require.NoError(t, <-waitErr)
	select {
	case <-thirdStarted:
	case <-ctx.Done():
		require.FailNow(t, "the kept notification was not delivered")
	}
	// Notification 2 is acknowledged while the callback of notification 3
	// still runs.
	requireAck(firstMID)
	close(releaseThird)
}
