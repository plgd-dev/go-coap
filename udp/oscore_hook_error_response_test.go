package udp_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// udpHookErrorPayload stands in for an EDHOC error message.
var udpHookErrorPayload = []byte{0x01, 0x60}

// startUDPHookErrorServer starts a server whose IncomingRequestHook rejects
// every protected request with an error carrying a response with code, kept
// for retransmissions (Retain), and counts the hook calls. OSCORE error
// responses are disabled.
func startUDPHookErrorServer(t *testing.T, code codes.Code) (string, *atomic.Int32) {
	t.Helper()
	return startUDPHookErrorResponseServer(t, oscore.ErrorResponse{Code: code, ContentFormat: message.AppEDHOCCBORSeq, Payload: udpHookErrorPayload, Retain: true})
}

// startUDPHookErrorResponseServer is startUDPHookErrorServer with the whole
// response given.
func startUDPHookErrorResponseServer(t *testing.T, response oscore.ErrorResponse) (string, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		IncomingRequestHook: func(*oscore.Processor, message.Message) (message.Message, error) {
			calls.Add(1)
			return message.Message{}, oscore.WithErrorResponse(errors.New("rejected"), response)
		},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	server := udp.NewServer(
		options.WithOSCORE(processor),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			t.Error("a rejected request reached the handler")
		}),
	)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-done)
	})
	return listener.LocalAddr().String(), &calls
}

// udpProtectedDatagram returns a protected GET with the given type and
// Message ID.
func udpProtectedDatagram(t *testing.T, typ message.Type, mid int32) []byte {
	t.Helper()
	clientContext, _ := newUDPOSCOREContextPair(t, "client", "server")
	protected, _, err := clientContext.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{0x31}})
	require.NoError(t, err)
	protected.Type = typ
	protected.MessageID = mid
	datagram := make([]byte, 1024)
	n, err := coder.DefaultCoder.Encode(protected, datagram)
	require.NoError(t, err)
	return datagram[:n]
}

// readUDPResponse returns the next datagram on conn, or nil when none
// arrives within wait.
func readUDPResponse(t *testing.T, conn *net.UDPConn, wait time.Duration) []byte {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return nil
	}
	require.NoError(t, err)
	return buf[:n]
}

// TestOSCOREUDPHookErrorResponse: a Confirmable protected request that the
// IncomingRequestHook rejects with an error carrying a response gets that
// response, unprotected, although OSCORE error responses are disabled, and a
// retransmission gets the same response without running the hook again.
func TestOSCOREUDPHookErrorResponse(t *testing.T) {
	addr, calls := startUDPHookErrorServer(t, codes.BadRequest)
	conn, err := net.Dial("udp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	udpConn := conn.(*net.UDPConn)

	datagram := udpProtectedDatagram(t, message.Confirmable, 0x1234)
	responses := make([][]byte, 0, 2)
	for range 2 {
		_, err = udpConn.Write(datagram)
		require.NoError(t, err)
		resp := readUDPResponse(t, udpConn, 2*time.Second)
		require.NotNil(t, resp)
		responses = append(responses, resp)
	}
	require.Equal(t, responses[0], responses[1])
	require.EqualValues(t, 1, calls.Load())

	resp := message.Message{Options: make(message.Options, 0, 8)}
	_, err = coder.DefaultCoder.Decode(responses[0], &resp)
	require.NoError(t, err)
	require.Equal(t, message.Acknowledgement, resp.Type)
	require.Equal(t, int32(0x1234), resp.MessageID)
	require.Equal(t, message.Token{0x31}, resp.Token)
	require.Equal(t, codes.BadRequest, resp.Code)
	require.False(t, resp.Options.HasOption(message.OSCORE))
	format, err := resp.Options.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppEDHOCCBORSeq, format)
	require.Equal(t, udpHookErrorPayload, resp.Payload)
}

