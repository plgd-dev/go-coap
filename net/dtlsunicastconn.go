package net

import (
	"net"

	"github.com/plgd-dev/go-coap/v3/internal/broadcastaddrs"
)

// dtlsUnicastConn is the socket of a DTLS listener. It drops the datagrams
// sent to a multicast or broadcast address, as DTLS is not used with a group
// (RFC 7252, section 9.1): one such datagram would make every server of
// the network answer it. A datagram whose destination the system does not tell
// is not dropped. A datagram that comes from such an address is dropped too, as
// the answer would go to the whole group.
type dtlsUnicastConn struct {
	*net.UDPConn
	reader         packetConn
	broadcastAddrs *broadcastaddrs.Addrs
}

// newDTLSUnicastConn returns conn without the datagrams sent to or from a group. A conn
// that is not a UDP socket is returned unchanged.
func newDTLSUnicastConn(conn net.PacketConn) (net.PacketConn, error) {
	udpConn, ok := conn.(*net.UDPConn)
	if !ok {
		return conn, nil
	}
	reader, err := newPacketConn(udpConn)
	if err != nil {
		return nil, err
	}
	return &dtlsUnicastConn{
		UDPConn:        udpConn,
		reader:         reader,
		broadcastAddrs: broadcastaddrs.New(net.InterfaceAddrs),
	}, nil
}

// ReadFrom waits for the next datagram sent by one host to this host alone. It returns the
// error of a failed read unchanged, as isConnectionAttemptError needs it.
func (c *dtlsUnicastConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, cm, addr, err := c.reader.ReadFrom(b)
		if err != nil {
			return 0, nil, err
		}
		if udpAddr, ok := addr.(*net.UDPAddr); ok && c.broadcastAddrs.IsGroup(udpAddr.IP) {
			continue
		}
		if cm == nil || !cm.IsGroup() && !c.broadcastAddrs.IsBroadcast(cm.Dst) {
			return n, addr, nil
		}
	}
}
