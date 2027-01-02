// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// The packet listener in this file is adapted from github.com/pion/dtls/v3:
// listener.go, connection_id.go, internal/net/buffer.go and
// internal/net/udp/packet_conn.go, under the following license:
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package net

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"sync"
	"time"

	dtls "github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/protocol"
	"github.com/pion/dtls/v3/pkg/protocol/extension"
	"github.com/pion/dtls/v3/pkg/protocol/handshake"
	"github.com/pion/dtls/v3/pkg/protocol/recordlayer"
	"github.com/pion/transport/v5/deadline"
)

const (
	// The sizes that the listener of pion/dtls v3 uses.
	dtlsReadBufferSize = 8192
	dtlsAcceptBacklog  = 128

	// dtlsMaxQueuedSize bounds the datagrams, each counted with
	// dtlsPacketOverhead, that wait for the reader of a connection. That of
	// pion/dtls v3 is not bounded.
	dtlsMaxQueuedSize  = 1 << 20
	dtlsPacketOverhead = 64
)

var errDTLSPacketListenerClosed = errors.New("udp: listener closed")

// listenDTLS is dtls.Listen with a dtlsPacketListener as the packet listener.
//
// Deprecated: use listenDTLSWithOptions instead.
func listenDTLS(network string, laddr *net.UDPAddr, cfg *dtls.Config) (net.Listener, error) {
	inner := &dtlsPacketListener{}
	l, err := dtls.NewListener(inner, cfg)
	if err != nil {
		return nil, err
	}
	// The listen config can be set only by an option.
	if err := inner.listen(network, laddr, net.ListenConfig{}, cfg.ConnectionIDGenerator); err != nil {
		return nil, err
	}
	return l, nil
}

// listenDTLSWithOptions is dtls.ListenWithOptions with a dtlsPacketListener as
// the packet listener.
func listenDTLSWithOptions(network string, laddr *net.UDPAddr, opts ...dtls.ServerOption) (net.Listener, error) {
	inner := &dtlsPacketListener{}
	l, err := dtls.NewListenerWithOptions(inner, opts...)
	if err != nil {
		return nil, err
	}
	cfg, listenConfig, ok := dtlsListenerConfig(l)
	if !ok {
		// An unknown version of pion/dtls: its own listener applies all options.
		return dtls.ListenWithOptions(network, laddr, opts...)
	}
	if err := inner.listen(network, laddr, listenConfig, cfg.ConnectionIDGenerator); err != nil {
		return nil, err
	}
	return l, nil
}

// dtlsListenerConfig returns the configuration that pion/dtls v3 built from
// the options of l. The packet listener needs the connection ID generator and
// the listen config, which pion does not export. It returns false when l does
// not have the expected fields.
func dtlsListenerConfig(l net.Listener) (*dtls.Config, net.ListenConfig, bool) {
	v := reflect.ValueOf(l)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return nil, net.ListenConfig{}, false
	}
	cfg, ok := unexportedField[*dtls.Config](v.Elem(), "config")
	if !ok || cfg == nil {
		return nil, net.ListenConfig{}, false
	}
	listenConfig, ok := unexportedField[net.ListenConfig](reflect.ValueOf(cfg).Elem(), "listenConfig")
	return cfg, listenConfig, ok
}

// unexportedField reads the named field of the addressable struct s. It goes
// through an unsafe pointer, as reflect does not return the value of an
// unexported field, and so requires that the type of the field is exactly T.
func unexportedField[T any](s reflect.Value, name string) (T, bool) {
	f := s.FieldByName(name)
	if !f.IsValid() || f.Type() != reflect.TypeFor[T]() {
		var zero T
		return zero, false
	}
	return *(*T)(f.Addr().UnsafePointer()), true
}

