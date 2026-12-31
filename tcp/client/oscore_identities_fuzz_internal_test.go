package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/identityfuzz"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// fuzzedConn is the connection of an identityfuzz.Fuzzer.
type fuzzedConn struct {
	*Conn
	fuzzer *identityfuzz.Fuzzer
	t      *testing.T
	// paths holds the Uri-Path of the requests by their arrival, under oscoreMu.
	paths map[uint64]string
	// notSent makes the next Write end before its frame is written.
	notSent bool
}

// fuzzedTransport sends the frames of a connection to an identityfuzz.Fuzzer.
type fuzzedTransport struct {
	tcpClientWriteRecorder
	sent func(data []byte)
}

func (c *fuzzedTransport) Write(data []byte) (int, error) {
	c.sent(data)
	return len(data), nil
}

func (c *fuzzedConn) Receive(request message.Message) {
	msg := c.AcquireMessage(context.Background())
	msg.SetMessage(request)
	require.NoError(c.t, c.unprotectIncomingRequest(msg))
	path, err := msg.Options().GetString(message.URIPath)
	require.NoError(c.t, err)
	c.oscoreMu.Lock()
	c.paths[c.oscoreRequestArrivals.Load()] = path
	c.oscoreMu.Unlock()
	c.ProcessReceivedMessageWithHandler(msg, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		c.fuzzer.Arrived()
		c.handle(w, r)
	})
}

func (c *fuzzedConn) Write(ctx context.Context, response identityfuzz.Response) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	msg := c.AcquireMessage(ctx)
	defer c.ReleaseMessage(msg)
	msg.SetCode(response.Code)
	msg.SetToken(message.Token(identityfuzz.Token))
	if response.Observe != identityfuzz.NoObserve {
		msg.SetObserve(uint32(response.Observe))
	}
	msg.SetBody(response.Body)
	if c.notSent {
		c.notSent = false
		cancel()
	}
	return c.WriteMessage(msg)
}

func (c *fuzzedConn) Waiting() identityfuzz.WaitingRequest {
	c.oscoreMu.Lock()
	defer c.oscoreMu.Unlock()
	state, pending := c.protectedTokensLocked().Get(identityfuzz.Token, time.Now())
	if state != protectedtokens.Pending {
		return identityfuzz.WaitingRequest{}
	}
	value := identityfuzz.PathOf(c.paths[pending.binding.arrival], func(payload *observationidentity.Payload) bool {
		named := pending.binding.request()
		named.Payload = payload
		return named.Code == codes.FETCH && named.Same(pending.binding.request())
	})
	return identityfuzz.WaitingRequest{
		Client: string(pending.binding.context.RequestInfo().RecipientID), Path: value,
		Registers: pending.registers(), Unknown: !pending.binding.handled.Done(), Ended: !pending.ended.Empty(),
	}
}

func (c *fuzzedConn) Observed() bool {
	c.oscoreMu.Lock()
	defer c.oscoreMu.Unlock()
	_, observed := c.oscoreObservations[identityfuzz.Token]
	return observed
}

func (c *fuzzedConn) CancelObservation() {
	c.Conn.CancelObservation(message.Token(identityfuzz.Token))
}

func (c *fuzzedConn) Reset() {
	// TCP has none (RFC 8323 section 3).
}

func (c *fuzzedConn) FailNextWrite() {
	c.notSent = true
}

// newFuzzedConn returns a connection that sends its messages to fuzzer.
func newFuzzedConn(t *testing.T, fuzzer *identityfuzz.Fuzzer) *fuzzedConn {
	t.Helper()
	conn := &fuzzedConn{t: t, fuzzer: fuzzer, paths: make(map[uint64]string)}
	transport := &fuzzedTransport{sent: func([]byte) {
		// The capabilities of the connection.
	}}
	cfg := DefaultConfig
	cfg.OSCORE = identityfuzz.Processor(t)
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.Errors = func(error) {
		// Many responses are refused.
	}
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		fuzzer.Handle(r, func(response identityfuzz.Response) {
			var options []message.Option
			if response.Observe != identityfuzz.NoObserve {
				options = append(options, message.Option{ID: message.Observe, Value: []byte{byte(response.Observe)}})
			}
			require.NoError(t, w.SetResponse(response.Code, message.TextPlain, response.Body, options...))
		})
	}
	conn.Conn = NewConnWithOpts(coapNet.NewConn(transport), &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	conn.peerBlockWiseTranferEnabled.Store(true)
	transport.sent = func(data []byte) {
		frame := pool.NewMessage(context.Background())
		_, err := frame.UnmarshalWithDecoder(coder.DefaultCoder, data)
		require.NoError(t, err)
		msg, err := poolMessageToOSCOREMessage(frame)
		require.NoError(t, err)
		fuzzer.Sent(msg)
	}
	return conn
}

// Whatever two OSCORE identities do with one token, no response is protected
// for another identity or resource than the one it was written for, nor sent in
// plaintext.
func TestOSCOREIdentitiesRandomly(t *testing.T) {
	var result identityfuzz.Result
	for seed := range identityfuzz.Rounds(t, 40) {
		for _, byPayload := range []bool{false, true} {
			fuzzer := identityfuzz.New(t, int64(seed), nil, byPayload)
			conn := newFuzzedConn(t, fuzzer)
			round := fuzzer.Run(conn, 60, func() {
				// All messages are sent by then.
			})
			require.NoError(t, conn.Close())
			require.False(t, t.Failed(), "seed %v, by payload %v", seed, byPayload)
			result.Add(round)
		}
	}
	t.Logf("%+v", result)
	require.Greater(t, result.Sent, 200)
	require.Greater(t, result.Within, 200)
	require.Greater(t, result.Arriving, 200)
	require.Greater(t, result.Uploads, 100)
}

// A client that only refreshes its observation, whatever way its payload comes,
// also if it gives up transfers, gets every notification, though they are written
// without the context of a registration.
func TestOSCOREObservationRefreshedRandomly(t *testing.T) {
	var result identityfuzz.Result
	for seed := range identityfuzz.Rounds(t, 40) {
		fuzzer := identityfuzz.NewRefreshing(t, int64(seed), nil)
		conn := newFuzzedConn(t, fuzzer)
		round := fuzzer.Run(conn, 60, func() {
			// All messages are sent by then.
		})
		require.NoError(t, conn.Close())
		require.False(t, t.Failed(), "seed %v", seed)
		result.Add(round)
	}
	t.Logf("%+v", result)
	require.Greater(t, result.Sent, 200)
	require.Greater(t, result.Uploads, 40)
}
