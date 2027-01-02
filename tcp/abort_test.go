package tcp_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readUntilClose reads conn until the server closes it or deadline passes,
// and returns the data and the error that ended the read, nil for a clean EOF.
// It makes no assertions, so it can run outside the test goroutine.
func readUntilClose(conn net.Conn, deadline time.Time) ([]byte, error) {
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	return io.ReadAll(conn)
}

// decodeFrames decodes the frames read until the server closed the connection
// and returns their codes and payloads.
func decodeFrames(t *testing.T, data []byte, readErr error) ([]codes.Code, [][]byte) {
	t.Helper()
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		require.FailNow(t, "connection was not closed", "read so far: %x", data)
	}
	var gotCodes []codes.Code
	var payloads [][]byte
	for len(data) > 0 {
		var header coder.MessageHeader
		_, err := coder.DefaultCoder.DecodeHeader(data, &header)
		require.NoError(t, err)
		require.LessOrEqual(t, int(header.MessageLength), len(data))
		var m message.Message
		_, err = coder.DefaultCoder.Decode(data[:header.MessageLength], &m)
		require.NoError(t, err)
		gotCodes = append(gotCodes, m.Code)
		payloads = append(payloads, m.Payload)
		data = data[header.MessageLength:]
	}
	return gotCodes, payloads
}

// readFramesUntilClose decodes every frame the server sends until it closes
// the connection and returns their codes and payloads, and the error that
// ended the read, nil for a clean EOF; a reset after the server closes still
// ends the stream.
func readFramesUntilClose(t *testing.T, conn net.Conn, deadline time.Time) ([]codes.Code, [][]byte, error) {
	t.Helper()
	data, readErr := readUntilClose(conn, deadline)
	gotCodes, payloads := decodeFrames(t, data, readErr)
	return gotCodes, payloads, readErr
}

// emptyCSM returns the CSM that a client has to send first, without options.
func emptyCSM() []byte {
	return []byte{0x00, byte(codes.CSM)}
}

// The first message of a client must be a CSM, over TCP and TLS. Otherwise the
// server sends an Abort and its handler gets nothing.
func TestServerRequiresCSMFirst(t *testing.T) {
	get := []byte{0x00, byte(codes.GET)}
	for _, tt := range []struct {
		name    string
		data    []byte
		opts    []server.Option
		handled bool
		// silent tells that the server closes the connection without an Abort.
		silent bool
	}{
		{name: "CSM", data: append(emptyCSM(), get...), handled: true},
		{name: "request", data: get},
		{name: "empty message", data: slices.Concat([]byte{0x00, byte(codes.Empty)}, emptyCSM(), get)},
		{name: "ping", data: slices.Concat([]byte{0x00, byte(codes.Ping)}, emptyCSM(), get)},
		{name: "abort", data: slices.Concat([]byte{0x00, byte(codes.Abort)}, emptyCSM(), get), silent: true},
		// It decodes as a message with code 2.21 and one option.
		{name: "HTTP", data: append([]byte("PUT /pu"), get...)},
		{
			name: "request to a server that ignores the CSM", data: get,
			opts: []server.Option{options.WithDisablePeerTCPSignalMessageCSMs()}, handled: true,
		},
	} {
		for _, secure := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/TLS=%t", tt.name, secure), func(t *testing.T) {
				testServerFirstMessage(t, tt.data, secure, tt.opts, tt.handled, tt.silent)
			})
		}
	}
}

func testServerFirstMessage(t *testing.T, data []byte, secure bool, opts []server.Option, handled, silent bool) {
	var listener server.Listener
	var addr net.Addr
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	if secure {
		l, errL := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
		require.NoError(t, errL)
		listener, addr = l, l.Addr()
	} else {
		l, errL := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
		require.NoError(t, errL)
		listener, addr = l, l.Addr()
	}
	var requests atomic.Int32
	s := tcp.NewServer(append(opts, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		requests.Add(1)
		assert.NoError(t, w.Conn().Close())
	}))...)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()

	conn, err := net.Dial("tcp4", addr.String())
	require.NoError(t, err)
	if secure {
		conn = tls.Client(conn, clientCfg)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Write(data)
	require.NoError(t, err)
	gotCodes, payloads, _ := readFramesUntilClose(t, conn, time.Now().Add(8*time.Second))
	if handled {
		require.EqualValues(t, 1, requests.Load())
		require.NotContains(t, gotCodes, codes.Abort)
		return
	}
	require.Zero(t, requests.Load())
	if silent {
		require.Equal(t, []codes.Code{codes.CSM}, gotCodes)
		return
	}
	require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
	require.Equal(t, "first message is not a CSM", string(payloads[1]))
}