// dtlsPacketListener is the packet listener of pion/dtls v3, except that the
// datagrams that wait for the reader of a connection are bounded (see
// dtlsMaxQueuedSize), and that a datagram larger than the read buffer does not
// end it. Windows fails the read of such a datagram, other systems truncate it. It
// also gets no datagrams that were sent to or from a group (see dtlsUnicastConn).
type dtlsPacketListener struct {
	conn net.PacketConn
	// cidSize is the size of the connection IDs that the server generates, or
	// zero when datagrams are routed only by the remote address.
	cidSize int

	acceptCh chan *dtlsPacketConn
	doneCh   chan struct{} // closed by Close

	readDoneCh chan struct{} // closed when readLoop ends
	readErr    error         // set before readDoneCh is closed

	mu     sync.Mutex
	closed bool
	open   int // connections not closed yet, also those not accepted
	addrs  map[string]*dtlsPacketConn
	cids   map[string]*dtlsPacketConn
}

func (l *dtlsPacketListener) listen(network string, laddr *net.UDPAddr, listenConfig net.ListenConfig, cidGenerator func() []byte) error {
	address := ":0"
	if laddr != nil {
		address = laddr.String()
	}
	conn, err := listenConfig.ListenPacket(context.Background(), network, address)
	if err != nil {
		return err
	}
	unicastConn, err := newDTLSUnicastConn(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	l.serve(unicastConn, cidGenerator)
	return nil
}

// serve starts reading from conn, which the listener then owns.
func (l *dtlsPacketListener) serve(conn net.PacketConn, cidGenerator func() []byte) {
	l.conn = conn
	if cidGenerator != nil {
		// Routing requires connection IDs of a constant size.
		l.cidSize = len(cidGenerator())
	}
	l.acceptCh = make(chan *dtlsPacketConn, dtlsAcceptBacklog)
	l.doneCh = make(chan struct{})
	l.readDoneCh = make(chan struct{})
	l.addrs = make(map[string]*dtlsPacketConn)
	l.cids = make(map[string]*dtlsPacketConn)
	go l.readLoop()
}

// Accept waits for the next connection. When reading from the socket failed,
// it returns that error unchanged: isConnectionAttemptError depends on it.
func (l *dtlsPacketListener) Accept() (net.PacketConn, net.Addr, error) {
	select {
	case c := <-l.acceptCh:
		return c, c.raddr, nil
	case <-l.readDoneCh:
		return nil, nil, l.readErr
	case <-l.doneCh:
		return nil, nil, errDTLSPacketListenerClosed
	}
}

// Close stops accepting and closes the connections that were not accepted. The
// socket is closed with the last connection.
func (l *dtlsPacketListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	close(l.doneCh)
	for pending := true; pending; {
		select {
		case c := <-l.acceptCh:
			l.releaseLocked(c)
			c.buffer.close()
		default:
			pending = false
		}
	}
	last := l.open == 0
	l.mu.Unlock()
	if last {
		return l.closeSocket()
	}
	return nil
}

// closeSocket closes the socket and waits for the read loop to end.
func (l *dtlsPacketListener) closeSocket() error {
	err := l.conn.Close()
	<-l.readDoneCh
	return err
}

// Addr returns the address of the socket.
func (l *dtlsPacketListener) Addr() net.Addr {
	return l.conn.LocalAddr()
}

// readLoop passes datagrams to their connections until the socket fails or is
// closed.
func (l *dtlsPacketListener) readLoop() {
	defer close(l.readDoneCh)
	buf := make([]byte, dtlsReadBufferSize)
	for {
		n, raddr, err := l.conn.ReadFrom(buf)
		if err != nil {
			if IsMessageSizeError(err) {
				// The datagram was larger than buf. The failed read removed it
				// from the socket, so the next read waits for another one.
				continue
			}
			l.readErr = err
			return
		}
		if c := l.getConn(raddr, buf[:n]); c != nil {
			c.buffer.push(buf[:n], raddr)
		}
	}
}

// getConn returns the connection that the datagram belongs to, a new one if it
// starts a handshake, or nil if the datagram is to be dropped.
func (l *dtlsPacketListener) getConn(raddr net.Addr, datagram []byte) *dtlsPacketConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cidSize > 0 {
		if cid, ok := datagramCID(datagram, l.cidSize); ok {
			if c, ok := l.cids[cid]; ok {
				return c
			}
		}
	}
	key := raddr.String()
	if c, ok := l.addrs[key]; ok {
		return c
	}
	if l.closed || !isHandshakeDatagram(datagram) {
		return nil
	}
	c := &dtlsPacketConn{
		listener:      l,
		raddr:         raddr,
		addrKey:       key,
		buffer:        newDTLSPacketBuffer(),
		writeDeadline: deadline.New(),
	}
	select {
	case l.acceptCh <- c:
		l.addrs[key] = c
		l.open++
		return c
	default:
		// The accept queue is full.
		return nil
	}
}

