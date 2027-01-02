package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func TestSetControlInformationNil(t *testing.T) {
	var cc Conn
	addr := net.ParseIP("192.0.2.1").To4()
	cc.localAddr.Store(&addr)
	cc.interfaceIndex.Store(7)

	cc.setControlInformation(nil)

	require.Equal(t, int64(7), cc.interfaceIndex.Load(), "a datagram without control information keeps the pinned interface")
	require.True(t, cc.localAddr.Load().Equal(addr), "a datagram without control information keeps the source")
}

func TestSetControlInformationUnicastCopiesAddress(t *testing.T) {
	var cc Conn
	dst := net.ParseIP("2001:db8::1")
	cm := &coapNet.ControlMessage{Dst: append(net.IP(nil), dst...), IfIndex: 9}

	cc.setControlInformation(cm)

	require.Zero(t, cc.interfaceIndex.Load())
	stored := cc.localAddr.Load()
	require.NotNil(t, stored)
	expected := append(net.IP(nil), dst...)
	require.True(t, stored.Equal(expected))

	cm.Dst[0] ^= 0xff
	require.True(t, stored.Equal(expected))
}

func TestSetControlInformationMulticastKeepsAddress(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	// The zone of an IPv6 link-local peer is the interface its datagrams arrive on.
	session.raddr = &net.UDPAddr{IP: net.ParseIP("fe80::50"), Port: 5683, Zone: "11"}
	addr := net.ParseIP("192.0.2.1").To4()
	cc.localAddr.Store(&addr)

	cc.setControlInformation(&coapNet.ControlMessage{Dst: net.ParseIP("ff02::1"), IfIndex: 11})

	require.Equal(t, int64(11), cc.interfaceIndex.Load())
	require.True(t, cc.localAddr.Load().Equal(addr), "a group destination identifies no source and keeps the conn's")
}

func TestSetControlInformationBroadcastKeepsAddress(t *testing.T) {
	var cc Conn
	addr := net.ParseIP("192.0.2.1").To4()
	cc.localAddr.Store(&addr)

	// The server marks a broadcast destination as a group one.
	cm := &coapNet.ControlMessage{Dst: net.IPv4(192, 0, 2, 255).To4(), IfIndex: 7, Group: true}
	cc.setControlInformation(cm)

	// The response is unicast to the peer (RFC 7252, Section 8.2), so routing picks its interface.
	require.Zero(t, cc.interfaceIndex.Load())
	require.True(t, cc.localAddr.Load().Equal(addr))
	require.Nil(t, cc.responseControlMessage(cm).Src, "a reply never comes from a broadcast address")
	require.Zero(t, cc.responseControlMessage(cm).IfIndex)

	linkLocal, linkLocalSession := newTestConnWithSession(t)
	linkLocalSession.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 0, 5).To4(), Port: 5683}
	require.Equal(t, 7, linkLocal.responseControlMessage(cm).IfIndex)
}

// TestSetControlInformationIPv4LinkLocalPeerKeepsFirstInterface checks that a datagram carrying the
// source address of an IPv4 link-local peer but arriving on another interface does not move the
// peer's traffic: unlike an IPv6 one, an IPv4 link-local address has no zone that would give it a
// connection of its own on each link.
func TestSetControlInformationIPv4LinkLocalPeerKeepsFirstInterface(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20).To4(), Port: 5683}
	dst := net.IPv4(169, 254, 1, 1).To4()

	cc.setControlInformation(&coapNet.ControlMessage{Dst: dst, IfIndex: 2})
	require.Equal(t, int64(2), cc.interfaceIndex.Load())

	forged := &coapNet.ControlMessage{Dst: dst, IfIndex: 3}
	cc.setControlInformation(forged)
	require.Equal(t, int64(2), cc.interfaceIndex.Load(), "a datagram from another interface must not move the peer")
	require.Equal(t, 2, cc.responseControlMessage(forged).IfIndex, "a direct reply leaves through the pinned interface")

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.Content)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetToken(token)
	req.SetMessageID(7)
	require.NoError(t, cc.WriteMessage(req))

	written := session.lastWritten()
	require.NotNil(t, written)
	require.Equal(t, 2, written.ControlMessage().GetIfIndex())
}