func TestServerSendsAbortOnMalformedMessage(t *testing.T) {
	const (
		formatError = "message format error"
		tooLarge    = "message too large"
	)
	// Declares a 4 GiB message, more than the length can represent.
	unrepresentable := []byte{0xf1}
	unrepresentable = binary.BigEndian.AppendUint32(unrepresentable, 1<<32-coder.MessageLength15Base)
	unrepresentable = append(unrepresentable, byte(codes.GET), 0x01)
	// The same unrepresentable length on an Abort.
	unrepresentableAbort := bytes.Clone(unrepresentable)
	unrepresentableAbort[5] = byte(codes.Abort)
	// Declares a 16 MiB message, above the default MaxMessageSize.
	oversized := []byte{0xf0}
	oversized = binary.BigEndian.AppendUint32(oversized, 16<<20)
	oversized = append(oversized, byte(codes.GET))
	oversizedAbort := bytes.Clone(oversized)
	oversizedAbort[5] = byte(codes.Abort)

	tests := []struct {
		name       string
		frame      []byte
		wantAbort  bool
		diagnostic string
	}{
		{
			// Len=1, TKL=0, GET, then an option byte whose delta needs an
			// extended byte that is missing.
			name:       "truncated option",
			frame:      []byte{0x10, byte(codes.GET), 0xd0},
			wantAbort:  true,
			diagnostic: formatError,
		},
		{
			// TKL values 9-15 are reserved.
			name:       "reserved token length",
			frame:      []byte{0x0f, byte(codes.GET)},
			wantAbort:  true,
			diagnostic: formatError,
		},
		{
			name:       "unrepresentable message length",
			frame:      unrepresentable,
			wantAbort:  true,
			diagnostic: tooLarge,
		},
		{
			name:       "message too large",
			frame:      oversized,
			wantAbort:  true,
			diagnostic: tooLarge,
		},
		{
			// No Abort answers a malformed Abort.
			name:  "malformed abort",
			frame: []byte{0x10, byte(codes.Abort), 0xd0},
		},
		{
			name:  "abort too large",
			frame: oversizedAbort,
		},
		{
			// Nor an Abort whose header is invalid, once its code is known.
			name:  "abort with reserved token length",
			frame: []byte{0x0f, byte(codes.Abort)},
		},
		{
			name:  "abort with unrepresentable message length",
			frame: unrepresentableAbort,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ld, err := coapNet.NewTCPListener("tcp4", "")
			require.NoError(t, err)
			defer func() {
				errC := ld.Close()
				require.NoError(t, errC)
			}()

			var handlerCalled atomic.Bool
			connClosed := make(chan struct{})
			sd := tcp.NewServer(
				options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
					handlerCalled.Store(true)
				}),
				options.WithOnNewConn(func(cc *client.Conn) {
					cc.AddOnClose(func() {
						close(connClosed)
					})
				}),
			)
			var serverWg sync.WaitGroup
			defer func() {
				sd.Stop()
				serverWg.Wait()
			}()
			serverWg.Add(1)
			go func() {
				defer serverWg.Done()
				errS := sd.Serve(ld)
				assert.NoError(t, errS)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			dialer := net.Dialer{}
			conn, err := dialer.DialContext(ctx, "tcp", ld.Addr().String())
			require.NoError(t, err)
			defer func() {
				_ = conn.Close()
			}()

			_, err = conn.Write(tt.frame)
			require.NoError(t, err)

			deadline, _ := ctx.Deadline()
			gotCodes, payloads, _ := readFramesUntilClose(t, conn, deadline)
			// A peer closes once it has read the Abort, which ends the drain
			// of the server.
			_ = conn.Close()
			select {
			case <-connClosed:
			case <-ctx.Done():
				require.FailNow(t, "connection was not closed")
			}
			require.False(t, handlerCalled.Load())

			// The server opens with its CSM.
			require.NotEmpty(t, gotCodes)
			require.Equal(t, codes.CSM, gotCodes[0])
			if !tt.wantAbort {
				require.Equal(t, []codes.Code{codes.CSM}, gotCodes)
				return
			}
			require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
			require.Equal(t, tt.diagnostic, string(payloads[1]))
		})
	}
}

func TestServerDoesNotSendAbortOnPeerClose(t *testing.T) {
	ld, err := coapNet.NewTCPListener("tcp4", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	connClosed := make(chan struct{})
	sd := tcp.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				close(connClosed)
			})
		}),
	)
	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", ld.Addr().String())
	require.NoError(t, err)
	tcpConn, ok := conn.(*net.TCPConn)
	require.True(t, ok)
	defer func() {
		_ = conn.Close()
	}()

	// Half-close: the server reads EOF but can still write to this side.
	require.NoError(t, tcpConn.CloseWrite())

	deadline, _ := ctx.Deadline()
	gotCodes, _, _ := readFramesUntilClose(t, conn, deadline)
	select {
	case <-connClosed:
	case <-ctx.Done():
		require.FailNow(t, "connection was not closed")
	}
	require.Equal(t, []codes.Code{codes.CSM}, gotCodes)
}

