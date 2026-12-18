package dtls_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// RFC 7252 §4.1-§4.3 over a DTLS session: a Confirmable message with code
// 0.00 that carries a token gets an Empty RST with its Message ID and never
// reaches the handler, a Non-confirmable message with code 0.00 gets no reply,
// and the session keeps processing datagrams afterwards.
func TestServerRejectsNonEmptyMessagesWithCodeEmpty(t *testing.T) {
	b := newBlockedHandlerServer(t)
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	// CON 0.00, TKL=2, MID 0x1234, token 0xcafe.
	_, err := b.clientSide.Write([]byte{0x42, 0x00, 0x12, 0x34, 0xca, 0xfe})
	require.NoError(t, err)
	// NON 0.00, MID 0x1235: a Non-confirmable message must not be Empty.
	_, err = b.clientSide.Write([]byte{0x50, 0x00, 0x12, 0x35})
	require.NoError(t, err)
	// NON 0.00 with a token, MID 0x1236.
	_, err = b.clientSide.Write([]byte{0x52, 0x00, 0x12, 0x36, 0xca, 0xfe})
	require.NoError(t, err)
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Time{}))

	select {
	case datagram := <-b.received:
		require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, datagram, "expected an Empty RST with the message MID")
	case <-time.After(Timeout):
		t.Fatal("no reset for the Confirmable message with code 0.00 and a token")
	}
	// The ping is answered once the datagrams before it have been processed:
	// nothing else may have been sent in between.
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	_, err = b.clientSide.Write([]byte{0x40, 0x00, 0xff, 0xfe})
	require.NoError(t, err)
	select {
	case datagram := <-b.received:
		require.True(t, bytes.Equal([]byte{0x70, 0x00, 0xff, 0xfe}, datagram), "unexpected datagram % x", datagram)
	case <-time.After(Timeout):
		t.Fatal("the session stopped processing datagrams")
	}
	select {
	case <-b.conHandled:
		t.Fatal("the handler must not see a Confirmable message with code 0.00")
	default:
	}
	// The handler runs from the received message queue, in order, and blocks
	// on any Non-confirmable message. A marker CON GET is handled only if no
	// NON 0.00 reached the queue before it.
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	_, err = b.clientSide.Write([]byte{0x40, 0x01, 0x12, 0x37})
	require.NoError(t, err)
	select {
	case <-b.conHandled:
	case <-time.After(Timeout):
		t.Fatal("the marker request was not handled: a Non-confirmable message with code 0.00 reached the handler")
	}
	require.Zero(t, b.nonHandled.Load(), "the handler must not see a Non-confirmable message with code 0.00")
}
