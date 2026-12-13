package tcp_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readFramesUntilClose decodes every frame the server sends until it closes
// the connection and returns their codes and payloads.
func readFramesUntilClose(t *testing.T, conn net.Conn, deadline time.Time) ([]codes.Code, [][]byte) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(deadline))
	data, err := io.ReadAll(conn)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		require.FailNow(t, "connection was not closed", "read so far: %x", data)
	}
	// A reset after the server closes still ends the stream.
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
			gotCodes, payloads := readFramesUntilClose(t, conn, deadline)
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
			require.True(t, bytes.Equal([]byte(tt.diagnostic), payloads[1]), "diagnostic %q", payloads[1])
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
	gotCodes, _ := readFramesUntilClose(t, conn, deadline)
	select {
	case <-connClosed:
	case <-ctx.Done():
		require.FailNow(t, "connection was not closed")
	}
	require.Equal(t, []codes.Code{codes.CSM}, gotCodes)
}
