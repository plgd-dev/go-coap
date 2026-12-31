package udp

import (
	"bytes"
	"context"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/require"
)

func TestClientConnSurvivesICMPPortUnreachable(t *testing.T) {
	unused, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := unused.LocalAddr().String()
	require.NoError(t, unused.Close())

	readErrors := make(chan error, 10)
	cc, err := Dial(addr, options.WithErrors(func(err error) {
		select {
		case readErrors <- err:
		default:
		}
	}))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, err = cc.Get(ctx, "/a")
	cancel()
	require.Error(t, err)

	select {
	case readErr := <-readErrors:
		require.True(t, coapNet.IsPeerUnreachableError(readErr), "%v", readErr)
	case <-time.After(time.Second):
		t.Fatal("client did not report the ICMP port-unreachable error")
	}
	require.NoError(t, cc.Context().Err())

	listener, err := coapNet.NewListenUDP("udp4", addr)
	require.NoError(t, err)

	router := mux.NewRouter()
	require.NoError(t, router.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a"))); errS != nil {
			t.Errorf("cannot set response: %v", errS)
		}
	})))
	srv := NewServer(options.WithMux(router))
	defer srv.Stop()
	go func() {
		_ = srv.Serve(listener)
	}()

	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/a")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
}

// TestClientConnSurvivesICMPErrorWithFullSendBuffer verifies that the session
// also outlives an ICMP error that reaches its socket while half or more of
// the send buffer is in use. In that state the runtime poller refuses every
// read until the socket's next event.
func TestClientConnSurvivesICMPErrorWithFullSendBuffer(t *testing.T) {
	unused, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := unused.LocalAddr().String()
	require.NoError(t, unused.Close())

	setsockopt := func(c syscall.RawConn, level, opt, value int) {
		require.NoError(t, c.Control(func(fd uintptr) {
			require.NoError(t, syscall.SetsockoptInt(int(fd), level, opt, value))
		}))
	}
	reuse := func(_, _ string, c syscall.RawConn) error {
		setsockopt(c, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		return nil
	}
	// The provoker shares the session's address pair. What it sends draws the
	// ICMP errors, and Linux hands them to whichever socket was bound last.
	provoker, err := (&net.Dialer{Control: reuse}).Dial("udp4", addr)
	require.NoError(t, err)
	defer func() { _ = provoker.Close() }()
	c, err := (&net.Dialer{Control: reuse, LocalAddr: provoker.LocalAddr()}).Dial("udp4", addr)
	require.NoError(t, err)
	conn, ok := c.(*net.UDPConn)
	require.True(t, ok)

	// Like a datagram stuck in a queue, a corked one keeps its share of the
	// send buffer.
	const udpCork = 1
	raw, err := conn.SyscallConn()
	require.NoError(t, err)
	require.NoError(t, conn.SetWriteBuffer(4096))
	setsockopt(raw, syscall.IPPROTO_UDP, udpCork, 1)
	_, err = conn.Write(make([]byte, 6000))
	require.NoError(t, err)

	readErrors := make(chan error, 10)
	cc := Client(conn, options.WithCloseSocket(), options.WithErrors(func(err error) {
		select {
		case readErrors <- err:
		default:
		}
	}))
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()
	time.Sleep(50 * time.Millisecond) // by now the session is blocked in its read

	_, err = provoker.Write([]byte{0})
	require.NoError(t, err)
	select {
	case readErr := <-readErrors:
		require.True(t, coapNet.IsPeerUnreachableError(readErr), "%v", readErr)
	case <-time.After(time.Second):
		t.Fatal("client did not report the ICMP port-unreachable error")
	}
	select {
	case <-cc.Done():
		t.Fatal("client session ended after an ICMP port unreachable")
	case <-time.After(200 * time.Millisecond):
	}

	// Reading works again: a ping to the session is answered with a Reset.
	peer, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	defer func() { _ = peer.Close() }()
	setsockopt(raw, syscall.IPPROTO_UDP, udpCork, 0)
	_, err = peer.WriteTo([]byte{0x40, 0x00, 0x12, 0x34}, conn.LocalAddr())
	require.NoError(t, err)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 8192)
	for n := 0; n != 4; { // the datagram released by the uncork is passed over
		n, _, err = peer.ReadFrom(buf)
		require.NoError(t, err)
	}
	require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, buf[:4])
}