// releaseLocked removes c from the listener, whose mu the caller holds.
func (l *dtlsPacketListener) releaseLocked(c *dtlsPacketConn) {
	c.closed = true
	l.open--
	if l.addrs[c.addrKey] == c {
		delete(l.addrs, c.addrKey)
	}
	if c.cid != "" && l.cids[c.cid] == c {
		delete(l.cids, c.cid)
	}
}

// dtlsPacketConn is a connection of a dtlsPacketListener. Datagrams that the
// listener read for it wait in buffer, writes go to the shared socket.
type dtlsPacketConn struct {
	listener      *dtlsPacketListener
	raddr         net.Addr
	addrKey       string
	buffer        *dtlsPacketBuffer
	writeDeadline *deadline.Deadline

	// Guarded by mu of the listener.
	closed bool
	cid    string
}

func (c *dtlsPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	return c.buffer.readFrom(p)
}

func (c *dtlsPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.buffer.done:
		// The socket may stay open for other connections.
		return 0, net.ErrClosed
	case <-c.writeDeadline.Done():
		return 0, context.DeadlineExceeded
	default:
	}
	if c.listener.cidSize == 0 {
		return c.listener.conn.WriteTo(p, addr)
	}
	// The answer to p may already use the connection ID.
	c.routeCID(p)
	n, err := c.listener.conn.WriteTo(p, addr)
	if err == nil {
		c.freeMovedAddress(addr)
	}
	return n, err
}

// routeCID routes the connection by the connection ID that an outgoing
// ServerHello gives to the peer.
func (c *dtlsPacketConn) routeCID(datagram []byte) {
	l := c.listener
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closed || c.cid != "" {
		return
	}
	if cid := serverHelloCID(datagram); cid != "" {
		c.cid = cid
		l.cids[cid] = c
	}
}

// freeMovedAddress frees the first address of the peer for another connection
// once the peer was written to at addr, another address, and is routed by its
// connection ID. It is not freed earlier, as only then the peer is known to have
// moved.
func (c *dtlsPacketConn) freeMovedAddress(addr net.Addr) {
	l := c.listener
	l.mu.Lock()
	defer l.mu.Unlock()
	if !c.closed && c.cid != "" && l.addrs[c.addrKey] == c && addr.String() != c.addrKey {
		delete(l.addrs, c.addrKey)
	}
}

// Close releases blocked reads. The last connection of a closed listener
// closes the socket.
func (c *dtlsPacketConn) Close() error {
	l := c.listener
	l.mu.Lock()
	if c.closed {
		l.mu.Unlock()
		return nil
	}
	l.releaseLocked(c)
	last := l.closed && l.open == 0
	l.mu.Unlock()
	c.buffer.close()
	if last {
		return l.closeSocket()
	}
	return nil
}

func (c *dtlsPacketConn) LocalAddr() net.Addr {
	return c.listener.conn.LocalAddr()
}

func (c *dtlsPacketConn) SetDeadline(t time.Time) error {
	c.writeDeadline.Set(t)
	c.buffer.readDeadline.Set(t)
	return nil
}

func (c *dtlsPacketConn) SetReadDeadline(t time.Time) error {
	c.buffer.readDeadline.Set(t)
	return nil
}

// SetWriteDeadline does not change the deadline of the socket, which other
// connections share. As in pion/dtls v3, a write checks the deadline, and that
// the connection is open, before it starts: neither the deadline nor Close ends
// one that already waits for the send buffer of the shared socket.
func (c *dtlsPacketConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.Set(t)
	return nil
}

type dtlsPacket struct {
	data []byte
	addr net.Addr
}

// dtlsPacketBuffer is a queue of datagrams with their remote addresses.
type dtlsPacketBuffer struct {
	readDeadline *deadline.Deadline
	// notify wakes a reader; it holds a token when packets were added.
	notify chan struct{}
	done   chan struct{} // closed by close

	mu      sync.Mutex
	closed  bool
	packets []dtlsPacket
	size    int // of packets, with their overhead
}

