package server

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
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
		t.Run(fmt.Sprintf("MaxPerPeer=%d", perPeer), func(t *testing.T) {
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
			require.ErrorIs(t, err, ErrPeerClosingConnectionsLimit)
			require.False(t, created)
			_, created, err = server.getConn(listener, testPeer(12346), local)
			require.NoError(t, err)
			require.True(t, created)
		})
	}
}

// At a custom MaxTotal new peers are refused; a peer whose previous connection
// is still closing gets one replacement, however high MaxPerPeer is.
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
	// Even with MaxPerPeer 3, one closing connection leaves room for one
	// replacement only.
	replacement, created, err := server.getConn(listener, remote, local(2))
	require.NoError(t, err)
	require.True(t, created)
	// One closing and one open connection: no further replacement.
	_, _, err = server.getConn(listener, remote, local(3))
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)

	// Once the replacement closes too, the peer has two closing connections
	// and gets no further one, although MaxPerPeer would allow a third.
	started, _ = blockingOnClose(t, replacement)
	server.closeConnection(replacement)
	waitStarted(t, started)
	_, _, err = server.getConn(listener, remote, local(3))
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
}

// Connections created while MaxTotal is reached keep the closing connections
// at most 2*MaxTotal, however high MaxPerPeer is, when peers keep reconnecting
// and closing at once.
func TestServerClosingConnectionsLimitCapsReplacements(t *testing.T) {
	const maxTotal, perPeer, peers = 4, 50, 4
	server := New(closingConnectionsLimitOption{MaxTotal: maxTotal, MaxPerPeer: perPeer})
	defer server.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	local := listener.LocalAddr().(*net.UDPAddr)

	for round := range perPeer {
		for p := range peers {
			cc, created, connErr := server.getConn(listener, testPeer(20000+p), local)
			if connErr != nil {
				require.ErrorIs(t, connErr, ErrClosingConnectionsLimit, "round %d peer %d", round, p)
				continue
			}
			require.True(t, created)
			started, _ := blockingOnClose(t, cc)
			server.closeConnection(cc)
			waitStarted(t, started)
			require.LessOrEqual(t, closingTotal(server), 2*maxTotal)
		}
	}
	require.Equal(t, 2*maxTotal, closingTotal(server))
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
	require.ErrorIs(t, peerErr, ErrPeerClosingConnectionsLimit)
	require.NotErrorIs(t, peerErr, ErrClosingConnectionsLimit)

	server.reportGetConnError(remote, peerErr)
	server.reportGetConnError(remote, peerErr)
	got := reports()
	require.Len(t, got, 1)
	require.ErrorIs(t, got[0], ErrPeerClosingConnectionsLimit)

	// The server-wide limit has its own limiter, not consumed by the per-peer
	// report, and does not consume the per-peer one.
	server.reportGetConnError(testPeer(12346), ErrClosingConnectionsLimit)
	server.reportGetConnError(testPeer(12346), ErrClosingConnectionsLimit)
	server.reportGetConnError(remote, peerErr)
	got = reports()
	require.Len(t, got, 2)
	require.ErrorIs(t, got[1], ErrClosingConnectionsLimit)

	// The per-peer limiter allows the next report a minute after the last one.
	last := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	server.connsMutex.Lock()
	server.nextPeerClosingWarning = time.Time{}
	server.connsMutex.Unlock()
	require.True(t, server.shouldReport(&server.nextPeerClosingWarning, last))
	require.False(t, server.shouldReport(&server.nextPeerClosingWarning, last.Add(time.Minute-time.Nanosecond)))
	require.True(t, server.shouldReport(&server.nextPeerClosingWarning, last.Add(time.Minute)))

	// Refusals because the server is shutting down are never reported.
	server.reportGetConnError(remote, errServerShuttingDown)
	require.Len(t, reports(), 2)

	release()
	require.Eventually(t, func() bool { return closingTotal(server) == 0 }, time.Second, time.Millisecond)
}

