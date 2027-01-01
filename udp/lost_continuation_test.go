package udp_test

import (
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/lossyrelay"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client stays connected when the network is lost during a block-wise
// transfer: only the transfer fails.
func TestLostContinuationKeepsConnection(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(options.WithMux(lossyrelay.NewHandler(t)))
	served := make(chan struct{})
	go func() {
		defer close(served)
		assert.NoError(t, s.Serve(l))
	}()
	t.Cleanup(func() {
		s.Stop()
		<-served
		_ = l.Close()
	})
	lossyrelay.RunLostContinuation(t, l.LocalAddr().String(), func(t *testing.T, addr string) *client.Conn {
		stop := make(chan struct{})
		cc, err := udp.Dial(addr,
			options.WithTransmission(1, 100*time.Millisecond, 2, 1),
			options.WithPeriodicRunner(periodic.New(stop, 10*time.Millisecond)))
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = cc.Close()
			<-cc.Done()
			close(stop)
		})
		return cc
	})
}
