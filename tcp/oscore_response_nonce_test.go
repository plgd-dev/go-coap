package tcp_test

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// oscoreSequence is a sender sequence store that lives longer than a server.
type oscoreSequence struct{ next uint64 }

func (s *oscoreSequence) Reserve() (uint64, error) {
	s.next++
	return s.next - 1, nil
}

// TestOSCORETCPResponseNonceAfterRestart: a server that lost its replay window
// in a restart answers the same frame again with a response that has its own
// Partial IV on the wire, not with the nonce of the first response.
func TestOSCORETCPResponseNonceAfterRestart(t *testing.T) {
	secret := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret: secret, SenderID: []byte("client"), RecipientID: []byte("server"),
		UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	request, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
		Options: message.Options{{ID: message.URIPath, Value: []byte("a")}},
	})
	require.NoError(t, err)
	frame := make([]byte, 1024)
	n, err := coder.DefaultCoder.Encode(request, frame)
	require.NoError(t, err)
	frame = frame[:n]

	sequence := &oscoreSequence{}
	answer := func(payload string) (partialIV []byte) {
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			MasterSecret: secret, SenderID: []byte("server"), RecipientID: []byte("client"),
			SenderSequenceStore: sequence, AcceptReplayStateLoss: true,
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
		require.NoError(t, err)
		listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = listener.Close() }()
		server := tcp.NewServer(
			options.WithOSCORE(processor),
			options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(payload))); errS != nil {
					t.Errorf("set response: %v", errS)
				}
			}),
		)
		serverDone := make(chan error, 1)
		go func() { serverDone <- server.Serve(listener) }()
		defer func() {
			server.Stop()
			require.NoError(t, <-serverDone)
		}()

		conn, err := net.Dial("tcp4", listener.Addr().String())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
		_, err = conn.Write(append(emptyCSM(), frame...))
		require.NoError(t, err)
		var received []byte
		buf := make([]byte, 1024)
		for {
			response := message.Message{Options: make(message.Options, 0, 16)}
			n, err := coder.DefaultCoder.Decode(received, &response)
			if errors.Is(err, message.ErrShortRead) {
				n, err = conn.Read(buf)
				require.NoError(t, err)
				received = append(received, buf[:n]...)
				continue
			}
			require.NoError(t, err)
			received = received[n:]
			if response.Code == codes.CSM {
				continue
			}
			value, err := response.Options.GetBytes(message.OSCORE)
			require.NoError(t, err)
			option, err := oscore.UnmarshalOption(value)
			require.NoError(t, err)
			return option.PartialIV
		}
	}
	require.Equal(t, []byte{0}, answer("first"))
	require.Equal(t, []byte{1}, answer("again"))
}
