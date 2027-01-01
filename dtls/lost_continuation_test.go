package dtls_test

import (
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/lossyrelay"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// A client stays connected when the network is lost during a block-wise
// transfer: only the transfer fails.
func TestLostContinuationKeepsConnection(t *testing.T) {
	serverAddr, cfg := startDialTestServer(t, options.WithMux(lossyrelay.NewHandler(t)))
	lossyrelay.RunLostContinuation(t, serverAddr, func(t *testing.T, addr string) *client.Conn {
		stop := make(chan struct{})
		cc, err := dtls.Dial(addr, cfg,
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