func TestSetControlInformationMulticastDoesNotPinGlobalPeerInterface(t *testing.T) {
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 2})
	// A multicast datagram from the same peer address arriving on another interface
	// must not redirect later traffic for the peer to that interface.
	cc.setControlInformation(&coapNet.ControlMessage{Dst: net.ParseIP("224.0.1.187").To4(), IfIndex: 3})
	require.Zero(t, cc.interfaceIndex.Load())

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.Content)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetToken(token)
	req.SetMessageID(7)
	require.NoError(t, cc.WriteMessage(req))

	written := session.lastWritten()
	require.NotNil(t, written)
	require.Zero(t, written.ControlMessage().GetIfIndex())
}

func TestSetControlInformationLinkLocalPeerKeepsInterfaceIndexForUnicast(t *testing.T) {
	tests := []struct {
		name  string
		raddr *net.UDPAddr
		dst   net.IP
	}{
		{
			name:  "ipv4",
			raddr: &net.UDPAddr{IP: net.ParseIP("169.254.10.20").To4(), Port: 5683},
			dst:   net.ParseIP("203.0.113.10").To4(),
		},
		{
			name:  "ipv6",
			raddr: &net.UDPAddr{IP: net.ParseIP("fe80::50"), Port: 5683, Zone: "6"},
			dst:   net.ParseIP("2001:db8::1"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, session := newTestConnWithSession(t)
			session.raddr = tt.raddr

			cc.setControlInformation(&coapNet.ControlMessage{Dst: tt.dst, IfIndex: 6})
			require.Equal(t, int64(6), cc.interfaceIndex.Load())

			req := cc.AcquireMessage(context.Background())
			req.SetType(message.NonConfirmable)
			req.SetCode(codes.Content)
			token, err := message.GetToken()
			require.NoError(t, err)
			req.SetToken(token)
			req.SetMessageID(7)
			require.NoError(t, cc.WriteMessage(req))

			written := session.lastWritten()
			require.NotNil(t, written)
			cm := written.ControlMessage()
			require.NotNil(t, cm)
			require.Equal(t, 6, cm.IfIndex)
			require.True(t, cm.Src.Equal(tt.dst), "Src=%v want %v", cm.Src, tt.dst)
		})
	}
}

// TestLinkLocalDestinationPinsConn checks a conn whose requests a routable peer sends to a link-local
// address of the server, which the server keys by that address and interface: the direct reply and
// the later messages, such as notifications of an observation registered there, leave through that
// interface from that address (RFC 7641, Section 3.2), and never off the link (RFC 3927, Section 2.6.2).
func TestLinkLocalDestinationPinsConn(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	linkLocal := net.ParseIP("169.254.1.1").To4()

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetToken(token)
	req.SetMessageID(42)
	req.SetControlMessage(&coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3})
	done := make(chan struct{})
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		close(done)
	})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler was not invoked")
	}
	require.Eventually(t, func() bool { return session.writtenCount() >= 1 }, time.Second, 5*time.Millisecond)
	reply := session.lastWritten().ControlMessage()
	require.NotNil(t, reply)
	require.Equal(t, 3, reply.IfIndex, "the direct reply leaves the link the request came from")
	require.True(t, reply.Src.Equal(linkLocal))
	require.Equal(t, int64(3), cc.interfaceIndex.Load())

	notification := cc.AcquireMessage(context.Background())
	notification.SetType(message.NonConfirmable)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetMessageID(7)
	require.NoError(t, cc.WriteMessage(notification))
	written := session.lastWritten()
	require.NotNil(t, written)
	cm := written.ControlMessage()
	require.NotNil(t, cm)
	require.Equal(t, 3, cm.IfIndex, "a notification stays on the link of its registration")
	require.True(t, cm.Src.Equal(linkLocal), "a notification comes from the destination of its registration")
}

// TestSetControlInformationTakesSourceOnlyFromPinnedInterface checks that a pinned conn never pairs its
// interface with a source taken from a datagram that arrived on another interface.
func TestSetControlInformationTakesSourceOnlyFromPinnedInterface(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20).To4(), Port: 5683}

	// A group datagram pins the conn but names no source.
	cc.setControlInformation(&coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4(), IfIndex: 2})
	require.Equal(t, int64(2), cc.interfaceIndex.Load())
	require.Nil(t, cc.localAddr.Load())

	cc.setControlInformation(&coapNet.ControlMessage{Dst: net.IPv4(192, 0, 2, 3).To4(), IfIndex: 3})
	require.Nil(t, cc.localAddr.Load(), "a destination of another interface is not the conn's source")

	onLink := net.IPv4(169, 254, 1, 1).To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: onLink, IfIndex: 2})
	require.True(t, cc.localAddr.Load().Equal(onLink))
	require.Equal(t, int64(2), cc.interfaceIndex.Load())
}

