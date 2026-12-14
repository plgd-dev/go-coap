package udp

import (
	"bytes"
	"errors"
	"net"
	"os"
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
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A response that the No-Response option suppresses after the handler set
// another response discards that response: a Confirmable request, and its
// retransmission, get only an Empty Acknowledgement, and a Non-confirmable
// request gets nothing. The same holds when the handler modifies the message
// afterwards.
func TestServerNoResponseDiscardsEarlierResponse(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled sync.Map
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, errH := r.Path()
		n, _ := handled.LoadOrStore(path, new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		if errH == nil {
			errH = respondThenSuppress(w, path == "/observe" || path == "/non-observe")
		}
		assert.NoError(t, errH)
	}))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.Serve(l)
	}()
	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		_ = conn.Close()
		s.Stop()
		wg.Wait()
		_ = l.Close()
	}()

	write := func(typ message.Type, mid int32, path string) {
		buf := make([]byte, 256)
		n, errE := coder.DefaultCoder.Encode(message.Message{
			Code:      codes.GET,
			Type:      typ,
			MessageID: mid,
			Token:     message.Token{byte(mid)},
			Options: message.Options{
				{ID: message.URIPath, Value: []byte(path[1:])},
				// No-Response 2 suppresses 2.xx responses (RFC 7967 §2.1).
				{ID: message.NoResponse, Value: []byte{2}},
			},
		}, buf)
		require.NoError(t, errE)
		_, errE = conn.Write(buf[:n])
		require.NoError(t, errE)
	}
	read := func(timeout time.Duration) ([]byte, error) {
		buf := make([]byte, 2048)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(timeout)))
		n, errR := conn.Read(buf)
		return buf[:n], errR
	}
	emptyAck := func(mid int32) []byte {
		buf := make([]byte, 16)
		n, errE := coder.DefaultCoder.Encode(message.Message{Type: message.Acknowledgement, MessageID: mid}, buf)
		require.NoError(t, errE)
		return buf[:n]
	}

	var mid int32
	for _, path := range []string{"/con", "/observe"} {
		mid++
		write(message.Confirmable, mid, path)
		data, errR := read(5 * time.Second)
		require.NoError(t, errR)
		require.Equal(t, emptyAck(mid), data, path)
		// The retransmission is answered from the cache with the same ACK.
		write(message.Confirmable, mid, path)
		data, errR = read(5 * time.Second)
		require.NoError(t, errR)
		require.Equal(t, emptyAck(mid), data, path)
		n, ok := handled.Load(path)
		require.True(t, ok)
		require.Equal(t, int32(1), n.(*atomic.Int32).Load(), path)
	}

	for _, path := range []string{"/non", "/non-observe"} {
		mid++
		write(message.NonConfirmable, mid, path)
		data, errR := read(300 * time.Millisecond)
		require.ErrorIs(t, errR, os.ErrDeadlineExceeded, "%v: got %x", path, data)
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
