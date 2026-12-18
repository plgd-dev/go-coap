package udp

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// A request carrying an active observation token is not a notification: it
// must neither reach the observe callback nor end the observation. The
// ACK-carried request acknowledges no pending Block2 block, so it is ignored
// (RFC 7252 §4.2) also with legacy ACK Block2 continuations enabled; the
// observation must survive either way.
func TestClientObservationSurvivesAckCarriedBlock2RequestWithSameToken(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		testClientObservationSurvivesAckCarriedBlock2RequestWithSameToken(t)
	})
	t.Run("legacy ACK Block2 continuation", func(t *testing.T) {
		testClientObservationSurvivesAckCarriedBlock2RequestWithSameToken(t, options.WithLegacyACKBlock2Continuation())
	})
}

func testClientObservationSurvivesAckCarriedBlock2RequestWithSameToken(t *testing.T, opts ...Option) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	cc, err := Dial(peer.LocalAddr().String(), opts...)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()
	clientAddr, ok := cc.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)

	send := func(typ message.Type, mid int32, code codes.Code, token message.Token, setup func(*pool.Message)) {
		m := pool.NewMessage(context.Background())
		m.SetType(typ)
		m.SetMessageID(mid)
		m.SetCode(code)
		m.SetToken(token)
		setup(m)
		data, errM := m.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		_, errW := peer.WriteToUDP(data, clientAddr)
		require.NoError(t, errW)
	}

	notifications := make(chan string, 4)
	type observeResult struct {
		canceled func() bool
		err      error
	}
	observed := make(chan observeResult, 1)
	go func() {
		obs, errO := cc.Observe(context.Background(), "/obs", func(r *pool.Message) {
			body, _ := r.ReadBody()
			notifications <- string(body)
		})
		if errO != nil {
			observed <- observeResult{err: errO}
			return
		}
		observed <- observeResult{canceled: obs.Canceled}
	}()

	require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 1500)
	n, _, err := peer.ReadFromUDP(buf)
	require.NoError(t, err)
	registration := pool.NewMessage(context.Background())
	_, err = registration.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	token := registration.Token()

	send(message.Acknowledgement, registration.MessageID(), codes.Content, token, func(m *pool.Message) {
		m.SetObserve(2)
		m.SetBody(bytes.NewReader([]byte("first")))
	})
	res := <-observed
	require.NoError(t, res.err)
	require.Equal(t, "first", <-notifications)

	send(message.Acknowledgement, 0x7001, codes.GET, token, func(m *pool.Message) {
		m.SetOptionUint32(message.Block2, 0x16) // NUM=1, SZX=6
	})
	send(message.NonConfirmable, 0x7002, codes.Content, token, func(m *pool.Message) {
		m.SetObserve(3)
		m.SetBody(bytes.NewReader([]byte("second")))
	})

	select {
	case got := <-notifications:
		require.Equal(t, "second", got, "the request must not be delivered as a notification")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "observation ended by a request sharing its token")
	}
	require.False(t, res.canceled())
}