// TestSetControlInformationKeepsFirstSource checks the source of the later messages of a conn that gets
// requests sent to two local addresses: the destination of the first one. The server gives a request
// sent to another local address a conn of its own, so this conn answers only requests sent to the first.
func TestSetControlInformationKeepsFirstSource(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	first := net.IPv4(203, 0, 113, 10).To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: first, IfIndex: 2})
	cc.setControlInformation(&coapNet.ControlMessage{Dst: net.IPv4(203, 0, 113, 11).To4(), IfIndex: 2})

	notification := cc.AcquireMessage(context.Background())
	notification.SetType(message.NonConfirmable)
	notification.SetCode(codes.Content)
	notification.SetMessageID(7)
	require.NoError(t, cc.WriteMessage(notification))
	cm := session.lastWritten().ControlMessage()
	require.NotNil(t, cm)
	require.True(t, cm.Src.Equal(first), "Src=%v want %v", cm.Src, first)
	require.Zero(t, cm.IfIndex)
}

func TestWriteEmptyAcknowledgementRepliesThroughRequestInterface(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	linkLocal := net.IPv4(169, 254, 1, 1).To4()

	// A routable peer: the ACK leaves the link of a request sent to a link-local address.
	require.NoError(t, cc.writeEmptyAcknowledgement(responseContext{reqMessageID: 41, reqControlMessage: &coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3}}))
	ack := session.lastWritten().ControlMessage()
	require.NotNil(t, ack)
	require.Equal(t, 3, ack.IfIndex)
	require.True(t, ack.Src.Equal(linkLocal))
	require.Zero(t, cc.interfaceIndex.Load())

	// A pinned link-local peer: the ACK to a datagram from another interface leaves through the pin.
	session.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20).To4(), Port: 5683}
	cc.setControlInformation(&coapNet.ControlMessage{Dst: linkLocal, IfIndex: 2})
	require.NoError(t, cc.writeEmptyAcknowledgement(responseContext{reqMessageID: 42, reqControlMessage: &coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3}}))
	require.Equal(t, 2, session.lastWritten().ControlMessage().GetIfIndex())
}

func TestMalformedFirstDatagramPinsLinkLocalPeer(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20).To4(), Port: 5683}
	linkLocal := net.IPv4(169, 254, 1, 1).To4()

	err := cc.ProcessNonBlocking(&coapNet.ControlMessage{Dst: linkLocal, IfIndex: 2}, []byte{0x40})
	var malformed *MalformedMessageError
	require.ErrorAs(t, err, &malformed)
	require.Equal(t, int64(2), cc.interfaceIndex.Load())
	require.Equal(t, 2, cc.ReplyInterface(&coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3}))
}

func TestSetControlInformationUnknownDestinationDoesNotPinGlobalPeer(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	cm := &coapNet.ControlMessage{IfIndex: 9}

	cc.setControlInformation(cm)

	require.Zero(t, cc.interfaceIndex.Load())
	require.Zero(t, cc.ReplyInterface(cm))
}

func TestSetControlInformationLinkLocalBroadcastDoesNotPinGlobalPeer(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	cm := &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 255, 255).To4(), IfIndex: 4}

	cc.setControlInformation(cm)

	require.Zero(t, cc.interfaceIndex.Load())
	require.Nil(t, cc.localAddr.Load(), "a reply never comes from a broadcast address")
	require.Zero(t, cc.ReplyInterface(cm))
}

func TestUpsertControlInformationUsesOriginalDestinationAsSrc(t *testing.T) {
	// Fly.io-style path: client sends to a public IP while the socket is bound to a
	// private address. The received ControlMessage.Dst is the public IP and must be
	// reused as ControlMessage.Src on the response.
	var cc Conn
	publicIP := net.ParseIP("203.0.113.10").To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 3})

	msg := pool.NewMessage(context.Background())
	cc.upsertControlInformation(msg)

	cm := msg.ControlMessage()
	require.NotNil(t, cm)
	require.Zero(t, cm.IfIndex)
	require.True(t, cm.Src.Equal(publicIP))
}

func TestUpsertControlInformationIsNoopWithoutStoredState(t *testing.T) {
	var cc Conn
	msg := pool.NewMessage(context.Background())
	cc.upsertControlInformation(msg)
	require.Nil(t, msg.ControlMessage())
}