func newDTLSPacketBuffer() *dtlsPacketBuffer {
	return &dtlsPacketBuffer{
		readDeadline: deadline.New(),
		notify:       make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
}

func (b *dtlsPacketBuffer) wake() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

// push adds a copy of data, unless the buffer is closed or full: as in the
// buffer of a socket, a datagram that does not fit is lost.
func (b *dtlsPacketBuffer) push(data []byte, addr net.Addr) {
	b.mu.Lock()
	defer b.mu.Unlock()
	size := len(data) + dtlsPacketOverhead
	if b.closed || b.size+size > dtlsMaxQueuedSize {
		return
	}
	b.size += size
	b.packets = append(b.packets, dtlsPacket{data: append([]byte(nil), data...), addr: addr})
	b.wake()
}

func (b *dtlsPacketBuffer) pop() (packet dtlsPacket, ok, closed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.packets) == 0 {
		return dtlsPacket{}, false, b.closed
	}
	packet = b.packets[0]
	b.size -= len(packet.data) + dtlsPacketOverhead
	b.packets[0] = dtlsPacket{}
	b.packets = b.packets[1:]
	if len(b.packets) > 0 {
		// The token stands for all packets: pass it on to another reader.
		b.wake()
	}
	return packet, true, b.closed
}

// readFrom waits for a datagram. The datagrams queued before close can still
// be read.
func (b *dtlsPacketBuffer) readFrom(p []byte) (int, net.Addr, error) {
	for {
		select {
		case <-b.readDeadline.Done():
			return 0, nil, os.ErrDeadlineExceeded
		default:
		}
		packet, ok, closed := b.pop()
		if ok {
			n := copy(p, packet.data)
			if n < len(packet.data) {
				return n, packet.addr, io.ErrShortBuffer
			}
			return n, packet.addr, nil
		}
		if closed {
			return 0, nil, io.EOF
		}
		select {
		case <-b.readDeadline.Done():
		case <-b.notify:
		case <-b.done:
		}
	}
}

func (b *dtlsPacketBuffer) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.done)
	}
}

// isHandshakeDatagram reports whether the first record of the datagram is a
// handshake record; only such a datagram starts a connection.
func isHandshakeDatagram(datagram []byte) bool {
	records, err := recordlayer.UnpackDatagram(datagram)
	if err != nil || len(records) == 0 {
		return false
	}
	var h recordlayer.Header
	return h.Unmarshal(records[0]) == nil && h.ContentType == protocol.ContentTypeHandshake
}

// datagramCID returns the connection ID, of the given size, of the first
// record that has one.
func datagramCID(datagram []byte, size int) (string, bool) {
	records, err := recordlayer.ContentAwareUnpackDatagram(datagram, size)
	if err != nil {
		return "", false
	}
	for _, record := range records {
		h := recordlayer.Header{ConnectionID: make([]byte, size)}
		if err := h.Unmarshal(record); err != nil || h.ContentType != protocol.ContentTypeConnectionID {
			continue
		}
		return string(h.ConnectionID), true
	}
	return "", false
}

// serverHelloCID returns the connection ID that a ServerHello in the outgoing
// datagram gives to the peer, or an empty string. A ServerHello is always the
// first record, so other datagrams are not searched.
func serverHelloCID(datagram []byte) string {
	if !isHandshakeDatagram(datagram) {
		return ""
	}
	records, err := recordlayer.UnpackDatagram(datagram)
	if err != nil {
		return ""
	}
	for _, record := range records {
		body := record[recordlayer.FixedHeaderSize:]
		var h handshake.Header
		if err := h.Unmarshal(body); err != nil || h.Type != handshake.TypeServerHello {
			continue
		}
		var hello handshake.MessageServerHello
		if err := hello.Unmarshal(body[handshake.HeaderLength:]); err != nil {
			continue
		}
		for _, ext := range hello.Extensions {
			if e, ok := ext.(*extension.ConnectionID); ok {
				return string(e.CID)
			}
		}
		return ""
	}
	return ""
}