func TestServerAbortReachesPeerThatKeepsSending(t *testing.T) {
	ld, err := coapNet.NewTCPListener("tcp4", "")
	require.NoError(t, err)
	defer func() {
		_ = ld.Close()
	}()
	connClosed := make(chan struct{})
	sd := tcp.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				close(connClosed)
			})
		}),
	)
	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = conn.Close()
	}()

	// A header above MaxMessageSize followed by part of its body, which the
	// server has not read when it decides. Closing with that data unread
	// resets the connection, and the reset discards the Abort that this peer
	// has not read yet.
	frame := []byte{0xf0}
	frame = binary.BigEndian.AppendUint32(frame, 16<<20)
	frame = append(frame, byte(codes.GET))
	frame = append(frame, make([]byte, 512<<10)...)
	_, err = conn.Write(frame)
	require.NoError(t, err)
	// Read only once the server has closed; this peer does not close first,
	// so the drain of the server ends with its timeout.
	select {
	case <-connClosed:
	case <-ctx.Done():
		require.FailNow(t, "connection was not closed")
	}
	deadline, _ := ctx.Deadline()
	gotCodes, payloads, readErr := readFramesUntilClose(t, conn, deadline)
	// The server shuts down writing and drains, so its close is a clean EOF,
	// not a reset that could have discarded the Abort.
	require.NoError(t, readErr)
	require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
	require.Equal(t, "message too large", string(payloads[1]))
}

func TestClientSendsAbortOnMalformedMessage(t *testing.T) {
	ld, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		_ = ld.Close()
	}()
	type result struct {
		data []byte
		err  error
	}
	served := make(chan result, 1)
	go func() {
		conn, errA := ld.Accept()
		if errA != nil {
			served <- result{err: errA}
			return
		}
		defer func() {
			_ = conn.Close()
		}()
		// A truncated option.
		_, _ = conn.Write([]byte{0x10, byte(codes.GET), 0xd0})
		data, errR := readUntilClose(conn, time.Now().Add(8*time.Second))
		served <- result{data: data, err: errR}
	}()

	cc, err := tcp.Dial(ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
	}()
	select {
	case <-cc.Done():
	case <-time.After(8 * time.Second):
		require.FailNow(t, "the client did not close the connection")
	}
	r := <-served
	gotCodes, payloads := decodeFrames(t, r.data, r.err)
	// The client opens with its CSM, then rejects the message.
	require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
	require.Equal(t, "message format error", string(payloads[1]))
}

func TestClientOverCallerSocketEndsTransportAfterAbort(t *testing.T) {
	ld, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		_ = ld.Close()
	}()
	type result struct {
		data []byte
		err  error
	}
	served := make(chan result, 1)
	go func() {
		conn, errA := ld.Accept()
		if errA != nil {
			served <- result{err: errA}
			return
		}
		defer func() {
			_ = conn.Close()
		}()
		// A truncated option.
		_, _ = conn.Write([]byte{0x10, byte(codes.GET), 0xd0})
		data, errR := readUntilClose(conn, time.Now().Add(8*time.Second))
		served <- result{data: data, err: errR}
	}()

	dialer := net.Dialer{}
	conn, err := dialer.Dial("tcp4", ld.Addr().String())
	require.NoError(t, err)
	// The session does not close a socket passed to tcp.Client.
	defer func() {
		_ = conn.Close()
	}()
	cc, err := tcp.Client(conn)
	require.NoError(t, err)
	select {
	case <-cc.Done():
	case <-time.After(8 * time.Second):
		require.FailNow(t, "the client did not end the session")
	}
	// The peer reads the Abort and then the end of the transport, although
	// the socket stays open for its owner.
	r := <-served
	require.NoError(t, r.err)
	gotCodes, payloads := decodeFrames(t, r.data, r.err)
	require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
	require.Equal(t, "message format error", string(payloads[1]))
}

func TestTLSServerSendsAbortOnMalformedMessage(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	ld, err := coapNet.NewTLSListener("tcp4", "", serverCfg)
	require.NoError(t, err)
	defer func() {
		_ = ld.Close()
	}()
	var handlerCalled atomic.Bool
	sd := tcp.NewServer(options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
		handlerCalled.Store(true)
	}))
	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dialer := tls.Dialer{Config: clientCfg}
	conn, err := dialer.DialContext(ctx, "tcp4", ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = conn.Close()
	}()
	// A truncated option.
	_, err = conn.Write([]byte{0x10, byte(codes.GET), 0xd0})
	require.NoError(t, err)
	deadline, _ := ctx.Deadline()
	gotCodes, payloads, readErr := readFramesUntilClose(t, conn, deadline)
	// The server ends the transport with close_notify.
	require.NoError(t, readErr)
	require.Equal(t, []codes.Code{codes.CSM, codes.Abort}, gotCodes)
	require.Equal(t, "message format error", string(payloads[1]))
	require.False(t, handlerCalled.Load())
}