func TestUpsertControlInformationDoesNotOverrideExistingControlMessage(t *testing.T) {
	var cc Conn
	publicIP := net.ParseIP("203.0.113.10").To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 3})

	msg := pool.NewMessage(context.Background())
	existing := &coapNet.ControlMessage{Src: net.ParseIP("198.51.100.1").To4(), IfIndex: 9}
	msg.SetControlMessage(existing)

	cc.upsertControlInformation(msg)

	cm := msg.ControlMessage()
	require.Same(t, existing, cm)
	require.True(t, cm.Src.Equal(net.ParseIP("198.51.100.1").To4()))
	require.Equal(t, 9, cm.IfIndex)
}

// recordingSession captures WriteMessage payloads for control-message assertions.
type recordingSession struct {
	mu             sync.Mutex
	written        []*pool.Message
	ctx            context.Context
	cancel         context.CancelFunc
	raddr          *net.UDPAddr
	done           chan struct{}
	closeOnce      sync.Once
	writeErr       error
	writeErrorHook func()
	// writeHook, if set, is called with each message before it is recorded.
	writeHook func(*pool.Message)
}

func newRecordingSession() *recordingSession {
	ctx, cancel := context.WithCancel(context.Background())
	return &recordingSession{
		ctx:    ctx,
		cancel: cancel,
		raddr:  &net.UDPAddr{IP: net.ParseIP("192.0.2.50").To4(), Port: 5683},
		done:   make(chan struct{}),
	}
}

func (s *recordingSession) Context() context.Context { return s.ctx }
func (s *recordingSession) Close() error {
	s.cancel()
	s.closeOnce.Do(func() { close(s.done) })
	return nil
}
func (s *recordingSession) MaxMessageSize() uint32 { return 64 * 1024 }
func (s *recordingSession) RemoteAddr() net.Addr   { return s.raddr }
func (s *recordingSession) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("10.0.0.2").To4(), Port: 5683}
}
func (s *recordingSession) NetConn() net.Conn { return nil }
func (s *recordingSession) WriteMessage(req *pool.Message) error {
	s.mu.Lock()
	if hook := s.writeHook; hook != nil {
		s.mu.Unlock()
		hook(req)
		s.mu.Lock()
	}
	if s.writeErr != nil {
		err := s.writeErr
		hook := s.writeErrorHook
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		return err
	}
	// Capture a snapshot of the control message; the pool may reuse the Message later.
	cloned := pool.NewMessage(req.Context())
	if err := req.Clone(cloned); err != nil {
		s.mu.Unlock()
		return err
	}
	s.written = append(s.written, cloned)
	s.mu.Unlock()
	return nil
}

func (s *recordingSession) setWriteError(err error) {
	s.mu.Lock()
	s.writeErr = err
	s.mu.Unlock()
}

func (s *recordingSession) WriteMulticastMessage(*pool.Message, *net.UDPAddr, ...coapNet.MulticastOption) error {
	return nil
}

func (s *recordingSession) Run(*Conn) error {
	<-s.done
	return nil
}
func (s *recordingSession) AddOnClose(func())                        {}
func (s *recordingSession) SetContextValue(interface{}, interface{}) {}
func (s *recordingSession) Done() <-chan struct{}                    { return s.done }

func (s *recordingSession) lastWritten() *pool.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.written) == 0 {
		return nil
	}
	return s.written[len(s.written)-1]
}

func (s *recordingSession) firstWritten() *pool.Message {
	return s.writtenAt(0)
}

func (s *recordingSession) writtenAt(index int) *pool.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.written) {
		return nil
	}
	return s.written[index]
}

func (s *recordingSession) writtenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.written)
}

func newTestConnWithSession(t *testing.T) (*Conn, *recordingSession) {
	t.Helper()
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	// createBlockWise defaults to a nil-returning function via NewConnWithOpts.
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = session.Close()
	})
	return cc, session
}

func TestSetMessageWritesWithClientConnectionContext(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	defer func() { require.NoError(t, cc.Close()) }()

	sourceCtx, cancelSource := context.WithCancel(context.Background())
	cancelSource()
	req := cc.AcquireMessage(cc.Context())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		response := pool.NewMessage(sourceCtx)
		response.SetCode(codes.Content)
		response.SetToken(message.Token{1})
		w.SetMessage(response)
	})

	require.Eventually(t, func() bool {
		return session.writtenCount() == 1
	}, time.Second, 5*time.Millisecond)
	require.NoError(t, session.firstWritten().Context().Err())
	require.NoError(t, cc.Context().Err(), "a canceled source context must not close this connection")
}

