package dtls_test

import (
	"context"
	"net"
	"testing"
	"time"

	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A DTLS connection retransmits like a UDP one: when the ACK timeout ends (RFC
// 7252 §4.2), not at the next 4 s tick of the default periodic runner.
func TestServerRetransmitsOnAcknowledgeTimeout(t *testing.T) {
	const (
		ackTimeout    = 200 * time.Millisecond
		maxRetransmit = 2
		// Below the 4 s tick even for the last timeout, with room for a slow
		// machine.
		tolerance = 500 * time.Millisecond
	)
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", v4ServerOptions(v4PSK()))
	require.NoError(t, err)
	conns := make(chan mux.Conn, 1)
	s := dtls.NewServer(
		options.WithTransmission(1, ackTimeout, maxRetransmit, 1),
		options.WithErrors(func(err error) { t.Logf("server: %v", err) }),
		options.WithMux(mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
			conns <- w.Conn()
		})),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		assert.NoError(t, <-served)
	}()
	addr, err := net.ResolveUDPAddr("udp4", l.Addr().String())
	require.NoError(t, err)
	peer, err := piondtlsv4.Dial("udp4", addr, v4PSK())
	require.NoError(t, err)
	defer peer.Close()

	// A NON GET /x, whose handler hands over the connection of the server.
	_, err = peer.Write([]byte{0x50, 0x01, 0x00, 0x01, 0xb1, 'x'})
	require.NoError(t, err)
	var cc mux.Conn
	select {
	case cc = <-conns:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the server did not get the request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	failed := make(chan error, 1)
	go func() {
		_, errG := cc.Get(ctx, "/y")
		failed <- errG
	}()

	var received []time.Time
	buf := make([]byte, 1500)
	for len(received) < maxRetransmit+1 {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(3*time.Second)))
		n, errR := peer.Read(buf)
		require.NoError(t, errR, "after %d transmissions", len(received))
		if n >= 4 && buf[0]>>4 == 4 && buf[1] == 1 { // CON GET
			received = append(received, time.Now())
		}
	}
	for i, want := range []time.Duration{ackTimeout, 2 * ackTimeout} {
		require.InDelta(t, want, received[i+1].Sub(received[i]), float64(tolerance), "gap %d", i+1)
	}
	select {
	case err = <-failed:
		require.ErrorIs(t, err, coapNet.ErrMessageNotAcknowledged)
		require.InDelta(t, 4*ackTimeout, time.Since(received[maxRetransmit]), float64(tolerance))
	case <-time.After(3 * time.Second):
		require.FailNow(t, "the request did not fail after its last retransmission")
	}
}
