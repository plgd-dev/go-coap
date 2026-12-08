package server

import (
	"net"
	"sync"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

type closingConnectionsLimitOption ClosingConnectionsLimitConfig

func (o closingConnectionsLimitOption) UDPServerApply(cfg *Config) {
	cfg.ClosingConnectionsLimit = ClosingConnectionsLimitConfig(o)
}

func TestServerClosingConnectionsLimitConfig(t *testing.T) {
	require.Equal(t, DefaultClosingConnectionsLimitConfig(), DefaultConfig.ClosingConnectionsLimit)

	// Zero fields select the defaults.
	server := New(closingConnectionsLimitOption{})
	require.NoError(t, server.validateConfig())
	require.Equal(t, DefaultMaxClosingConns, server.maxClosingConns)
	require.Equal(t, DefaultMaxClosingConnsPerPeer, server.maxClosingConnsPerPeer)
	server.Stop()

	server = New(closingConnectionsLimitOption{MaxTotal: 7, MaxPerPeer: 3})
	require.NoError(t, server.validateConfig())
	require.Equal(t, 7, server.maxClosingConns)
	require.Equal(t, 3, server.maxClosingConnsPerPeer)
	server.Stop()

	for _, invalid := range []ClosingConnectionsLimitConfig{
		{MaxTotal: -1},
		{MaxPerPeer: -1},
	} {
		server = New(closingConnectionsLimitOption(invalid))
		require.Error(t, server.validateConfig(), "%+v", invalid)
		listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		require.Error(t, server.Serve(listener), "%+v", invalid)
		require.NoError(t, listener.Close())
		server.Stop()
	}
}

// MaxPerPeer is enforced for any configured value.
func TestServerClosingConnectionsLimitCustomPerPeer(t *testing.T) {
	for _, perPeer := range []int{1, 3} {
		t.Run("", func(t *testing.T) {
			server := New(closingConnectionsLimitOption{MaxPerPeer: perPeer})
			defer server.Stop()
			listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			local := listener.LocalAddr().(*net.UDPAddr)
			remote := testPeer(12345)

			for range perPeer {
				cc, created, connErr := server.getConn(listener, remote, local)
				require.NoError(t, connErr)
				require.True(t, created)
				started, _ := blockingOnClose(t, cc)
				server.closeConnection(cc)
				waitStarted(t, started)
			}
			_, created, err := server.getConn(listener, remote, local)
			require.ErrorIs(t, err, errConnectionClosing)
			require.False(t, created)
			_, created, err = server.getConn(listener, testPeer(12346), local)
			require.NoError(t, err)
			require.True(t, created)
		})
	}
}

// At a custom MaxTotal new peers are refused; a peer whose previous connection
// is still closing gets a replacement only while its closing and open
// connections stay below MaxPerPeer.
func TestServerClosingConnectionsLimitCustomTotal(t *testing.T) {
	server := New(closingConnectionsLimitOption{MaxTotal: 1, MaxPerPeer: 3})
	defer server.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.LocalAddr().(*net.UDPAddr).Port
	local := func(last byte) *net.UDPAddr {
		return &net.UDPAddr{IP: net.IPv4(127, 0, 0, last), Port: port}
	}
	remote := testPeer(12345)

	cc, _, err := server.getConn(listener, remote, local(1))
	require.NoError(t, err)
	started, _ := blockingOnClose(t, cc)
	server.closeConnection(cc)
	waitStarted(t, started)

	_, _, err = server.getConn(listener, testPeer(12346), local(1))
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
	// With MaxPerPeer 3, one closing connection leaves room for two open ones.
	for _, last := range []byte{2, 3} {
		_, created, connErr := server.getConn(listener, remote, local(last))
		require.NoError(t, connErr)
		require.True(t, created)
	}
	_, _, err = server.getConn(listener, remote, local(4))
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
}

// Per-peer refusals are reported at most once per minute with their own
// limiter, independent of the server-wide limit report; refusals during
// shutdown are not reported.
func TestServerReportsPeerClosingRefusals(t *testing.T) {
	server := New(closingConnectionsLimitOption{MaxPerPeer: 1})
	defer server.Stop()
	var mu sync.Mutex
	var reported []error
	server.cfg.Errors = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	}
	reports := func() []error {
		mu.Lock()
		defer mu.Unlock()
		return append([]error(nil), reported...)
	}
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	local := listener.LocalAddr().(*net.UDPAddr)
	remote := testPeer(12345)

	cc, _, err := server.getConn(listener, remote, local)
	require.NoError(t, err)
	started, release := blockingOnClose(t, cc)
	server.closeConnection(cc)
	waitStarted(t, started)
	_, _, peerErr := server.getConn(listener, remote, local)
	require.ErrorIs(t, peerErr, errConnectionClosing)
	require.NotErrorIs(t, peerErr, ErrClosingConnectionsLimit)

	server.reportGetConnError(remote, peerErr)
	server.reportGetConnError(remote, peerErr)
	got := reports()
	require.Len(t, got, 1)
	require.ErrorIs(t, got[0], errConnectionClosing)

	// The server-wide limit has its own limiter, not consumed by the per-peer
	// report, and does not consume the per-peer one.
	server.reportGetConnError(testPeer(12346), ErrClosingConnectionsLimit)
	server.reportGetConnError(testPeer(12346), ErrClosingConnectionsLimit)
	server.reportGetConnError(remote, peerErr)
	got = reports()
	require.Len(t, got, 2)
	require.ErrorIs(t, got[1], ErrClosingConnectionsLimit)

	// The per-peer limiter allows the next report after a minute.
	now := time.Now()
	require.False(t, server.shouldReport(&server.nextPeerClosingWarning, now.Add(time.Minute-time.Second)))
	require.True(t, server.shouldReport(&server.nextPeerClosingWarning, now.Add(time.Minute+time.Second)))

	// Refusals because the server is shutting down are never reported.
	server.reportGetConnError(remote, errServerShuttingDown)
	require.Len(t, reports(), 2)

	release()
	require.Eventually(t, func() bool { return closingTotal(server) == 0 }, time.Second, time.Millisecond)
}