func TestSetMessageWritesReceivedResponse(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.BlockwiseEnable = false
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		received := pool.NewMessage(context.Background())
		// an Acknowledgement with code 2.00, message ID 9 and token 07
		_, err := received.UnmarshalWithDecoder(coder.DefaultCoder, []byte{0x61, 0x40, 0x00, 0x09, 0x07})
		require.NoError(t, err)
		received.SetToken(r.Token())
		w.SetMessage(received)
	}
	cc := NewConnWithOpts(session, &cfg)

	req := cc.AcquireMessage(cc.Context())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	req.SetMessageID(42)
	cc.ProcessReceivedMessage(req)

	require.Equal(t, 1, session.writtenCount())
	written := session.firstWritten()
	require.Equal(t, codes.Code(0x40), written.Code())
	require.Equal(t, message.Acknowledgement, written.Type())
	require.Equal(t, int32(42), written.MessageID())
	require.Equal(t, message.Token{1}, written.Token())
}

func TestBlock2ContinuationKeepsTransferContext(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name        string
		transferCtx context.Context
		// writeErr is what the transport reports, as a real UDP session does
		// for a context whose deadline has passed before its timer fired.
		writeErr    error
		wantWritten bool
	}{
		{name: "live transfer is continued", transferCtx: context.Background(), wantWritten: true},
		// The application gave up on the transfer; only this exchange ends.
		{name: "canceled transfer is abandoned", transferCtx: canceled},
		{name: "expired transfer is abandoned", transferCtx: deadlineOnlyContext{
			Context: context.Background(), deadline: atomic.NewTime(time.Now().Add(-time.Second)),
		}, writeErr: fmt.Errorf("cannot write: %w", context.DeadlineExceeded)},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.BlockwiseEnable = false
			// The continuation is written by a goroutine; it reports through
			// the debug log when it has abandoned the exchange.
			abandoned := make(chan struct{}, 1)
			cfg.Debug = func(format string, _ ...any) {
				if strings.HasPrefix(format, "udp: Block2 continuation abandoned") {
					select {
					case abandoned <- struct{}{}:
					default:
					}
				}
			}
			cc := NewConnWithOpts(session, &cfg)
			t.Cleanup(func() { _ = session.Close() })
			defer func() { require.NoError(t, cc.Close()) }()
			session.setWriteError(test.writeErr)

			// A received Block2 response carries the context of the request
			// that started the transfer.
			resp := cc.AcquireMessage(test.transferCtx)
			resp.SetType(message.Acknowledgement)
			resp.SetCode(codes.Content)
			resp.SetToken(message.Token{1})
			cc.ProcessReceivedMessageWithHandler(resp, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				continuation := pool.NewMessage(r.Context())
				continuation.SetCode(codes.GET)
				continuation.SetToken(message.Token{2})
				continuation.SetOptionUint32(message.Block2, 0x16)
				w.SetMessage(continuation)
			})

			if test.wantWritten {
				require.Eventually(t, func() bool {
					return session.writtenCount() == 1
				}, time.Second, 5*time.Millisecond)
				require.Equal(t, codes.GET, session.firstWritten().Code())
			} else {
				select {
				case <-abandoned:
				case <-time.After(5 * time.Second):
					require.FailNow(t, "the continuation of an ended transfer was not abandoned")
				}
				require.Zero(t, session.writtenCount(), "the continuation of an ended transfer must not be sent")
			}
			require.NoError(t, cc.Context().Err(), "the transfer context must not close this connection")
		})
	}
}

func TestProcessReceivedMessageRepliesFromOriginalDestinationIP(t *testing.T) {
	// Regression for Fly.io / multi-homed UDP: when a request arrives with
	// ControlMessage.Dst set to the public (or otherwise selected) destination IP,
	// the response must set ControlMessage.Src to that same IP so the kernel
	// sources the reply correctly.
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetToken(token)
	req.SetMessageID(42)
	req.SetControlMessage(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 5})

	done := make(chan struct{})
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		require.Equal(t, codes.GET, r.Code())
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		close(done)
	})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler was not invoked")
	}

	require.Eventually(t, func() bool {
		return session.writtenCount() >= 1
	}, time.Second, 5*time.Millisecond)

	written := session.lastWritten()
	require.NotNil(t, written)
	cm := written.ControlMessage()
	require.NotNil(t, cm, "response must carry a control message with Src set")
	require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
	require.Zero(t, cm.IfIndex)
}

