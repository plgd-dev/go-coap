// Package packetconn adapts a connected net.Conn to net.PacketConn, so that a
// DTLS client can run over a socket dialled by go-coap.
package packetconn

import (
	"net"
	"time"
)

// FromConn returns a net.PacketConn that reads from and writes to conn. Every
// read reports the remote address of conn, and writes ignore their address.
func FromConn(conn net.Conn) net.PacketConn {
	return &packetConn{conn: conn}
}

type packetConn struct {
	conn net.Conn
}

func (p *packetConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := p.conn.Read(b)
	return n, p.conn.RemoteAddr(), err
}

func (p *packetConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	return p.conn.Write(b)
}

func (p *packetConn) Close() error {
	return p.conn.Close()
}

func (p *packetConn) LocalAddr() net.Addr {
	return p.conn.LocalAddr()
}

func (p *packetConn) SetDeadline(t time.Time) error {
	return p.conn.SetDeadline(t)
}

func (p *packetConn) SetReadDeadline(t time.Time) error {
	return p.conn.SetReadDeadline(t)
}

func (p *packetConn) SetWriteDeadline(t time.Time) error {
	return p.conn.SetWriteDeadline(t)
}
