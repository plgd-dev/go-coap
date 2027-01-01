package net

import (
	"errors"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/broadcastaddrs"
	"github.com/stretchr/testify/require"
)

// sentTo is a packetConn that reads one datagram for each control message,
// whose payload is its index, and then fails.
type sentTo struct {
	packetConn
	cms  []*ControlMessage
	next int
	err  error
}

func (s *sentTo) ReadFrom(b []byte) (int, *ControlMessage, net.Addr, error) {
	if s.next == len(s.cms) {
		return -1, nil, nil, s.err
	}
	b[0] = byte(s.next)
	s.next++
	return 1, s.cms[s.next-1], &net.UDPAddr{Port: s.next}, nil
}

// TestDTLSUnicastConnDropsDatagramsSentToGroup checks which destinations are
// those of a group (RFC 7252 section 8), and that a datagram is not dropped
// when its destination is not known.
func TestDTLSUnicastConnDropsDatagramsSentToGroup(t *testing.T) {
	reader := &sentTo{
		cms: []*ControlMessage{
			{Dst: net.IPv4(224, 0, 1, 187).To4()},
			{Dst: net.IPv4(192, 168, 1, 10).To4()},
			{Dst: net.ParseIP("ff02::fd")},
			{Dst: net.IPv4bcast.To4()},
			{Dst: net.IPv4(192, 168, 1, 255).To4()},
			{Dst: net.ParseIP("::ffff:192.168.1.255")},
			{Dst: net.ParseIP("fe80::1"), IfIndex: 2},
			{},
			nil,
			{Dst: net.IPv4(169, 254, 255, 255)},
		},
		err: &net.OpError{Op: "read", Err: errors.New("socket failed")},
	}
	conn := &dtlsUnicastConn{
		reader: reader,
		broadcastAddrs: broadcastaddrs.New(func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10).To4(), Mask: net.CIDRMask(24, 32)}}, nil
		}),
	}
	buf := make([]byte, 1)
	for _, want := range []byte{1, 6, 7, 8} {
		n, addr, err := conn.ReadFrom(buf)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, want, buf[0])
		require.Equal(t, int(want)+1, addr.(*net.UDPAddr).Port)
	}
	n, _, err := conn.ReadFrom(buf)
	require.Zero(t, n)
	require.Same(t, reader.err, err, "the listener tells the errors of its socket by their type")
}