func TestSetMessageRepliesFromOriginalDestinationIP(t *testing.T) {
	// A handler may reply with a message taken from another connection, which
	// carries that connection's control message. The response must still be
	// sent from the endpoint the request was sent to (RFC 7252 §5.3.2).
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	foreignIP := net.ParseIP("198.51.100.7").To4()
	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	req.SetMessageID(42)
	req.SetControlMessage(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 5})

	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		response := pool.NewMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetToken(message.Token{1})
		response.SetControlMessage(&coapNet.ControlMessage{Src: foreignIP, IfIndex: 9})
		w.SetMessage(response)
	})

	require.Eventually(t, func() bool {
		return session.writtenCount() >= 1
	}, time.Second, 5*time.Millisecond)
	cm := session.lastWritten().ControlMessage()
	require.NotNil(t, cm)
	require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
	// The peer is routable, so routing picks the interface.
	require.Zero(t, cm.IfIndex)
}

func TestResponseKeepsHandlerControlMessage(t *testing.T) {
	// A handler may choose the control message of its own response, for
	// example the interface of the reply to a multicast request.
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	chosenIP := net.ParseIP("192.0.2.33").To4()
	req := cc.AcquireMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	req.SetMessageID(42)
	req.SetControlMessage(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 5})

	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		w.Message().SetControlMessage(&coapNet.ControlMessage{Src: chosenIP, IfIndex: 7})
	})

	require.Eventually(t, func() bool {
		return session.writtenCount() >= 1
	}, time.Second, 5*time.Millisecond)
	cm := session.lastWritten().ControlMessage()
	require.NotNil(t, cm)
	require.True(t, cm.Src.Equal(chosenIP), "Src=%v want %v", cm.Src, chosenIP)
	require.Equal(t, 7, cm.IfIndex)
}

func TestReplyUsesControlMessageOfItsRequest(t *testing.T) {
	// Handlers of one connection may run concurrently, so the control
	// information stored on the connection may come from another request by
	// the time a reply is written. The reply uses that of its own request.
	publicIP := net.ParseIP("203.0.113.10").To4()
	otherIP := net.ParseIP("203.0.113.99").To4()
	for _, test := range []struct {
		name  string
		reply func(*responsewriter.ResponseWriter[*Conn])
		want  codes.Code
	}{
		{name: "response", want: codes.Content, reply: func(w *responsewriter.ResponseWriter[*Conn]) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		}},
		// A request code is no response: only an empty ACK is sent.
		{name: "empty acknowledgement", want: codes.Empty, reply: func(w *responsewriter.ResponseWriter[*Conn]) {
			w.Message().SetCode(codes.GET)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.BlockwiseEnable = false
			var cc *Conn
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				// Another request of this connection is received meanwhile.
				cc.setControlInformation(&coapNet.ControlMessage{Dst: otherIP, IfIndex: 6})
				test.reply(w)
			}
			cc = NewConnWithOpts(session, &cfg)
			t.Cleanup(func() { _ = session.Close() })

			req := cc.AcquireMessage(context.Background())
			req.SetType(message.Confirmable)
			req.SetCode(codes.GET)
			req.SetToken(message.Token{1})
			req.SetMessageID(42)
			req.SetControlMessage(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 5})
			cc.ProcessReceivedMessage(req)

			require.Eventually(t, func() bool {
				return session.writtenCount() >= 1
			}, time.Second, 5*time.Millisecond)
			written := session.firstWritten()
			require.Equal(t, test.want, written.Code())
			cm := written.ControlMessage()
			require.NotNil(t, cm)
			require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
			// The peer is routable, so routing picks the interface.
			require.Zero(t, cm.IfIndex)
		})
	}
}