// TestOSCOREUDPHookErrorResponseWithoutPayload: a response without a payload,
// such as the 5.00 to a combined request whose OSCORE context could not be
// added, is sent without a Content-Format, and a retransmission gets the same
// response without running the hook again.
func TestOSCOREUDPHookErrorResponseWithoutPayload(t *testing.T) {
	addr, calls := startUDPHookErrorResponseServer(t, oscore.ErrorResponse{Code: codes.InternalServerError, Retain: true})
	conn, err := net.Dial("udp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	udpConn := conn.(*net.UDPConn)

	datagram := udpProtectedDatagram(t, message.Confirmable, 0x1235)
	responses := make([][]byte, 0, 2)
	for range 2 {
		_, err = udpConn.Write(datagram)
		require.NoError(t, err)
		resp := readUDPResponse(t, udpConn, 2*time.Second)
		require.NotNil(t, resp)
		responses = append(responses, resp)
	}
	require.Equal(t, responses[0], responses[1])
	require.EqualValues(t, 1, calls.Load())

	resp := message.Message{Options: make(message.Options, 0, 8)}
	_, err = coder.DefaultCoder.Decode(responses[0], &resp)
	require.NoError(t, err)
	require.Equal(t, message.Acknowledgement, resp.Type)
	require.Equal(t, int32(0x1235), resp.MessageID)
	require.Equal(t, codes.InternalServerError, resp.Code)
	require.False(t, resp.Options.HasOption(message.OSCORE))
	require.False(t, resp.Options.HasOption(message.ContentFormat))
	require.Empty(t, resp.Payload)
}

// TestOSCOREUDPHookErrorResponseNonConfirmable: a Non-confirmable request
// gets the response as a Non-confirmable message with its own Message ID.
func TestOSCOREUDPHookErrorResponseNonConfirmable(t *testing.T) {
	addr, calls := startUDPHookErrorServer(t, codes.BadRequest)
	conn, err := net.Dial("udp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.Write(udpProtectedDatagram(t, message.NonConfirmable, 0x1234))
	require.NoError(t, err)
	datagram := readUDPResponse(t, conn.(*net.UDPConn), 2*time.Second)
	require.NotNil(t, datagram)
	resp := message.Message{Options: make(message.Options, 0, 8)}
	_, err = coder.DefaultCoder.Decode(datagram, &resp)
	require.NoError(t, err)
	require.Equal(t, message.NonConfirmable, resp.Type)
	require.Equal(t, codes.BadRequest, resp.Code)
	require.Equal(t, udpHookErrorPayload, resp.Payload)
	require.EqualValues(t, 1, calls.Load())
}

// TestOSCOREUDPHookErrorResponseNotSent: no response goes to a request
// whose hook error carries a code that is not an error.
func TestOSCOREUDPHookErrorResponseNotSent(t *testing.T) {
	for _, test := range []struct {
		name string
		code codes.Code
		typ  message.Type
	}{
		{"success code", codes.Content, message.Confirmable},
		{"success code non-confirmable", codes.Content, message.NonConfirmable},
	} {
		t.Run(test.name, func(t *testing.T) {
			addr, calls := startUDPHookErrorServer(t, test.code)
			conn, err := net.Dial("udp", addr)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			_, err = conn.Write(udpProtectedDatagram(t, test.typ, 0x1234))
			require.NoError(t, err)
			require.Nil(t, readUDPResponse(t, conn.(*net.UDPConn), 300*time.Millisecond))
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// TestOSCOREUDPHookErrorResponseClient: a go-coap client gets a 4.00
// response as an unprotected processing error.
func TestOSCOREUDPHookErrorResponseClient(t *testing.T) {
	addr, _ := startUDPHookErrorServer(t, codes.BadRequest)
	clientContext, _ := newUDPOSCOREContextPair(t, "client", "server")
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := udp.Dial(addr, options.WithOSCORE(processor))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.BadRequest, resp.Code())
	require.True(t, oscore.IsUnprotectedProcessingError(resp.Context()))
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.True(t, bytes.Equal(udpHookErrorPayload, body))
}
