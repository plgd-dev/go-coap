package connlimit

import (
	"io"
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

func TestLimiter(t *testing.T) {
	l := New(2, nil)
	now := time.Now()
	full, _ := l.full(now)
	require.False(t, full)
	for range 2 {
		ok, _ := l.acquire(now)
		require.True(t, ok)
	}
	full, report := l.full(now)
	require.True(t, full)
	require.True(t, report)
	ok, report := l.acquire(now.Add(time.Second))
	require.False(t, ok)
	require.False(t, report, "refusals are reported at most once a minute")
	ok, report = l.acquire(now.Add(time.Minute))
	require.False(t, ok)
	require.True(t, report)

	l.Release()
	full, _ = l.full(now)
	require.False(t, full)
	ok, _ = l.acquire(now)
	require.True(t, ok)
}

func TestLimiterZeroDisablesLimit(t *testing.T) {
	l := New(0, nil)
	for range 10 {
		ok, _ := l.acquire(time.Now())
		require.True(t, ok)
	}
	full, _ := l.full(time.Now())
	require.False(t, full)
}

func TestLimiterClosesAndReportsRefusedConnections(t *testing.T) {
	var reported []error
	l := New(1, func(err error) { reported = append(reported, err) })
	first, firstPeer := net.Pipe()
	defer firstPeer.Close()
	require.True(t, l.Admit(first))
	require.True(t, l.Acquire(first))

	for _, refuse := range []func(net.Conn) bool{l.Admit, l.Acquire} {
		conn, peer := net.Pipe()
		require.False(t, refuse(conn))
		_, err := peer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF, "the refused connection was not closed")
		_ = peer.Close()
	}
	require.Len(t, reported, 1, "refusals are reported at most once a minute")
	require.ErrorIs(t, reported[0], coapNet.ErrMaxConnectionsReached)

	l.Release()
	second, secondPeer := net.Pipe()
	defer secondPeer.Close()
	require.True(t, l.Acquire(second))
}