func TestContinuationUsesControlMessageOfItsResponse(t *testing.T) {
	// The request for the next block is sent from the endpoint the received
	// response was sent to, even when another exchange of this connection
	// changed the stored control information meanwhile, and even when the
	// handler installed a message carrying another connection's control
	// message.
	publicIP := net.ParseIP("203.0.113.10").To4()
	otherIP := net.ParseIP("203.0.113.99").To4()
	foreignIP := net.ParseIP("198.51.100.7").To4()
	for _, test := range []struct {
		name       string
		setMessage bool
	}{
		{name: "modified in place"},
		{name: "installed with SetMessage", setMessage: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc, session := newTestConnWithSession(t)
			defer func() { require.NoError(t, cc.Close()) }()

			resp := cc.AcquireMessage(context.Background())
			resp.SetType(message.Acknowledgement)
			resp.SetCode(codes.Content)
			resp.SetToken(message.Token{1})
			resp.SetControlMessage(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 5})
			cc.ProcessReceivedMessageWithHandler(resp, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				// Another exchange of this connection is handled meanwhile.
				cc.setControlInformation(&coapNet.ControlMessage{Dst: otherIP, IfIndex: 6})
				continuation := w.Message()
				if test.setMessage {
					continuation = pool.NewMessage(r.Context())
					continuation.SetControlMessage(&coapNet.ControlMessage{Src: foreignIP, IfIndex: 9})
					w.SetMessage(continuation)
				}
				continuation.SetCode(codes.GET)
				continuation.SetToken(message.Token{2})
				continuation.SetOptionUint32(message.Block2, 0x16)
			})

			require.Eventually(t, func() bool {
				return session.writtenCount() >= 1
			}, time.Second, 5*time.Millisecond)
			written := session.firstWritten()
			require.Equal(t, codes.GET, written.Code())
			cm := written.ControlMessage()
			require.NotNil(t, cm)
			require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
			// The peer is routable, so routing picks the interface.
			require.Zero(t, cm.IfIndex)
		})
	}
}

func TestWriteMessageUsesStoredOriginalDestinationIP(t *testing.T) {
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	// A later datagram from another interface must not redirect this connection.
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 2})
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 3})

	req := cc.AcquireMessage(context.Background())
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.Content)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetToken(token)
	req.SetMessageID(7)

	require.NoError(t, cc.WriteMessage(req))

	written := session.lastWritten()
	require.NotNil(t, written)
	cm := written.ControlMessage()
	require.NotNil(t, cm)
	require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
	require.Zero(t, cm.IfIndex)
}

func TestAsyncPingUsesStoredOriginalDestinationIP(t *testing.T) {
	cc, session := newTestConnWithSession(t)

	publicIP := net.ParseIP("203.0.113.10").To4()
	cc.setControlInformation(&coapNet.ControlMessage{Dst: publicIP, IfIndex: 4})

	cancel, err := cc.AsyncPing(func() {})
	require.NoError(t, err)
	t.Cleanup(cancel)

	written := session.lastWritten()
	require.NotNil(t, written)
	cm := written.ControlMessage()
	require.NotNil(t, cm, "keepalive ping must carry control message with Src set")
	require.True(t, cm.Src.Equal(publicIP), "Src=%v want %v", cm.Src, publicIP)
	require.Zero(t, cm.IfIndex)
	require.Equal(t, codes.Empty, written.Code())
	require.Equal(t, message.Confirmable, written.Type())
}

// tooManyOptionsDatagram returns a confirmable GET with message ID 0x1111 and
// one more empty If-Match option than the decoder stores.
func tooManyOptionsDatagram() []byte {
	datagram := make([]byte, 5+message.MaxDecodedOptions)
	copy(datagram, []byte{0x40, 0x01, 0x11, 0x11, byte(message.IfMatch) << 4})
	return datagram
}

func TestProcessReturnsMalformedMessageErrorForDecodeFailures(t *testing.T) {
	tests := []struct {
		name      string
		datagram  []byte
		wantErr   error
		hasHeader bool
		invalidV  bool
	}{
		{name: "truncated header", datagram: []byte{0x40, 0x00, 0x11}, wantErr: coder.ErrMessageTruncated},
		{name: "truncated token", datagram: []byte{0x42, 0x01, 0x11, 0x11, 0x01}, wantErr: coder.ErrMessageTruncated, hasHeader: true},
		{name: "invalid version", datagram: []byte{0x00, 0x01, 0x11, 0x11}, wantErr: coder.ErrMessageInvalidVersion, invalidV: true},
		{name: "invalid token length", datagram: []byte{0x49, 0x01, 0x11, 0x11}, wantErr: message.ErrInvalidTokenLen, hasHeader: true},
		{name: "option truncated", datagram: []byte{0x40, 0x01, 0x11, 0x11, 0x05}, wantErr: message.ErrOptionTruncated, hasHeader: true},
		{name: "option extended delta truncated", datagram: []byte{0x40, 0x01, 0x11, 0x11, 0xD0}, wantErr: message.ErrOptionTruncated, hasHeader: true},
		{name: "option unexpected extend marker", datagram: []byte{0x40, 0x01, 0x11, 0x11, 0xF0}, wantErr: message.ErrOptionUnexpectedExtendMarker, hasHeader: true},
		{name: "option id overflow", datagram: []byte{0x40, 0x01, 0x11, 0x11, 0xE0, 0xFF, 0xFF}, wantErr: message.ErrOptionNotFound, hasHeader: true},
		{name: "too many options", datagram: tooManyOptionsDatagram(), wantErr: message.ErrTooManyOptions, hasHeader: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, _ := newTestConnWithSession(t)
			err := cc.Process(nil, tt.datagram)
			require.Error(t, err)
			require.ErrorIs(t, err, tt.wantErr)
			var malformedErr *MalformedMessageError
			require.ErrorAs(t, err, &malformedErr)
			require.Equal(t, tt.hasHeader, malformedErr.HasHeader)
			require.Equal(t, tt.invalidV, malformedErr.InvalidVersion)
			if tt.hasHeader {
				require.Equal(t, message.Confirmable, malformedErr.Type)
				require.Equal(t, int32(0x1111), malformedErr.MessageID)
			}
		})
	}
}