// Replacements stop at 2*MaxTotal closing connections even when more peers
// qualify for one, because their open connections closed together beyond
// MaxTotal.
func TestServerClosingConnectionsLimitCapsReplacementsAfterMassClose(t *testing.T) {
	for _, open := range []int{3, 4, 6} {
		t.Run(fmt.Sprintf("open=%d", open), func(t *testing.T) {
			const maxTotal = 2
			server := New(closingConnectionsLimitOption{MaxTotal: maxTotal, MaxPerPeer: 50})
			var releases []func()
			defer func() {
				for _, release := range releases {
					release()
				}
				server.Stop()
			}()
			listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			local := listener.LocalAddr().(*net.UDPAddr)

			conns := make([]*client.Conn, 0, open)
			for p := range open {
				cc, created, connErr := server.getConn(listener, testPeer(20000+p), local)
				require.NoError(t, connErr)
				require.True(t, created)
				conns = append(conns, cc)
			}
			// The open connections close together, beyond MaxTotal; each peer
			// is left with one closing connection and no open one.
			for _, cc := range conns {
				started, release := blockingOnClose(t, cc)
				releases = append(releases, release)
				server.closeConnection(cc)
				waitStarted(t, started)
			}
			require.Equal(t, open, closingTotal(server))

			for p := range open {
				cc, _, connErr := server.getConn(listener, testPeer(20000+p), local)
				if connErr != nil {
					require.ErrorIs(t, connErr, ErrClosingConnectionsLimit)
					continue
				}
				started, release := blockingOnClose(t, cc)
				releases = append(releases, release)
				server.closeConnection(cc)
				waitStarted(t, started)
			}
			require.Equal(t, max(open, 2*maxTotal), closingTotal(server))
		})
	}
}

// A peer that reconnects while its connections are still closing is refused
// and the refusal reaches the Errors callback, through Serve.
func TestServerServeReportsPeerClosingRefusal(t *testing.T) {
	server := New(closingConnectionsLimitOption{MaxPerPeer: 1})
	server.cfg.PeriodicRunner = func(func(time.Time) bool) {}
	var releasesMu sync.Mutex
	var releases []func()
	server.cfg.OnNewConn = func(cc *client.Conn) {
		_, release := blockingOnClose(t, cc)
		releasesMu.Lock()
		releases = append(releases, release)
		releasesMu.Unlock()
	}
	refused := make(chan error, 1)
	server.cfg.Errors = func(err error) {
		if errors.Is(err, ErrPeerClosingConnectionsLimit) {
			select {
			case refused <- err:
			default:
			}
		}
	}
	served := serveForTest(t, server)
	defer func() {
		releasesMu.Lock()
		for _, release := range releases {
			release()
		}
		releasesMu.Unlock()
		server.Stop()
		require.NoError(t, <-served)
	}()

	c, err := net.Dial("udp4", server.getListener().LocalAddr().String())
	require.NoError(t, err)
	defer c.Close()
	// A malformed first datagram makes Serve close the new connection; its
	// OnClose callback blocks, so it stays closing.
	_, err = c.Write([]byte{0x40, 0x01, 0x00, 0x01, 0xf0})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return closingTotal(server) == 1 }, time.Second, time.Millisecond)
	_, err = c.Write([]byte{0x40, 0x01, 0x00, 0x02})
	require.NoError(t, err)
	select {
	case err = <-refused:
		require.ErrorIs(t, err, ErrPeerClosingConnectionsLimit)
	case <-time.After(time.Second):
		t.Fatal("the per-peer refusal was not reported")
	}
}

// NewConn is refused by both limits with the exported errors.
func TestServerNewConnClosingConnectionsLimits(t *testing.T) {
	server := New(closingConnectionsLimitOption{MaxTotal: 1, MaxPerPeer: 1})
	served := serveForTest(t, server)
	remote := testPeer(12345)
	cc, err := server.NewConn(remote)
	require.NoError(t, err)
	started, release := blockingOnClose(t, cc)
	defer func() {
		// Serve waits for the OnClose callback before it returns.
		release()
		server.Stop()
		require.NoError(t, <-served)
	}()
	server.closeConnection(cc)
	waitStarted(t, started)

	_, err = server.NewConn(remote)
	require.ErrorIs(t, err, ErrPeerClosingConnectionsLimit)
	_, err = server.NewConn(testPeer(12346))
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
}
