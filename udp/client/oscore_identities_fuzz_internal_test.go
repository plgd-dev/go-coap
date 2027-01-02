package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/identityfuzz"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// fuzzedConn is the connection of an identityfuzz.Fuzzer.
type fuzzedConn struct {
	*Conn
	fuzzer *identityfuzz.Fuzzer
	t      *testing.T
	// paths holds the Uri-Path of the requests by their arrival, under oscoreMu.
	paths   map[uint64]string
	session *recordingSession

	mu sync.Mutex
	// messageID is that of the last response sent.
	messageID int32
}

func (c *fuzzedConn) Receive(request message.Message) {
	request.Type, request.MessageID = message.NonConfirmable, c.GetMessageID()
	msg := c.AcquireMessage(c.Context())
	msg.SetMessage(request)
	datagram, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(c.t, err)
	require.False(c.t, c.processIncomingOSCOREMessage(msg, datagram))
	path, err := msg.Options().GetString(message.URIPath)
	require.NoError(c.t, err)
	c.oscoreMu.Lock()
	c.paths[observationidentity.RequestArrival(msg.Context())] = path
	c.oscoreMu.Unlock()
	c.ProcessReceivedMessageWithHandler(msg, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		c.fuzzer.Arrived()
		c.handleReq(w, r)
	})
}

func (c *fuzzedConn) Write(ctx context.Context, response identityfuzz.Response) error {
	msg := c.AcquireMessage(ctx)
	defer c.ReleaseMessage(msg)
	msg.SetCode(response.Code)
	msg.SetType(message.NonConfirmable)
	msg.SetToken(message.Token(identityfuzz.Token))
	if response.Observe != identityfuzz.NoObserve {
		msg.SetObserve(uint32(response.Observe))
	}
	msg.SetBody(response.Body)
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
	reset := c.AcquireMessage(c.Context())
	defer c.ReleaseMessage(reset)
	reset.SetCode(codes.Empty)
	reset.SetType(message.Reset)
	c.mu.Lock()
	reset.SetMessageID(c.messageID)
	c.mu.Unlock()
	c.handleQNotificationAcknowledgement(reset)
}

func (c *fuzzedConn) FailNextWrite() {
	c.session.setWriteError(&client.RequestNotSentError{Err: context.DeadlineExceeded})
}

// newFuzzedConn returns a connection that sends its messages to fuzzer.
func newFuzzedConn(t *testing.T, fuzzer *identityfuzz.Fuzzer) *fuzzedConn {
	t.Helper()
	conn := &fuzzedConn{t: t, paths: make(map[uint64]string), fuzzer: fuzzer, session: newRecordingSession()}
	conn.session.writeErrorHook = func() { conn.session.setWriteError(nil) }
	conn.session.writeHook = func(msg *pool.Message) {
		conn.mu.Lock()
		conn.messageID = msg.MessageID()
		conn.mu.Unlock()
		sent, err := udpPoolMessageToOSCOREMessage(msg)
		require.NoError(t, err)
		fuzzer.Sent(sent)
	}
	cfg := DefaultConfig
	cfg.OSCORE = identityfuzz.Processor(t)
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.QBlockwiseMode = blockwise.QBlockwiseAuto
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
	conn.Conn = NewConnWithOpts(conn.session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	return conn
}

// Whatever two OSCORE identities do with one token, no response is protected
// for another identity or resource than the one it was written for, nor sent in
// plaintext.
func TestOSCOREIdentitiesRandomly(t *testing.T) {
	qBlock := identityTestModes(t)[3].options[0].Value
	var result identityfuzz.Result
	for seed := range identityfuzz.Rounds(t, 40) {
		for _, byPayload := range []bool{false, true} {
			fuzzer := identityfuzz.New(t, int64(seed), qBlock, byPayload)
			conn := newFuzzedConn(t, fuzzer)
			round := fuzzer.Run(conn, 60, func() { time.Sleep(20 * time.Microsecond) })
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
	require.Positive(t, result.Between)
}

// A client that only refreshes its observation, whatever way its payload comes,
// also if it gives up transfers, gets every notification, though they are written
// without the context of a registration.
func TestOSCOREObservationRefreshedRandomly(t *testing.T) {
	var result identityfuzz.Result
	for seed := range identityfuzz.Rounds(t, 40) {
		fuzzer := identityfuzz.NewRefreshing(t, int64(seed), identityTestModes(t)[3].options[0].Value)
		conn := newFuzzedConn(t, fuzzer)
		round := fuzzer.Run(conn, 60, func() { time.Sleep(20 * time.Microsecond) })
		require.NoError(t, conn.Close())
		require.False(t, t.Failed(), "seed %v", seed)
		result.Add(round)
	}
	t.Logf("%+v", result)
	require.Greater(t, result.Sent, 200)
	require.Greater(t, result.Uploads, 40)
}