func TestProcessNonDecodeErrorsAreNotMalformedMessageError(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	err := cc.Process(nil, make([]byte, session.MaxMessageSize()+1))
	require.Error(t, err)
	var malformedErr *MalformedMessageError
	require.NotErrorAs(t, err, &malformedErr)
}

func TestIsQMulticastRequestCoversBroadcast(t *testing.T) {
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetOptionUint32(message.QBlock2, 0)
	require.True(t, isQMulticastRequest(req, &coapNet.ControlMessage{Dst: net.ParseIP("ff02::fd")}))
	require.True(t, isQMulticastRequest(req, &coapNet.ControlMessage{Dst: net.IPv4(192, 0, 2, 255).To4(), Group: true}))
	require.False(t, isQMulticastRequest(req, &coapNet.ControlMessage{Dst: net.IPv4(192, 0, 2, 1).To4()}))
	require.False(t, isQMulticastRequest(req, nil))
}

// The interface and the source address of a connection do not stay in the message
// that it sent, so another connection sends it with its own ones.
func TestReusedMessageUsesControlMessageOfItsConnection(t *testing.T) {
	local := net.IPv4(192, 0, 2, 1).To4()
	for name, send := range map[string]func(cc *Conn, msg *pool.Message) error{
		"Do": func(cc *Conn, msg *pool.Message) error {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			msg.SetContext(ctx)
			if _, err := cc.Do(msg); !errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("unexpected result of Do: %w", err)
			}
			return nil
		},
		"write": (*Conn).WriteMessage,
		"SendQBlock": func(cc *Conn, msg *pool.Message) error {
			cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
			cc.qBlockwiseMode = blockwise.QBlockwiseAuto
			return cc.SendQBlock(msg)
		},
	} {
		for messageName, controlMessage := range map[string]*coapNet.ControlMessage{
			"new": nil,
			// The control message of a received message tells how it came.
			"received": {Dst: net.IPv4(192, 0, 2, 9), Src: net.IPv4(192, 0, 2, 8), IfIndex: 4},
		} {
			t.Run(name+"/"+messageName, func(t *testing.T) {
				pinned, pinnedSession := newTestConnWithSession(t)
				pinned.interfaceIndex.Store(3)
				routed, routedSession := newTestConnWithSession(t)
				routed.setControlInformation(&coapNet.ControlMessage{Dst: local, IfIndex: 2})

				msg := pool.NewMessage(context.Background())
				msg.SetType(message.NonConfirmable)
				msg.SetCode(codes.GET)
				msg.SetToken(message.Token{1})
				msg.SetControlMessage(controlMessage)
				for _, cc := range []*Conn{pinned, routed} {
					require.NoError(t, send(cc, msg))
					require.Equal(t, controlMessage, msg.ControlMessage())
				}

				require.Equal(t, &coapNet.ControlMessage{IfIndex: 3}, pinnedSession.lastWritten().ControlMessage())
				require.Equal(t, &coapNet.ControlMessage{Src: local}, routedSession.lastWritten().ControlMessage())
			})
		}
	}
}

// The interface and the source address that the caller chose are kept.
func TestWriteMessageKeepsControlMessageOfCaller(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	cc.interfaceIndex.Store(3)
	chosen := &coapNet.ControlMessage{Src: net.IPv4(192, 0, 2, 7), IfIndex: 5}
	msg := pool.NewMessage(context.Background())
	msg.SetType(message.NonConfirmable)
	msg.SetCode(codes.GET)
	msg.SetToken(message.Token{1})
	msg.SetControlMessage(chosen)
	require.NoError(t, cc.WriteMessage(msg))
	require.Equal(t, chosen, session.lastWritten().ControlMessage())
	require.Equal(t, chosen, msg.ControlMessage())
}
