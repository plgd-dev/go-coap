package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

type tcpClientWriteRecorder struct {
	net.Conn
	writes [][]byte
}

type tcpClientWriteDeadlineFailure struct {
	net.Conn
	writeDeadline time.Time
}

func (c *tcpClientWriteDeadlineFailure) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func (c *tcpClientWriteDeadlineFailure) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.writeDeadline = deadline
	}
	return nil
}

func (c *tcpClientWriteRecorder) Write(p []byte) (int, error) {
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (c *tcpClientWriteRecorder) Read([]byte) (int, error) { return 0, io.EOF }
func (c *tcpClientWriteRecorder) Close() error             { return nil }
func (c *tcpClientWriteRecorder) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
}

func (c *tcpClientWriteRecorder) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}
}
func (c *tcpClientWriteRecorder) SetDeadline(time.Time) error      { return nil }
func (c *tcpClientWriteRecorder) SetReadDeadline(time.Time) error  { return nil }
func (c *tcpClientWriteRecorder) SetWriteDeadline(time.Time) error { return nil }

func TestUnmatchedResponseCannotTriggerAnotherResponse(t *testing.T) {
	for _, test := range []struct {
		name         string
		responseCode codes.Code
		wantWrites   int
	}{
		{name: "response dropped", responseCode: codes.NotFound},
		{name: "request class message preserved", responseCode: codes.GET, wantWrites: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &tcpClientWriteRecorder{}
			cfg := DefaultConfig
			cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			transport.writes = nil

			req := cc.AcquireMessage(context.Background())
			req.SetCode(codes.Content)
			req.SetToken([]byte{1})
			cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.Message().SetCode(test.responseCode)
			})

			require.Len(t, transport.writes, test.wantWrites)
			if test.wantWrites == 0 {
				return
			}
			response := pool.NewMessage(context.Background())
			_, err := response.UnmarshalWithDecoder(coder.DefaultCoder, transport.writes[0])
			require.NoError(t, err)
			require.Equal(t, test.responseCode, response.Code())
		})
	}
}

func TestRequestWithPendingTokenIsNotResponse(t *testing.T) {
	requestHandlerCalls := 0
	cfg := DefaultConfig
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		requestHandlerCalls++
	}
	transport := &tcpClientWriteRecorder{}
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	token := message.Token{0x42}
	responseHandlerCalls := 0
	cc.tokenHandlerContainer.Store(string(token), func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		responseHandlerCalls++
	})
	writerMessage := pool.NewMessage(context.Background())
	defer cc.ReleaseMessage(writerMessage)
	writer := responsewriter.New(writerMessage, cc)

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken(token)
	cc.handleResponse(writer, request, true)
	require.Equal(t, 1, requestHandlerCalls)
	require.Zero(t, responseHandlerCalls)
	_, pending := cc.tokenHandlerContainer.Load(string(token))
	require.True(t, pending, "a peer request must not consume the pending response handler")

	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	cc.handleResponse(writer, response, true)
	require.Equal(t, 1, responseHandlerCalls)

	// 2.00 is an unassigned code of the success response class (RFC 7252 §5.9).
	cc.tokenHandlerContainer.Store(string(token), func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		responseHandlerCalls++
	})
	genericSuccess := pool.NewMessage(context.Background())
	genericSuccess.SetCode(codes.ResponseClassMin)
	genericSuccess.SetToken(token)
	cc.handleResponse(writer, genericSuccess, true)
	require.Equal(t, 2, responseHandlerCalls)
	require.Equal(t, 1, requestHandlerCalls)
}

func TestPongWithPendingTokenIsNotResponse(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	token := message.Token{0x42}
	responseHandlerCalls := 0
	cc.tokenHandlerContainer.Store(string(token), func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		responseHandlerCalls++
	})

	pong := cc.AcquireMessage(context.Background())
	pong.SetCode(codes.Pong)
	pong.SetToken(token)
	require.True(t, cc.handleSignals(pong))

	require.Zero(t, responseHandlerCalls, "a peer Pong must not consume the pending response handler")
	_, pending := cc.tokenHandlerContainer.Load(string(token))
	require.True(t, pending, "the response handler of the request must stay registered")
}

func TestPongCompletesPendingPing(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	receivedPongs := 0
	cancelPing, err := cc.AsyncPing(func() { receivedPongs++ })
	require.NoError(t, err)
	defer cancelPing()

	require.Len(t, transport.writes, 1)
	ping := pool.NewMessage(context.Background())
	_, err = ping.UnmarshalWithDecoder(coder.DefaultCoder, transport.writes[0])
	require.NoError(t, err)
	require.Equal(t, codes.Ping, ping.Code())

	pong := cc.AcquireMessage(context.Background())
	pong.SetCode(codes.Pong)
	pong.SetToken(ping.Token())
	require.True(t, cc.handleSignals(pong))
	require.Equal(t, 1, receivedPongs)
}

func TestSetMessageWritesWithClientConnectionContext(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	sourceCtx, cancelSource := context.WithCancel(context.Background())
	cancelSource()
	req := cc.AcquireMessage(cc.Context())
	req.SetCode(codes.GET)
	req.SetToken([]byte{1})
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		response := pool.NewMessage(sourceCtx)
		response.SetCode(codes.Content)
		response.SetToken([]byte{1})
		w.SetMessage(response)
	})

	require.Len(t, transport.writes, 1)
	require.NoError(t, cc.Context().Err(), "a canceled source context must not close this connection")
}

// expiredDeadlineContext stands for an exchange context whose deadline has
// passed while its own timer has not canceled it yet.
type expiredDeadlineContext struct {
	context.Context
}

func (expiredDeadlineContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

// processBlock2Continuation lets cc receive a Block2 response carrying
// transferCtx, the context of the request that started the transfer, and has
// the handler set the request for the next block.
func processBlock2Continuation(transferCtx context.Context, cc *Conn) {
	resp := cc.AcquireMessage(transferCtx)
	resp.SetCode(codes.Content)
	resp.SetToken([]byte{1})
	cc.ProcessReceivedMessageWithHandler(resp, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		continuation := pool.NewMessage(r.Context())
		continuation.SetCode(codes.GET)
		continuation.SetToken([]byte{2})
		continuation.SetOptionUint32(message.Block2, 0x16)
		w.SetMessage(continuation)
	})
}

func TestBlock2ContinuationKeepsTransferContext(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name        string
		transferCtx context.Context
		wantWrites  int
	}{
		{name: "live transfer is continued", transferCtx: context.Background(), wantWrites: 1},
		// The application gave up on the transfer; only this exchange ends.
		{name: "canceled transfer is abandoned", transferCtx: canceled},
		{name: "expired transfer is abandoned", transferCtx: expiredDeadlineContext{Context: context.Background()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &tcpClientWriteRecorder{}
			cfg := DefaultConfig
			cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			transport.writes = nil

			processBlock2Continuation(test.transferCtx, cc)

			require.Len(t, transport.writes, test.wantWrites)
			require.NoError(t, cc.Context().Err(), "the transfer context must not close this connection")
		})
	}
}

// tcpClientWriteBlocker blocks each write until its write deadline passes.
type tcpClientWriteBlocker struct {
	tcpClientWriteRecorder
	deadline chan time.Time
}

func (c *tcpClientWriteBlocker) SetWriteDeadline(deadline time.Time) error {
	select {
	case <-c.deadline:
	default:
	}
	c.deadline <- deadline
	return nil
}

func (c *tcpClientWriteBlocker) Write([]byte) (int, error) {
	deadline := <-c.deadline
	if !deadline.IsZero() {
		time.Sleep(time.Until(deadline))
	}
	return 0, os.ErrDeadlineExceeded
}

// tcpClientPartialWrite writes part of a frame, then runs onWrite and fails.
type tcpClientPartialWrite struct {
	tcpClientWriteRecorder
	onWrite func()
}

func (c *tcpClientPartialWrite) Write(p []byte) (int, error) {
	c.onWrite()
	return len(p) / 2, errors.New("connection broken")
}

func TestBlock2ContinuationWriteFailureClosesConnection(t *testing.T) {
	t.Run("server write timeout", func(t *testing.T) {
		transport := &tcpClientWriteBlocker{deadline: make(chan time.Time, 1)}
		cfg := DefaultConfig
		cfg.DisableTCPSignalMessageCSM = true
		cfg.WriteTimeout = 50 * time.Millisecond
		cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
		defer func() { _ = cc.Close() }()

		processBlock2Continuation(context.Background(), cc)

		require.Error(t, cc.Context().Err(), "a write timeout must close the connection")
	})
	t.Run("partial write of an abandoned exchange", func(t *testing.T) {
		transferCtx, cancelTransfer := context.WithCancel(context.Background())
		defer cancelTransfer()
		// The exchange ends while its frame is being written: part of the
		// frame is on the stream, so the connection cannot be kept.
		transport := &tcpClientPartialWrite{onWrite: cancelTransfer}
		cfg := DefaultConfig
		// No CSM is written, so the only write is that of the continuation.
		cfg.DisableTCPSignalMessageCSM = true
		var reported []error
		cfg.Errors = func(err error) { reported = append(reported, err) }
		cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
		defer func() { _ = cc.Close() }()
		require.NoError(t, transferCtx.Err(), "the exchange must be live until its frame is written")

		processBlock2Continuation(transferCtx, cc)

		require.Error(t, transferCtx.Err())
		require.Error(t, cc.Context().Err(), "a partial write must close the connection")
		var writeErr error
		for _, err := range reported {
			if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "connection broken") {
				writeErr = err
			}
		}
		require.Error(t, writeErr, "the failed write must be reported")
		var notSent *netClient.RequestNotSentError
		require.NotErrorAs(t, writeErr, &notSent, "the frame was partly written")
	})
}

func TestRequestCodeReplyToRequestIsNotSent(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	var reported []error
	cfg.Errors = func(err error) { reported = append(reported, err) }
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	// A message with a request code is not a response, so it is reported and
	// not sent, whatever its context; the connection stays open.
	sourceCtx, cancelSource := context.WithCancel(context.Background())
	cancelSource()
	req := cc.AcquireMessage(cc.Context())
	req.SetCode(codes.GET)
	req.SetToken([]byte{1})
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		reply := pool.NewMessage(sourceCtx)
		reply.SetCode(codes.GET)
		reply.SetToken([]byte{1})
		w.SetMessage(reply)
	})

	require.Empty(t, transport.writes)
	require.Len(t, reported, 1)
	require.NoError(t, cc.Context().Err())
}

// A handler may install a response that carries a context from elsewhere,
// whose deadline has already passed. Block-wise must store the transfer with
// the context of this connection, so the later blocks of the response to a
// POST, which cannot be regenerated, are still served.
func TestBlockwiseResponseWithExpiredForeignContext(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	payload := bytes.Repeat([]byte{0x5a}, 64)
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	calls := 0
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		calls++
		response := pool.NewMessage(expired)
		response.SetCode(codes.Content)
		response.SetToken(r.Token())
		response.SetContentFormat(message.TextPlain)
		response.SetBody(bytes.NewReader(payload))
		w.SetMessage(response)
	}
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	cc.peerBlockWiseTranferEnabled.Store(true)
	transport.writes = nil

	for num := int64(0); num < 2; num++ {
		req := cc.AcquireMessage(cc.Context())
		req.SetCode(codes.POST)
		req.SetToken(message.Token{1})
		require.NoError(t, req.SetPath("/resource"))
		if num > 0 {
			block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, false)
			require.NoError(t, err)
			req.SetOptionUint32(message.Block2, block)
		}
		cc.ProcessReceivedMessage(req)

		require.Len(t, transport.writes, int(num)+1)
		written := message.Message{Options: make(message.Options, 0, 16)}
		_, err := coder.DefaultCoder.Decode(transport.writes[num], &written)
		require.NoError(t, err)
		require.Equal(t, codes.Content, written.Code, "block %d", num)
		block, err := written.Options.GetUint32(message.Block2)
		require.NoError(t, err)
		_, gotNum, _, err := blockwise.DecodeBlockOption(block)
		require.NoError(t, err)
		require.Equal(t, num, gotNum)
	}
	require.Equal(t, 1, calls)
	require.NoError(t, cc.Context().Err())
}

func TestProcessReceivedMessageUsesConfiguredFunction(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	var processCalls, handlerCalls int
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		processCalls++
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		handlerCalls++
	}
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x42})
	cc.ProcessReceivedMessage(req)

	require.Equal(t, 1, processCalls)
	require.Equal(t, 1, handlerCalls)
}

// The processor set by WithProcessReceivedMessageFunc sees every received
// message of the application, as it does on UDP: requests and responses
// matched to pending requests alike. The signals of the transport (RFC 8323
// section 5), a Pong included, bypass it, as a CoAP ping and its reply do on
// UDP.
func TestProcessReceivedMessageCoversApplicationMessagesOnly(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	var processedMu sync.Mutex
	var processed []codes.Code
	processedCodes := func() []codes.Code {
		processedMu.Lock()
		defer processedMu.Unlock()
		return append([]codes.Code(nil), processed...)
	}
	// The processor drops every message, as an application limit may.
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, _ config.HandlerFunc[*Conn]) {
		processedMu.Lock()
		processed = append(processed, req.Code())
		processedMu.Unlock()
		cc.ReleaseMessage(req)
	}
	var requestCalls atomic.Int32
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		requestCalls.Add(1)
	}
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	// The connection copied the processor: changing cfg afterwards must not
	// change it.
	cfg.ProcessReceivedMessage = nil

	responseToken := message.Token{0x01}
	var responseCalls atomic.Int32
	_, loaded := cc.tokenHandlerContainer.LoadOrStore(string(responseToken), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		responseCalls.Add(1)
	})
	require.False(t, loaded)
	pingToken := message.Token{0x02}
	var pongs atomic.Int32
	_, loaded = cc.pongHandlerContainer.LoadOrStore(string(pingToken), func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if r.Code() == codes.Pong {
			pongs.Add(1)
		}
	})
	require.False(t, loaded)

	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x03})
	cc.ProcessReceivedMessage(request)
	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(responseToken)
	cc.ProcessReceivedMessage(response)
	application := []codes.Code{codes.GET, codes.Content}
	require.Equal(t, application, processedCodes())
	require.Zero(t, requestCalls.Load(), "the dropped request reached the handler")
	require.Zero(t, responseCalls.Load(), "the dropped response reached the handler of its request")

	for _, code := range []codes.Code{codes.CSM, codes.Ping, codes.Pong, codes.Release, codes.Abort} {
		signal := cc.AcquireMessage(context.Background())
		signal.SetCode(code)
		if code == codes.Pong {
			signal.SetToken(pingToken)
		}
		require.True(t, cc.handleSignals(signal), "%v is a signal", code)
		cc.ReleaseMessage(signal)
	}
	require.Equal(t, int32(1), pongs.Load(), "the Pong did not reach the handler of its Ping")
	require.Equal(t, application, processedCodes(), "a signal went through the processor")
}

func TestPingSignalSendsPong(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	ping := cc.AcquireMessage(context.Background())
	ping.SetCode(codes.Ping)
	ping.SetToken([]byte{0x42})
	require.True(t, cc.handleSignals(ping))

	require.Len(t, transport.writes, 1)
	pong := message.Message{}
	_, err := coder.DefaultCoder.Decode(transport.writes[0], &pong)
	require.NoError(t, err)
	require.Equal(t, codes.Pong, pong.Code)
	require.Equal(t, message.Token{0x42}, pong.Token)
}

func TestAsyncPingBoundsWrite(t *testing.T) {
	for _, tc := range []struct {
		name         string
		writeTimeout time.Duration
		maxDeadline  time.Duration
		minDeadline  time.Duration
	}{
		{name: "disabled WriteTimeout", maxDeadline: pingWriteTimeout},
		{name: "shorter WriteTimeout", writeTimeout: time.Second, maxDeadline: time.Second},
		{name: "longer WriteTimeout is kept", writeTimeout: 30 * time.Second, minDeadline: 20 * time.Second, maxDeadline: 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &tcpClientWriteDeadlineFailure{}
			cfg := DefaultConfig
			cfg.DisableTCPSignalMessageCSM = true
			cfg.WriteTimeout = tc.writeTimeout
			cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			_, err := cc.AsyncPing(func() {})
			require.Error(t, err)
			require.False(t, transport.writeDeadline.IsZero(), "a Ping write needs a deadline")
			require.LessOrEqual(t, time.Until(transport.writeDeadline), tc.maxDeadline)
			require.Greater(t, time.Until(transport.writeDeadline), tc.minDeadline)
		})
	}
}

func TestAsyncPingReturnsWhenThePeerStopsReading(t *testing.T) {
	timeout := pingWriteTimeout
	pingWriteTimeout = 100 * time.Millisecond
	defer func() { pingWriteTimeout = timeout }()
	local, peer := net.Pipe()
	defer peer.Close()
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.WriteTimeout = 0
	cc := NewConnWithOpts(coapNet.NewConn(local), &cfg)
	defer func() { _ = cc.Close() }()

	// The peer never reads, so the write blocks until its deadline.
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := cc.AsyncPing(func() {})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.GreaterOrEqual(t, time.Since(start), pingWriteTimeout*8/10)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "a Ping write to a peer that stops reading did not return")
	}
}

func TestPingHandlerCanSendPongSignal(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	ping := cc.AcquireMessage(context.Background())
	ping.SetCode(codes.Ping)
	ping.SetToken(message.Token{0x43})
	cc.ProcessReceivedMessageWithHandler(ping, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		w.Message().SetCode(codes.Pong)
	})

	require.Len(t, transport.writes, 1, "the signaling response must pass the unmatched-response guard")
	pong := message.Message{}
	_, err := coder.DefaultCoder.Decode(transport.writes[0], &pong)
	require.NoError(t, err)
	require.Equal(t, codes.Pong, pong.Code)
	require.Equal(t, message.Token{0x43}, pong.Token)
}

func TestUnprotectedErrorResponseOnlyTerminatesOSCOREExchange(t *testing.T) {
	for _, test := range []struct {
		name                string
		code                codes.Code
		wantErr             error
		wantRetained        bool
		wantProcessingError bool
	}{
		{name: "decryption error", code: codes.BadRequest, wantProcessingError: true},
		{name: "unknown context", code: codes.Unauthorized, wantProcessingError: true},
		{name: "decode error", code: codes.BadOption, wantProcessingError: true},
		{name: "application not found", code: codes.NotFound, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
		{name: "application server error", code: codes.InternalServerError, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
		{name: "plaintext success", code: codes.Content, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("processing error response test"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			request, exchange, err := securityContext.ProtectRequest(message.Message{
				Code: codes.GET, Token: message.Token{1},
			})
			require.NoError(t, err)
			key := string(request.Token)
			cc := &Conn{oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
				key: {
					context:  securityContext,
					exchange: exchange,
					expires:  time.Now().Add(time.Minute),
				},
			}}
			if test.wantRetained {
				cc.oscoreRequiredResponses = oscore.ResponseRequirements{
					key: {exchange: time.Time{}},
				}
			}
			response := pool.NewMessage(context.Background())
			response.SetMessage(message.Message{Code: test.code, Token: request.Token})

			err = cc.unprotectResponse(response)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			_, retained := cc.oscoreExchanges[key]
			require.Equal(t, test.wantRetained, retained)
			require.Equal(t, test.wantProcessingError, oscore.IsUnprotectedProcessingError(response.Context()))
		})
	}
}

func TestTCPOSCOREProtectsGeneratedBlockwiseRequestAfterCSM(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE Block1 continuation"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE Block1 continuation"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{securityContext},
	})
	require.NoError(t, err)
	transport := &tcpClientWriteRecorder{}
	sessionContext := context.Background()
	session := &Session{
		connection:          coapNet.NewConn(transport),
		messagePool:         pool.New(0, 0),
		maxMessageSize:      64,
		connectionCacheSize: 1,
	}
	session.ctx = connctx.New(sessionContext)
	cc := &Conn{
		session:                 session,
		oscoreProcessor:         processor,
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
		blockwiseSZX:            blockwise.SZX16,
	}
	cc.blockWise = blockwise.New(cc, time.Minute, func(err error) {
		require.NoError(t, err)
	}, nil)

	csm := pool.NewMessage(context.Background())
	csm.SetCode(codes.CSM)
	csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
	require.True(t, cc.handleSignals(csm))
	require.True(t, cc.peerBlockWiseTranferEnabled.Load(), "CSM must negotiate TCP Blockwise")
	cc.ReleaseMessage(csm)

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.PUT)
	request.SetToken(message.Token("block1"))
	request.SetOptionBytes(message.URIPath, []byte("resource"))
	request.SetBody(bytes.NewReader(bytes.Repeat([]byte("payload"), 32)))
	require.NoError(t, cc.WriteMessage(request))
	require.Len(t, transport.writes, 1)

	firstBlock := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(transport.writes[0], &firstBlock)
	require.NoError(t, err)
	require.Equal(t, codes.POST, firstBlock.Code, "OSCORE request uses outer POST code")
	require.True(t, firstBlock.Options.HasOption(message.OSCORE), "initial Block1 request must be protected")
	plaintextFirstBlock, _, err := serverContext.UnprotectRequest(firstBlock)
	require.NoError(t, err)
	firstBlockOption, err := plaintextFirstBlock.Options.GetUint32(message.Block1)
	require.NoError(t, err)

	continueResponse := cc.AcquireMessage(context.Background())
	continueResponse.SetCode(codes.Continue)
	continueResponse.SetToken(firstBlock.Token)
	continueResponse.SetOptionUint32(message.Block1, firstBlockOption)
	cc.ProcessReceivedMessageWithHandler(continueResponse, func(
		w *responsewriter.ResponseWriter[*Conn],
		r *pool.Message,
	) {
		cc.blockWise.Handle(
			w, r, cc.blockwiseSZX, session.maxMessageSize, cc.RemoteAddr(), cc.blockwiseHandle,
		)
	})

	require.Len(t, transport.writes, 2)
	continuation := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(transport.writes[1], &continuation)
	require.NoError(t, err)
	require.Equal(t, codes.POST, continuation.Code, "OSCORE continuation uses outer POST code")
	require.True(t, continuation.Options.HasOption(message.OSCORE),
		"generated Block1 continuation must be protected after CSM negotiation")
}

func TestStaleOSCOREExchangeDoesNotRemoveReplacement(t *testing.T) {
	makeExchange := func(secret string) (*oscore.Context, oscore.Exchange) {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{1},
		})
		require.NoError(t, err)
		return securityContext, exchange
	}

	oldContext, oldExchange := makeExchange("old response exchange context")
	newContext, newExchange := makeExchange("replacement response exchange")
	require.Equal(t, oldExchange.RequestPartialIVBytes(), newExchange.RequestPartialIVBytes())
	require.NotEqual(t, oldExchange, newExchange)

	const key = "\x01"
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				context:  newContext,
				exchange: newExchange,
				observe:  true,
			},
		},
	}
	stale := tcpOSCOREExchange{context: oldContext, exchange: oldExchange}

	require.ErrorIs(t, cc.updateTCPOSCOREExchangeResponse(
		key,
		stale,
		false,
		false,
	), oscore.ErrInvalidOSCOREMessage)
	cc.removeTCPOSCOREExchangeForProcessingError(key, oldExchange)

	current, exists := cc.oscoreExchanges[key]
	require.True(t, exists, "stale response processing must not remove the replacement exchange")
	require.Equal(t, newExchange, current.exchange)
}

type failingTCPOSCOREReplayStore struct {
	saveErr error
}

func (s failingTCPOSCOREReplayStore) Load() (oscore.ReplayWindowState, error) {
	return oscore.ReplayWindowState{}, nil
}

func (s failingTCPOSCOREReplayStore) Save(oscore.ReplayWindowState) error {
	return s.saveErr
}

func TestInternalTCPOSCOREReplayStoreFailureIsDropped(t *testing.T) {
	const masterSecret = "TCP internal replay store failure"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	storeErr := errors.New("replay storage unavailable")
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		ReplayWindowStore:            failingTCPOSCOREReplayStore{saveErr: storeErr},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)

	reported := make(chan error, 1)
	serverConn, peerConn := net.Pipe()
	defer serverConn.Close()
	defer peerConn.Close()
	session := &Session{
		connection:  coapNet.NewConn(serverConn),
		messagePool: pool.New(0, 0),
		errors:      func(err error) { reported <- err },
	}
	cc := &Conn{oscoreProcessor: processor, oscoreErrorResponses: true, session: session}
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x42},
	})
	require.NoError(t, err)
	request := pool.NewMessage(context.Background())
	request.SetMessage(protected)

	handled := make(chan struct{})
	go func() {
		defer close(handled)
		drop, handleErr := session.handleReceivedRequest(cc, request, 0)
		if handleErr != nil || !drop {
			reported <- errors.New("failed to drop internally-faulted OSCORE request")
		}
	}()
	require.NoError(t, peerConn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	var responseByte [1]byte
	_, readErr := peerConn.Read(responseByte[:])
	require.Error(t, readErr, "internal replay-store fault must not receive an OSCORE error response")
	select {
	case <-handled:
	case <-time.After(time.Second):
		require.FailNow(t, "TCP request processing did not finish")
	}
	select {
	case reportedErr := <-reported:
		require.ErrorIs(t, reportedErr, oscore.ErrInternalProcessing)
		require.ErrorIs(t, reportedErr, storeErr)
	case <-time.After(time.Second):
		require.FailNow(t, "internal replay-store fault was not reported")
	}
}

// An error response attached to a replay store error is not one of an
// IncomingRequestHook, so it is not sent, as OSCORE error responses are
// disabled.
func TestTCPOSCOREReplayStoreErrorResponseIsNotSent(t *testing.T) {
	const masterSecret = "TCP replay store fault origin"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	storeErr := oscore.WithErrorResponse(errors.New("x"), oscore.ErrorResponse{Code: codes.Forbidden})
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		ReplayWindowStore:            failingTCPOSCOREReplayStore{saveErr: storeErr},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)

	serverConn, peerConn := net.Pipe()
	defer serverConn.Close()
	defer peerConn.Close()
	session := &Session{
		connection:  coapNet.NewConn(serverConn),
		messagePool: pool.New(0, 0),
		errors:      func(error) {},
	}
	cc := &Conn{oscoreProcessor: processor, oscoreErrorResponses: false, session: session}
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x42},
	})
	require.NoError(t, err)
	request := pool.NewMessage(context.Background())
	request.SetMessage(protected)

	type result struct {
		drop bool
		err  error
	}
	handled := make(chan result, 1)
	go func() {
		drop, handleErr := session.handleReceivedRequest(cc, request, 0)
		handled <- result{drop: drop, err: handleErr}
	}()
	require.NoError(t, peerConn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	var responseByte [1]byte
	_, readErr := peerConn.Read(responseByte[:])
	require.Error(t, readErr, "an error response from a replay store must not be sent")
	select {
	case r := <-handled:
		require.NoError(t, r.err)
		require.True(t, r.drop)
	case <-time.After(time.Second):
		require.FailNow(t, "TCP request processing did not finish")
	}
}

func TestFailedTCPOSCOREWriteDoesNotRollbackReplacement(t *testing.T) {
	makeExchange := func(secret string) (*oscore.Context, oscore.Exchange) {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{4},
		})
		require.NoError(t, err)
		return securityContext, exchange
	}

	_, failedExchange := makeExchange("failed TCP write")
	_, replacementExchange := makeExchange("replacement TCP write")
	require.NotEqual(t, failedExchange, replacementExchange)
	const key = "\x04"
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {exchange: replacementExchange},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {
				failedExchange:      time.Time{},
				replacementExchange: time.Time{},
			},
		},
	}

	cc.rollbackTCPOSCOREWrite(key, failedExchange, tcpOSCOREExchange{}, false, false, nil)

	current, exists := cc.oscoreExchanges[key]
	require.True(t, exists)
	require.Equal(t, replacementExchange, current.exchange)
	require.NotContains(t, cc.oscoreRequiredResponses[key], failedExchange)
	require.Contains(t, cc.oscoreRequiredResponses[key], replacementExchange)
}

func TestFailedTCPOSCOREObserveCancellationRestoresOnlyOwnedExchange(t *testing.T) {
	makeExchange := func(secret string) oscore.Exchange {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{5},
		})
		require.NoError(t, err)
		return exchange
	}

	previousExchange := makeExchange("previous observe exchange")
	cancelExchange := makeExchange("observe cancellation exchange")
	const key = "\x05"
	previous := tcpOSCOREExchange{exchange: previousExchange, observe: true}
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				exchange:       previousExchange,
				observe:        true,
				cancelExchange: cancelExchange,
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {
				previousExchange: time.Time{},
				cancelExchange:   time.Time{},
			},
		},
	}

	do := &tcpOSCOREDoConsumer{conn: cc}
	require.True(t, cc.addTCPOSCOREDoConsumerLocked(key, do))
	cc.rollbackTCPOSCOREWrite(key, cancelExchange, previous, true, true, do)
	require.Empty(t, cc.oscoreDoConsumers, "a cancellation that was not sent keeps no use of its token")

	current, exists := cc.oscoreExchanges[key]
	require.True(t, exists)
	require.Equal(t, previousExchange, current.exchange)
	require.Empty(t, current.cancelExchange)
	require.Contains(t, cc.oscoreRequiredResponses[key], previousExchange)
	require.NotContains(t, cc.oscoreRequiredResponses[key], cancelExchange)
}

func TestFailedTCPOSCOREObserveCancellationPreservesPreviousCancellation(t *testing.T) {
	ctx := context.Background()
	const token = "token"
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("failed TCP OSCORE cancellation write"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{securityContext},
	})
	require.NoError(t, err)

	options, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	_, observeExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token(token), Options: options,
	})
	require.NoError(t, err)
	options, _, err = (message.Options{}).SetObserve([]byte{0}, 1)
	require.NoError(t, err)
	_, previousCancelExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token(token), Options: options,
	})
	require.NoError(t, err)

	clientConn, serverConn := net.Pipe()
	require.NoError(t, serverConn.Close())
	defer clientConn.Close()
	session := &Session{
		connection:  coapNet.NewConn(clientConn),
		messagePool: pool.New(1, 2048),
	}
	previous := tcpOSCOREExchange{
		context:        securityContext,
		exchange:       observeExchange,
		observe:        true,
		cancelContext:  securityContext,
		cancelExchange: previousCancelExchange,
		cancelExpires:  time.Now().Add(time.Minute),
	}
	cc := &Conn{
		session:         session,
		oscoreProcessor: processor,
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{token: previous},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			token: {
				observeExchange:        time.Time{},
				previousCancelExchange: time.Time{},
			},
		},
	}
	request := pool.NewMessage(ctx)
	request.SetMessage(message.Message{
		Code: codes.GET, Token: message.Token(token), Options: options,
	})
	request.SetContext(ctx)

	err = cc.writeProtectedRequest(request)
	require.Error(t, err)
	require.Equal(t, previous, cc.oscoreExchanges[token])
	require.Contains(t, cc.oscoreRequiredResponses[token], previousCancelExchange)
}

func TestExpiredTCPOSCOREExchangeStillRequiresProtection(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("expired TCP OSCORE exchange"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	request, exchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{2},
	})
	require.NoError(t, err)
	key := string(request.Token)
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				context:  securityContext,
				exchange: exchange,
				expires:  time.Now().Add(-time.Second),
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {exchange: time.Time{}},
		},
	}
	response := pool.NewMessage(context.Background())
	response.SetMessage(message.Message{Code: codes.Content, Token: request.Token})

	require.ErrorIs(t, cc.unprotectResponse(response), oscore.ErrOSCORERequired)
	require.False(t, oscore.IsUnprotectedProcessingError(response.Context()))
	require.Contains(t, cc.oscoreRequiredResponses[key], exchange)
}

func TestExpiredTCPOSCOREExchangeAllowsProcessingError(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("expired TCP OSCORE processing error"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	request, exchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{3},
	})
	require.NoError(t, err)
	key := string(request.Token)
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				context:  securityContext,
				exchange: exchange,
				expires:  time.Now().Add(-time.Second),
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {exchange: time.Time{}},
		},
	}
	response := pool.NewMessage(context.Background())
	response.SetMessage(message.Message{Code: codes.Unauthorized, Token: request.Token})

	require.NoError(t, cc.unprotectResponse(response))
	require.True(t, oscore.IsUnprotectedProcessingError(response.Context()))
	require.NotContains(t, cc.oscoreRequiredResponses, key)
}

func TestTCPOSCOREExchangeAcceptsResponseWithinConfiguredTimeout(t *testing.T) {
	secret := []byte("late TCP OSCORE response")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	request, exchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{7},
	})
	require.NoError(t, err)
	opened, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)
	protectedResponse, err := serverContext.ProtectResponse(message.Message{
		Code:  codes.Content,
		Token: request.Token,
	}, serverExchange)
	require.NoError(t, err)
	require.Equal(t, request.Token, protectedResponse.Token)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cc := &Conn{
		oscoreExchangeTimeout: 250 * time.Second,
		oscoreNow:             func() time.Time { return now },
	}
	expires := cc.oscoreExpiry()
	key := oscore.ExchangeTrackerKey(request.Token)
	cc.oscoreExchanges = oscore.ExchangeTracker[tcpOSCOREExchange]{
		key: {context: clientContext, exchange: exchange, expires: expires},
	}
	cc.oscoreRequiredResponses = oscore.ResponseRequirements{
		key: {exchange: expires},
	}
	now = now.Add(248 * time.Second)
	response := pool.NewMessage(context.Background())
	response.SetMessage(protectedResponse)
	require.NoError(t, cc.unprotectResponse(response))
	require.Equal(t, codes.Content, response.Code())
	require.Equal(t, codes.GET, opened.Code)
}

func TestTCPOSCORERequestConsumersReleaseExchanges(t *testing.T) {
	require.Zero(t, DefaultConfig.OSCOREExchangeTimeout)
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE consumer lifecycle"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	cc := &Conn{
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}

	const requestCount = 10_000
	requests := make([]*pool.Message, 0, requestCount)
	for i := 0; i < requestCount; i++ {
		token := message.Token{
			byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i),
		}
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: token,
		})
		require.NoError(t, err)
		key := oscore.ExchangeTrackerKey(token)
		cc.oscoreExchanges[key] = tcpOSCOREExchange{
			context:  securityContext,
			exchange: exchange,
		}
		cc.oscoreRequiredResponses[key] = map[oscore.Exchange]time.Time{
			exchange: time.Now().Add(time.Minute),
		}

		ctx, cancel := context.WithCancel(context.Background())
		req := pool.NewMessage(ctx)
		req.SetToken(token)
		req.SetContext(context.WithValue(ctx, tcpOSCOREResponseRequirementKey{}, exchange))
		cancel()
		requests = append(requests, req)
	}

	for _, req := range requests {
		cc.releaseTCPOSCOREResponseRequirement(req)
	}

	require.Empty(t, cc.oscoreExchanges)
	require.Empty(t, cc.oscoreRequiredResponses)
}

func TestTCPOSCOREBlockwiseConsumerRetainsExchangesUntilRelease(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE blockwise consumer lifecycle"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	cc := &Conn{
		oscoreNow:               func() time.Time { return now },
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	token := message.Token("blockwise")
	key := oscore.ExchangeTrackerKey(token)
	state := &tcpOSCOREBlockwiseConsumer{}
	req := pool.NewMessage(context.WithValue(context.Background(), tcpOSCOREBlockwiseConsumerKey{}, state))
	req.SetToken(token)
	require.True(t, hasTCPOSCORERequestConsumer(req),
		"generated blockwise requests must retain an unexpired OSCORE response requirement")

	var current oscore.Exchange
	for range 2 {
		_, exchange, protectErr := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: token,
		})
		require.NoError(t, protectErr)
		state.retain(key, exchange)
		cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
		current = exchange
	}
	cc.oscoreExchanges[key] = tcpOSCOREExchange{
		context:  securityContext,
		exchange: current,
		expires:  now.Add(time.Second),
	}

	now = now.Add(2 * time.Second)
	require.True(t, cc.requiresTCPOSCOREResponse(key),
		"an active blockwise consumer must keep responses protected after exchange timeout")
	require.True(t, hasTCPOSCOREBlockwiseConsumer(req),
		"generated requests must retain the logical consumer context")

	cc.releaseTCPOSCOREBlockwiseConsumer(state)
	require.False(t, cc.requiresTCPOSCOREResponse(key),
		"consumer completion must release each block exchange requirement")
	require.NotContains(t, cc.oscoreExchanges, key,
		"consumer completion must remove its current non-Observe exchange")
}

func TestTCPOSCORERequirementTracksLiveRequestConsumer(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE requirement consumer"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	request, exchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{6},
	})
	require.NoError(t, err)
	key := string(request.Token)
	req := pool.NewMessage(context.Background())
	req.SetToken(request.Token)
	req.SetContext(context.WithValue(context.Background(), tcpOSCOREResponseRequirementKey{}, exchange))
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {context: securityContext, exchange: exchange},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {exchange: time.Now().Add(time.Second)},
		},
	}

	cc.retainTCPOSCOREResponseRequirement(req)
	require.True(t, cc.oscoreRequiredResponses[key][exchange].IsZero(),
		"a live Do consumer must outlast the exchange-context timeout")
	cc.releaseTCPOSCOREResponseRequirement(req)
	require.NotContains(t, cc.oscoreRequiredResponses, key,
		"consumer completion must release the independent protection requirement")
	require.NotContains(t, cc.oscoreExchanges, key,
		"consumer completion must release the non-Observe exchange")
}

func TestPendingTCPOSCOREWriteKeepsExchangeAndRequirement(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("pending TCP OSCORE write"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	session := &Session{
		connection:  coapNet.NewConn(clientConn),
		messagePool: pool.New(1, 2048),
	}
	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	cc := &Conn{
		session:                 session,
		oscoreProcessor:         processor,
		oscoreExchangeTimeout:   time.Second,
		oscoreNow:               func() time.Time { return now },
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(message.Token("pw"))
	request.SetContext(context.WithValue(context.Background(), tcpOSCORERequestConsumerKey{}, true))

	writeResult := make(chan error, 1)
	go func() {
		writeResult <- cc.writeProtectedRequest(request)
	}()

	key := oscore.ExchangeTrackerKey(request.Token())
	require.Eventually(t, func() bool {
		cc.oscoreMu.Lock()
		_, exists := cc.oscoreExchanges[key]
		cc.oscoreMu.Unlock()
		if exists {
			return true
		}
		select {
		case writeErr := <-writeResult:
			require.NoError(t, writeErr, "protected write returned before exchange publication")
		default:
		}
		return false
	}, time.Second, time.Millisecond)

	now = now.Add(2 * time.Second)
	cc.oscoreMu.Lock()
	cc.expireTCPOSCOREExchangesLocked(now)
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
	exchange, exchangeExists := cc.oscoreExchanges[key]
	requirements := cc.oscoreRequiredResponses[key]
	requirementExpiry, requirementExists := requirements[exchange.exchange]
	cc.oscoreMu.Unlock()
	require.True(t, exchangeExists, "in-flight request consumer must keep its exchange")
	require.True(t, requirementExists, "in-flight request consumer must keep OSCORE required")
	require.True(t, requirementExpiry.IsZero())

	response := pool.NewMessage(context.Background())
	response.SetMessage(message.Message{Code: codes.Content, Token: request.Token()})
	require.ErrorIs(t, cc.unprotectResponse(response), oscore.ErrOSCORERequired,
		"an unprotected success must not pass during the pending protected write")
	cc.oscoreMu.Lock()
	_, exchangeExists = cc.oscoreExchanges[key]
	cc.oscoreMu.Unlock()
	require.True(t, exchangeExists, "response processing must preserve the pending exchange")

	require.NoError(t, serverConn.Close(), "closing peer should unblock the pending write")
	require.Error(t, <-writeResult)
	require.NotContains(t, cc.oscoreRequiredResponses, key,
		"failed write must release its provisional response requirement")
}

func TestTCPOSCOREStandaloneWriteExpiresByDefault(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE standalone write lifetime"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)

	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	transport := &tcpClientWriteRecorder{}
	session := &Session{
		connection:  coapNet.NewConn(transport),
		messagePool: pool.New(0, 0),
	}
	sessionContext := context.Background()
	session.ctx = connctx.New(sessionContext)
	cc := &Conn{
		session:                 session,
		oscoreProcessor:         processor,
		oscoreNow:               func() time.Time { return now },
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(message.Token("solo"))

	require.NoError(t, cc.writeProtectedRequest(request))
	key := oscore.ExchangeTrackerKey(request.Token())
	exchange := cc.oscoreExchanges[key]
	expectedExpiry := now.Add(tcpOSCOREObserveCancelBackstop)
	require.Equal(t, expectedExpiry, exchange.expires)
	require.Equal(t, expectedExpiry, cc.oscoreRequiredResponses[key][exchange.exchange])

	now = expectedExpiry
	cc.oscoreMu.Lock()
	cc.expireTCPOSCOREExchangesLocked(now)
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
	cc.oscoreMu.Unlock()
	require.NotContains(t, cc.oscoreExchanges, key)
	require.NotContains(t, cc.oscoreRequiredResponses, key)
}

func TestTCPOSCOREObservationExchangeSurvivesRequestConsumerRelease(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE Observe lifecycle"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	options, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	request, exchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token("observe"), Options: options,
	})
	require.NoError(t, err)
	key := oscore.ExchangeTrackerKey(request.Token)
	req := pool.NewMessage(context.Background())
	req.SetToken(request.Token)
	req.SetContext(context.WithValue(context.Background(), tcpOSCOREResponseRequirementKey{}, exchange))
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {context: securityContext, exchange: exchange, observe: true},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {exchange: time.Time{}},
		},
	}

	cc.releaseTCPOSCOREResponseRequirement(req)

	require.Contains(t, cc.oscoreExchanges, key,
		"an active Observe exchange must outlive the initial request consumer")
	require.NotContains(t, cc.oscoreRequiredResponses, key)
}

func TestCancelObservationClearsTCPOSCORERequirements(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE cancel observation"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	options, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	request, observeExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token("token"), Options: options,
	})
	require.NoError(t, err)
	_, otherExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: request.Token,
	})
	require.NoError(t, err)
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			"token": {exchange: observeExchange, observe: true},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			"token": {
				observeExchange: time.Time{},
				otherExchange:   time.Time{},
			},
		},
	}
	cc.CancelObservation(message.Token("token"))
	released, ok := cc.oscoreExchanges["token"]
	require.True(t, ok, "the Observe exchange must be kept for a deregistration that may follow")
	require.True(t, released.released)
	require.False(t, released.expires.IsZero(), "the released Observe exchange must expire")
	require.NotContains(t, cc.oscoreRequiredResponses["token"], observeExchange)
	require.Contains(t, cc.oscoreRequiredResponses["token"], otherExchange)
}

func TestCanceledTCPOSCOREObservationsExpireAfterBackstop(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE cancellation backstop"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	options, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)

	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	cc := &Conn{
		oscoreNow:               func() time.Time { return now },
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	const cycleCount = 1000
	for i := range cycleCount {
		token := message.Token{byte(i >> 8), byte(i)}
		_, exchange, protectErr := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: token, Options: options,
		})
		require.NoError(t, protectErr)
		cancelOptions, _, cancelOptionsErr := (message.Options{}).SetObserve([]byte{0}, 1)
		require.NoError(t, cancelOptionsErr)
		_, cancelExchange, protectErr := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: token, Options: cancelOptions,
		})
		require.NoError(t, protectErr)
		key := oscore.ExchangeTrackerKey(token)
		cc.oscoreExchanges[key] = tcpOSCOREExchange{
			context:        securityContext,
			exchange:       exchange,
			observe:        true,
			cancelContext:  securityContext,
			cancelExchange: cancelExchange,
		}
		cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
		// No Do waits for the cancellation, as for one sent with
		// WriteMessage.
		cc.oscoreRequiredResponses.Add(key, cancelExchange, now.Add(time.Second))
		cc.CancelObservation(token)
		require.Equal(t, now.Add(tcpOSCOREObserveCancelBackstop), cc.oscoreExchanges[key].expires)
	}
	require.Len(t, cc.oscoreExchanges, cycleCount)

	now = now.Add(tcpOSCOREObserveCancelBackstop)
	cc.oscoreMu.Lock()
	cc.expireTCPOSCOREExchangesLocked(now)
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
	cc.oscoreMu.Unlock()
	require.Empty(t, cc.oscoreExchanges)
	require.Empty(t, cc.oscoreRequiredResponses)
}

func TestTCPOSCOREAcceptsDeregistrationResponseBeforeBackstop(t *testing.T) {
	const masterSecret = "TCP OSCORE cancellation response before backstop"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)

	const token = "tcp-cancel"
	registrationOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	_, clientObserveExchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token(token), Options: registrationOptions,
	})
	require.NoError(t, err)
	cancelOptions, _, err := (message.Options{}).SetObserve([]byte{0}, 1)
	require.NoError(t, err)
	cancelRequest, clientCancelExchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token(token), Options: cancelOptions,
	})
	require.NoError(t, err)
	_, serverCancelExchange, err := serverContext.UnprotectRequest(cancelRequest)
	require.NoError(t, err)

	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	cc := &Conn{
		oscoreProcessor:         processor,
		oscoreNow:               func() time.Time { return now },
		oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	key := oscore.ExchangeTrackerKey(message.Token(token))
	expires := cc.oscoreObserveCancelExpiry()
	cc.oscoreExchanges[key] = tcpOSCOREExchange{
		context:        clientContext,
		exchange:       clientObserveExchange,
		observe:        true,
		expires:        expires,
		cancelContext:  clientContext,
		cancelExchange: clientCancelExchange,
		cancelExpires:  expires,
	}
	cc.oscoreRequiredResponses.Add(key, clientCancelExchange, time.Time{})
	cc.CancelObservation(message.Token(token))
	require.Contains(t, cc.oscoreExchanges, key,
		"in-flight deregistration must retain its exchange until the response or backstop")
	response, err := serverContext.ProtectResponse(message.Message{
		Code:    codes.Content,
		Token:   message.Token(token),
		Payload: []byte("deregistered"),
	}, serverCancelExchange)
	require.NoError(t, err)
	responseMessage := pool.NewMessage(context.Background())
	responseMessage.SetMessage(response)

	require.NoError(t, cc.unprotectResponse(responseMessage))
	payload, err := responseMessage.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("deregistered"), payload)
	require.NotContains(t, cc.oscoreExchanges, key)
	require.NotContains(t, cc.oscoreRequiredResponses, key)
}

// An observation can end with a final protected response (no Observe option)
// to its registration while its Observe cancellation is still in flight. The
// entry of the token must stay for the cancellation: its protected response is
// still verified and delivered, and until then a plaintext response on the
// token is refused, also when the endpoint accepts plaintext.
func TestTCPOSCOREFinalResponseKeepsPendingObserveCancellation(t *testing.T) {
	const masterSecret = "TCP OSCORE final response before cancellation response"
	const token = "tcp-final"
	key := oscore.ExchangeTrackerKey(message.Token(token))

	type fixture struct {
		cc                    *Conn
		now                   *time.Time
		serverContext         *oscore.Context
		serverObserveExchange oscore.Exchange
		serverCancelExchange  oscore.Exchange
		clientCancelExchange  oscore.Exchange
		// previous is the entry before the cancellation was published, which
		// writeProtectedRequest gives rollbackTCPOSCOREWrite.
		previous tcpOSCOREExchange
	}
	setup := func(t *testing.T) fixture {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:        []*oscore.Context{clientContext},
			PlaintextPolicy: oscore.PlaintextAllowed,
		})
		require.NoError(t, err)

		registrationOptions, _, err := (message.Options{}).SetObserve(nil, 0)
		require.NoError(t, err)
		registration, clientObserveExchange, err := clientContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token(token), Options: registrationOptions,
		})
		require.NoError(t, err)
		_, serverObserveExchange, err := serverContext.UnprotectRequest(registration)
		require.NoError(t, err)
		cancelOptions, _, err := (message.Options{}).SetObserve([]byte{0}, 1)
		require.NoError(t, err)
		cancelRequest, clientCancelExchange, err := clientContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token(token), Options: cancelOptions,
		})
		require.NoError(t, err)
		_, serverCancelExchange, err := serverContext.UnprotectRequest(cancelRequest)
		require.NoError(t, err)

		now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
		cc := &Conn{
			oscoreProcessor:         processor,
			oscoreNow:               func() time.Time { return now },
			oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
			oscoreRequiredResponses: oscore.NewResponseRequirements(),
		}
		// The state writeProtectedRequest leaves for an established
		// observation with an Observe cancellation in flight.
		cancelExpires := cc.oscoreObserveCancelExpiry()
		previous := tcpOSCOREExchange{
			context:  clientContext,
			exchange: clientObserveExchange,
			observe:  true,
		}
		next := previous
		next.cancelContext = clientContext
		next.cancelExchange = clientCancelExchange
		next.cancelExpires = cancelExpires
		cc.oscoreExchanges[key] = next
		cc.oscoreRequiredResponses.Add(key, clientObserveExchange, time.Time{})
		cc.oscoreRequiredResponses.Add(key, clientCancelExchange, cancelExpires)
		return fixture{
			cc:                    cc,
			now:                   &now,
			serverContext:         serverContext,
			serverObserveExchange: serverObserveExchange,
			serverCancelExchange:  serverCancelExchange,
			clientCancelExchange:  clientCancelExchange,
			previous:              previous,
		}
	}
	protectedResponse := func(t *testing.T, f fixture, exchange oscore.Exchange, payload string) *pool.Message {
		response, err := f.serverContext.ProtectResponse(message.Message{
			Code:    codes.Content,
			Token:   message.Token(token),
			Payload: []byte(payload),
		}, exchange)
		require.NoError(t, err)
		r := pool.NewMessage(context.Background())
		r.SetMessage(response)
		return r
	}
	plaintextResponse := func() *pool.Message {
		r := pool.NewMessage(context.Background())
		r.SetMessage(message.Message{Code: codes.Content, Token: message.Token(token), Payload: []byte("forged")})
		return r
	}
	finalResponse := func(t *testing.T, f fixture) {
		final := protectedResponse(t, f, f.serverObserveExchange, "final")
		require.NoError(t, f.cc.unprotectResponse(final))
		payload, err := final.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("final"), payload)
	}

	t.Run("cancellation response", func(t *testing.T) {
		f := setup(t)
		finalResponse(t, f)

		require.ErrorIs(t, f.cc.unprotectResponse(plaintextResponse()), oscore.ErrOSCORERequired,
			"a plaintext response must be refused while the cancellation is pending")
		require.Error(t, f.cc.unprotectResponse(protectedResponse(t, f, f.serverObserveExchange, "again")),
			"the answered exchange must no longer verify responses")

		cancelResponse := protectedResponse(t, f, f.serverCancelExchange, "deregistered")
		require.NoError(t, f.cc.unprotectResponse(cancelResponse),
			"the protected response to the pending cancellation must be verified")
		payload, err := cancelResponse.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("deregistered"), payload)
		require.NotContains(t, f.cc.oscoreExchanges, key)
		require.NotContains(t, f.cc.oscoreRequiredResponses, key)
	})

	t.Run("cancellation expires", func(t *testing.T) {
		f := setup(t)
		finalResponse(t, f)
		require.Contains(t, f.cc.oscoreExchanges, key,
			"the final response must not end the entry while the cancellation is pending")

		*f.now = f.now.Add(tcpOSCOREObserveCancelBackstop)
		f.cc.oscoreMu.Lock()
		f.cc.expireTCPOSCOREExchangesLocked(*f.now)
		f.cc.expireTCPOSCOREResponseRequirementsLocked(*f.now)
		f.cc.oscoreMu.Unlock()
		require.NotContains(t, f.cc.oscoreExchanges, key,
			"the entry kept only for the cancellation must end with it")
		require.NotContains(t, f.cc.oscoreRequiredResponses, key)
	})

	t.Run("unprotected error after observation release", func(t *testing.T) {
		f := setup(t)
		finalResponse(t, f)
		// The observation handler releases the ended observation, which
		// gives the entry an expiry: it is no longer an active observation.
		f.cc.CancelObservation(message.Token(token))
		require.False(t, f.cc.oscoreExchanges[key].activeObservation())

		unprotected := pool.NewMessage(context.Background())
		unprotected.SetMessage(message.Message{Code: codes.Unauthorized, Token: message.Token(token)})
		require.NoError(t, f.cc.unprotectResponse(unprotected))
		require.True(t, oscore.IsUnprotectedProcessingError(unprotected.Context()))

		require.ErrorIs(t, f.cc.unprotectResponse(plaintextResponse()), oscore.ErrOSCORERequired,
			"an unprotected error must not let a plaintext response through while the cancellation is pending")
		cancelResponse := protectedResponse(t, f, f.serverCancelExchange, "deregistered")
		require.NoError(t, f.cc.unprotectResponse(cancelResponse),
			"the protected response to the pending cancellation must still be verified")
		payload, err := cancelResponse.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("deregistered"), payload)
		require.NotContains(t, f.cc.oscoreExchanges, key)
	})

	t.Run("observation released before cancellation", func(t *testing.T) {
		f := setup(t)
		// Observation.Cancel releases the observation before it sends the
		// cancellation: the established registration has no cancellation
		// yet.
		f.cc.oscoreExchanges[key] = f.previous
		f.cc.oscoreRequiredResponses.Remove(key, f.clientCancelExchange)
		f.cc.CancelObservation(message.Token(token))
		released, ok := f.cc.oscoreExchanges[key]
		require.True(t, ok, "the release must keep the registration for the cancellation that follows")
		require.True(t, released.observe)
		require.False(t, released.activeObservation())

		notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 7)
		require.NoError(t, err)
		notification, err := f.serverContext.ProtectResponse(message.Message{
			Code: codes.Content, Token: message.Token(token), Options: notificationOptions,
		}, f.serverObserveExchange)
		require.NoError(t, err)
		late := pool.NewMessage(context.Background())
		late.SetMessage(notification)
		require.NoError(t, f.cc.unprotectResponse(late), "a notification in flight must still be verified")
		require.False(t, f.cc.oscoreExchanges[key].activeObservation(),
			"a notification must not make the released observation active again")

		// The cancellation finds the registration, as writeProtectedRequest
		// does.
		next := f.cc.oscoreExchanges[key]
		next.cancelContext = next.context
		next.cancelExchange = f.clientCancelExchange
		next.cancelExpires = f.cc.oscoreObserveCancelExpiry()
		f.cc.oscoreExchanges[key] = next
		f.cc.oscoreRequiredResponses.Add(key, f.clientCancelExchange, next.cancelExpires)

		finalResponse(t, f)
		require.ErrorIs(t, f.cc.unprotectResponse(plaintextResponse()), oscore.ErrOSCORERequired)
		cancelResponse := protectedResponse(t, f, f.serverCancelExchange, "deregistered")
		require.NoError(t, f.cc.unprotectResponse(cancelResponse),
			"the response to the cancellation must be verified after the final response")
		require.NotContains(t, f.cc.oscoreExchanges, key)
	})

	t.Run("released observation expires", func(t *testing.T) {
		f := setup(t)
		f.cc.oscoreExchanges[key] = f.previous
		f.cc.oscoreRequiredResponses.Remove(key, f.clientCancelExchange)
		f.cc.CancelObservation(message.Token(token))
		require.Contains(t, f.cc.oscoreExchanges, key)

		*f.now = f.now.Add(tcpOSCOREObserveCancelBackstop)
		f.cc.oscoreMu.Lock()
		f.cc.expireTCPOSCOREExchangesLocked(*f.now)
		f.cc.expireTCPOSCOREResponseRequirementsLocked(*f.now)
		f.cc.oscoreMu.Unlock()
		require.NotContains(t, f.cc.oscoreExchanges, key,
			"the registration kept after the release must expire")
		require.NotContains(t, f.cc.oscoreRequiredResponses, key)
	})

	t.Run("response to a replaced cancellation", func(t *testing.T) {
		f := setup(t)
		snapshot := f.cc.oscoreExchanges[key]
		// A newer cancellation replaces the one of snapshot before the
		// response verified with it is recorded.
		newer := snapshot
		newer.cancelExchange = f.serverObserveExchange
		f.cc.oscoreExchanges[key] = newer
		require.ErrorIs(t, f.cc.updateTCPOSCOREExchangeResponse(key, snapshot, true, false),
			oscore.ErrInvalidOSCOREMessage)
		require.Equal(t, newer.cancelExchange, f.cc.oscoreExchanges[key].cancelExchange,
			"the newer cancellation must be kept")
	})

	t.Run("cancellation write fails after observation release", func(t *testing.T) {
		f := setup(t)
		// The observation is released while the cancellation is written.
		f.cc.CancelObservation(message.Token(token))
		current := f.cc.oscoreExchanges[key]
		require.True(t, current.released)

		f.cc.rollbackTCPOSCOREWrite(key, f.clientCancelExchange, f.previous, true, true, nil)
		restored, ok := f.cc.oscoreExchanges[key]
		require.True(t, ok)
		require.True(t, restored.released, "a failed cancellation must not revive the released observation")
		require.Equal(t, current.expires, restored.expires)
		require.False(t, restored.activeObservation())
	})

	// doWaits makes the cancellation of the fixture one that a Do waits for,
	// as writeProtectedRequest leaves it.
	doWaits := func(f fixture) {
		entry := f.cc.oscoreExchanges[key]
		entry.cancelExpires = time.Time{}
		f.cc.oscoreExchanges[key] = entry
		f.cc.oscoreRequiredResponses.Add(key, f.clientCancelExchange, time.Time{})
	}
	sweep := func(f fixture, d time.Duration) {
		*f.now = f.now.Add(d)
		f.cc.oscoreMu.Lock()
		f.cc.expireTCPOSCOREExchangesLocked(*f.now)
		f.cc.expireTCPOSCOREResponseRequirementsLocked(*f.now)
		f.cc.oscoreMu.Unlock()
	}

	t.Run("release while a Do waits for the cancellation", func(t *testing.T) {
		f := setup(t)
		doWaits(f)
		f.cc.CancelObservation(message.Token(token))
		require.True(t, f.cc.oscoreExchanges[key].cancelExpires.IsZero(),
			"the release must not start the expiry of a cancellation that a Do waits for")
		sweep(f, 2*tcpOSCOREObserveCancelBackstop)
		require.True(t, f.cc.oscoreExchanges[key].pendingCancellation(*f.now))
		require.ErrorIs(t, f.cc.unprotectResponse(plaintextResponse()), oscore.ErrOSCORERequired)

		// The Do ends.
		req := pool.NewMessage(context.WithValue(context.Background(), tcpOSCOREResponseRequirementKey{}, f.clientCancelExchange))
		req.SetToken(message.Token(token))
		f.cc.releaseTCPOSCOREResponseRequirement(req)
		require.False(t, f.cc.oscoreExchanges[key].cancelExpires.IsZero())
		sweep(f, tcpOSCOREObserveCancelBackstop)
		require.NotContains(t, f.cc.oscoreExchanges, key)
	})

	t.Run("unprotected error while a released registration waits for its cancellation", func(t *testing.T) {
		f := setup(t)
		f.cc.CancelObservation(message.Token(token))
		unprotected := pool.NewMessage(context.Background())
		unprotected.SetMessage(message.Message{Code: codes.Unauthorized, Token: message.Token(token)})
		require.NoError(t, f.cc.unprotectResponse(unprotected))
		require.Contains(t, f.cc.oscoreExchanges, key,
			"an unprotected error must not end a pending cancellation")
		require.ErrorIs(t, f.cc.unprotectResponse(plaintextResponse()), oscore.ErrOSCORERequired)
		require.NoError(t, f.cc.unprotectResponse(protectedResponse(t, f, f.serverCancelExchange, "deregistered")))
		require.NotContains(t, f.cc.oscoreExchanges, key)
	})

	t.Run("cancellation response after its Do outlived the released registration", func(t *testing.T) {
		f := setup(t)
		doWaits(f)
		f.cc.CancelObservation(message.Token(token))
		// The Do waits past the expiry of the released registration, then
		// ends; the response to the cancellation arrives within the expiry
		// that starts then.
		sweep(f, 2*tcpOSCOREObserveCancelBackstop)
		req := pool.NewMessage(context.WithValue(context.Background(), tcpOSCOREResponseRequirementKey{}, f.clientCancelExchange))
		req.SetToken(message.Token(token))
		f.cc.releaseTCPOSCOREResponseRequirement(req)
		sweep(f, tcpOSCOREObserveCancelBackstop/2)
		require.Contains(t, f.cc.oscoreExchanges, key,
			"the sweep must keep the registration while its cancellation is pending")
		require.NoError(t, f.cc.unprotectResponse(protectedResponse(t, f, f.serverCancelExchange, "deregistered")),
			"the lookup must keep the registration while its cancellation is pending")
	})

	t.Run("block-wise Do of the cancellation ends", func(t *testing.T) {
		f := setup(t)
		doWaits(f)
		consumer := &tcpOSCOREBlockwiseConsumer{}
		consumer.retain(key, f.clientCancelExchange)
		f.cc.releaseTCPOSCOREBlockwiseConsumer(consumer)
		require.False(t, f.cc.oscoreExchanges[key].cancelExpires.IsZero(),
			"the cancellation must start to expire when its block-wise Do ends")
		sweep(f, tcpOSCOREObserveCancelBackstop)
		require.Nil(t, f.cc.oscoreExchanges[key].cancelContext, "the cancellation must expire")
	})

	t.Run("rollback restores a cancellation whose Do ended", func(t *testing.T) {
		f := setup(t)
		// previous has a cancellation that a Do waited for and that has
		// ended; a newer cancellation is attached and its write fails.
		previous := f.cc.oscoreExchanges[key]
		previous.cancelExpires = time.Time{}
		f.cc.oscoreRequiredResponses.Remove(key, f.clientCancelExchange)
		newer := previous
		newer.cancelExchange = f.serverObserveExchange
		f.cc.oscoreExchanges[key] = newer
		f.cc.rollbackTCPOSCOREWrite(key, newer.cancelExchange, previous, true, true, nil)
		require.False(t, f.cc.oscoreExchanges[key].cancelExpires.IsZero(),
			"a restored cancellation whose Do ended must expire")
		sweep(f, tcpOSCOREObserveCancelBackstop)
		require.Nil(t, f.cc.oscoreExchanges[key].cancelContext, "the cancellation must expire")
	})

	t.Run("cancellation write fails after final response", func(t *testing.T) {
		f := setup(t)
		// The cancellation is published, and its write is pending while the
		// final response arrives.
		finalResponse(t, f)
		require.Contains(t, f.cc.oscoreExchanges, key)

		f.cc.rollbackTCPOSCOREWrite(key, f.clientCancelExchange, f.previous, true, true, nil)
		require.NotContains(t, f.cc.oscoreExchanges, key,
			"a failed cancellation must not restore the answered exchange")
		require.NotContains(t, f.cc.oscoreRequiredResponses, key)

		*f.now = f.now.Add(1000 * tcpOSCOREObserveCancelBackstop)
		f.cc.oscoreMu.Lock()
		f.cc.expireTCPOSCOREExchangesLocked(*f.now)
		f.cc.expireTCPOSCOREResponseRequirementsLocked(*f.now)
		f.cc.oscoreMu.Unlock()
		require.NotContains(t, f.cc.oscoreExchanges, key)
		require.NotContains(t, f.cc.oscoreRequiredResponses, key)
	})
}

func TestTCPOSCOREUnprotectedErrorKeepsActiveObservationExchange(t *testing.T) {
	for _, established := range []bool{false, true} {
		t.Run(fmt.Sprintf("established=%t", established), func(t *testing.T) {
			const masterSecret = "TCP OSCORE unprotected error during observation"
			clientContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte(masterSecret),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			serverContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte(masterSecret),
				SenderID:                     []byte("server"),
				RecipientID:                  []byte("client"),
			})
			require.NoError(t, err)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
			require.NoError(t, err)

			token := message.Token("tcp-observe")
			options, _, err := (message.Options{}).SetObserve(nil, 0)
			require.NoError(t, err)
			request, clientExchange, err := clientContext.ProtectRequest(message.Message{
				Code: codes.GET, Token: token, Options: options,
			})
			require.NoError(t, err)
			_, serverExchange, err := serverContext.UnprotectRequest(request)
			require.NoError(t, err)
			cc := &Conn{
				oscoreProcessor:         processor,
				oscoreExchanges:         make(oscore.ExchangeTracker[tcpOSCOREExchange]),
				oscoreRequiredResponses: oscore.NewResponseRequirements(),
			}
			key := oscore.ExchangeTrackerKey(token)
			cc.oscoreExchanges[key] = tcpOSCOREExchange{
				context:  clientContext,
				exchange: clientExchange,
				observe:  true,
				expires:  time.Now().Add(time.Minute),
			}
			notify := func(observe uint32) error {
				notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), observe)
				require.NoError(t, err)
				notification, err := serverContext.ProtectResponse(message.Message{
					Code: codes.Content, Token: token, Options: notificationOptions,
				}, serverExchange)
				require.NoError(t, err)
				r := pool.NewMessage(context.Background())
				r.SetMessage(notification)
				return cc.unprotectResponse(r)
			}
			if established {
				require.NoError(t, notify(1))
			}

			unprotected := pool.NewMessage(context.Background())
			unprotected.SetMessage(message.Message{Code: codes.Unauthorized, Token: token})
			require.NoError(t, cc.unprotectResponse(unprotected))
			require.True(t, oscore.IsUnprotectedProcessingError(unprotected.Context()))

			if !established {
				// The error answered the registration, which failed.
				require.NotContains(t, cc.oscoreExchanges, key)
				return
			}
			require.Contains(t, cc.oscoreExchanges, key,
				"an unprotected error must not end the exchange of an active observation")
			require.NoError(t, notify(2), "a later protected notification must still be verified")
			current, exists := cc.oscoreExchanges[key]
			require.True(t, exists, "the exchange must outlive the next notification")
			require.True(t, current.activeObservation())
		})
	}
}

func TestTCPOSCOREExchangeExpiryRetainsActiveCancellationRequirement(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE cancellation requirement expiry"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	registrationOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	_, observeExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token("cancel"), Options: registrationOptions,
	})
	require.NoError(t, err)
	cancelOptions, _, err := (message.Options{}).SetObserve([]byte{0}, 1)
	require.NoError(t, err)
	_, cancelExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token("cancel"), Options: cancelOptions,
	})
	require.NoError(t, err)

	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	key := oscore.ExchangeTrackerKey(message.Token("cancel"))
	cc := &Conn{
		oscoreNow: func() time.Time { return now },
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				context:        securityContext,
				exchange:       observeExchange,
				observe:        true,
				expires:        now.Add(-time.Second),
				cancelContext:  securityContext,
				cancelExchange: cancelExchange,
				cancelExpires:  now.Add(time.Minute),
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {cancelExchange: now.Add(time.Minute)},
		},
	}

	cc.oscoreMu.Lock()
	cc.expireTCPOSCOREExchangesLocked(now)
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
	cc.oscoreMu.Unlock()
	_, exists := cc.oscoreExchanges[key]
	require.True(t, exists, "expired primary exchange must remain while cancellation response is required")

	exchange, exists := cc.oscoreExchangeForResponse(key)
	require.True(t, exists, "response lookup must preserve cancellation credentials")
	require.Equal(t, cancelExchange, exchange.cancelExchange)
}

func TestTCPOSCOREExchangeLookupRetainsUnexpiredResponseRequirement(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP OSCORE response requirement expiry"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	request, exchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token("response-requirement"),
	})
	require.NoError(t, err)

	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	key := oscore.ExchangeTrackerKey(request.Token)
	cc := &Conn{
		oscoreNow: func() time.Time { return now },
		oscoreExchanges: oscore.ExchangeTracker[tcpOSCOREExchange]{
			key: {
				context:  securityContext,
				exchange: exchange,
				expires:  now.Add(-time.Second),
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {exchange: now.Add(time.Minute)},
		},
	}

	got, exists := cc.oscoreExchangeForResponse(key)
	require.True(t, exists, "lookup must retain an exchange while its response requirement is unexpired")
	require.Equal(t, exchange, got.exchange)
}

func TestConnReceiveCleanupPreservesOwnerAcquisition(t *testing.T) {
	ctx := context.Background()
	session := &Session{messagePool: pool.New(1, 2048)}
	session.ctx = connctx.New(ctx)
	cc := &Conn{session: session}
	for i := 0; i < 64; i++ {
		req := cc.AcquireMessage(ctx)
		req.SetCode(codes.Content)
		var owned *pool.Message
		cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			w.Message().SetModified(false)
			r.Hijack()
			cc.ReleaseMessage(r)
			owned = cc.AcquireMessage(ctx)
			owned.SetCode(codes.GET)
			owned.SetMessageID(42)
		})
		require.Equal(t, codes.GET, owned.Code(), "receive cleanup must not reset the owner's acquisition")
		require.Equal(t, int32(42), owned.MessageID())
		cc.ReleaseMessage(owned)
	}
}

func TestReleaseMessageIfNotHijackedForwarding(t *testing.T) {
	session := &Session{messagePool: pool.New(1, 2048)}
	cc := &Conn{session: session}

	connMessage := cc.AcquireMessage(context.Background())
	connMessage.SetCode(codes.GET)
	cc.ReleaseMessageIfNotHijacked(connMessage, connMessage.Generation())
	require.Equal(t, codes.Empty, connMessage.Code(), "Conn should forward the release to its pool")

	sessionMessage := session.AcquireMessage(context.Background())
	sessionMessage.SetCode(codes.POST)
	sessionMessage.Hijack()
	session.ReleaseMessageIfNotHijacked(sessionMessage, sessionMessage.Generation())
	require.Equal(t, codes.POST, sessionMessage.Code(), "Session should preserve hijacked messages")
	require.True(t, sessionMessage.IsHijacked())
	session.ReleaseMessage(sessionMessage)
}

func TestOSCOREObservationNotificationCarriesObserverIdentity(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("observation notification identity"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(coapNet.NewConn(&tcpClientWriteRecorder{}), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	const token = "\x7a"
	cc.oscoreObservations[token] = tcpOSCORERequestContext{context: securityContext}

	msg := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(message.Token(token))
	msg.SetObserve(2)
	ctx := msg.Context()
	restore := cc.withObservationRequestInfo(msg)
	info, ok := oscore.RequestInfoFromContext(msg.Context())
	require.True(t, ok)
	require.True(t, info.Protected)
	require.Equal(t, []byte("client"), info.RecipientID)
	restore()
	require.Equal(t, ctx, msg.Context())

	msg.Remove(message.Observe)
	msg.SetCode(codes.NotFound)
	restore = cc.withObservationRequestInfo(msg)
	info, ok = oscore.RequestInfoFromContext(msg.Context())
	require.True(t, ok, "a response that ends the observation gets the identity of the observer")
	require.Equal(t, []byte("client"), info.RecipientID)
	restore()

	msg.SetToken(message.Token("\x7b"))
	cc.withObservationRequestInfo(msg)()
	_, ok = oscore.RequestInfoFromContext(msg.Context())
	require.False(t, ok, "a notification without an OSCORE observation is not given an identity")
}

// tcpUnknownInnerCriticalOptions are critical options that no layer knows.
// OSCORE treats unknown options as Class E, so they travel encrypted.
var tcpUnknownInnerCriticalOptions = []message.OptionID{65001, 65003, 65005}

type tcpBadOptionTestConn struct {
	client   *oscore.Context
	cc       *Conn
	session  *Session
	peerConn net.Conn
	reported chan error
}

func newTCPBadOptionTestConn(t *testing.T, plaintextPolicy oscore.PlaintextPolicy) tcpBadOptionTestConn {
	t.Helper()
	const masterSecret = "TCP protected bad option response"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: plaintextPolicy,
	})
	require.NoError(t, err)
	serverConn, peerConn := net.Pipe()
	t.Cleanup(func() {
		_ = serverConn.Close()
		_ = peerConn.Close()
	})
	reported := make(chan error, 8)
	session := &Session{
		connection:     coapNet.NewConn(serverConn),
		messagePool:    pool.New(0, 0),
		errors:         func(err error) { reported <- err },
		requestMonitor: acceptAllRequests,
	}
	cc := &Conn{
		oscoreProcessor:    processor,
		oscoreObservations: make(map[string]tcpOSCORERequestContext),
		session:            session,
	}
	return tcpBadOptionTestConn{client: clientContext, cc: cc, session: session, peerConn: peerConn, reported: reported}
}

// acceptAllRequests is the request monitor newSession sets by default, for a
// Session built in a test without newSession.
func acceptAllRequests(*Conn, *pool.Message) (bool, error) {
	return false, nil
}

func tcpUnknownCriticalOptions(t *testing.T, observe *uint32) message.Options {
	t.Helper()
	options := make(message.Options, 0, len(tcpUnknownInnerCriticalOptions)+1)
	if observe != nil {
		var err error
		options, _, err = options.SetObserve(make([]byte, 4), *observe)
		require.NoError(t, err)
	}
	for _, id := range tcpUnknownInnerCriticalOptions {
		options = append(options, message.Option{ID: id, Value: []byte{1}})
	}
	return options
}

type tcpHandleResult struct {
	drop bool
	err  error
}

// handle passes request, requestSize bytes on the wire, through
// handleReceivedRequest in a new goroutine and returns its result.
func (tc tcpBadOptionTestConn) handle(request *pool.Message, requestSize int) <-chan tcpHandleResult {
	handled := make(chan tcpHandleResult, 1)
	go func() {
		drop, handleErr := tc.session.handleReceivedRequest(tc.cc, request, requestSize)
		handled <- tcpHandleResult{drop: drop, err: handleErr}
	}()
	return handled
}

// dropWithoutReply passes request, requestSize bytes on the wire, through
// handleReceivedRequest, which must drop it without writing to the peer.
func (tc tcpBadOptionTestConn) dropWithoutReply(t *testing.T, request *pool.Message, requestSize int) {
	t.Helper()
	handled := tc.handle(request, requestSize)
	// A write to a net.Pipe blocks until the peer reads, so a reply would be
	// read here.
	require.NoError(t, tc.peerConn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	n, err := tc.peerConn.Read(make([]byte, 256))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "unexpected reply of %d bytes", n)
	select {
	case result := <-handled:
		require.NoError(t, result.err)
		require.True(t, result.drop)
	case <-time.After(time.Second):
		require.FailNow(t, "TCP request processing did not finish")
	}
	select {
	case reportedErr := <-tc.reported:
		require.FailNow(t, "unexpected error", reportedErr)
	default:
	}
}

// exchange passes request, requestSize bytes on the wire, through
// handleReceivedRequest, which must drop it, and returns the reply read from
// the peer and its wire form.
func (tc tcpBadOptionTestConn) exchange(t *testing.T, request *pool.Message, requestSize int) (*pool.Message, []byte) {
	t.Helper()
	handled := tc.handle(request, requestSize)
	require.NoError(t, tc.peerConn.SetReadDeadline(time.Now().Add(time.Second)))
	responseWire := make([]byte, 0, 256)
	buf := make([]byte, 256)
	response := pool.NewMessage(context.Background())
	for {
		n, readErr := tc.peerConn.Read(buf)
		require.NoError(t, readErr)
		responseWire = append(responseWire, buf[:n]...)
		if _, decodeErr := response.UnmarshalWithDecoder(coder.DefaultCoder, responseWire); decodeErr == nil {
			break
		}
	}
	select {
	case result := <-handled:
		require.NoError(t, result.err)
		require.True(t, result.drop)
	case <-time.After(time.Second):
		require.FailNow(t, "TCP request processing did not finish")
	}
	select {
	case reportedErr := <-tc.reported:
		require.FailNow(t, "unexpected error", reportedErr)
	default:
	}
	return response, responseWire
}

func (tc tcpBadOptionTestConn) protectedRequest(t *testing.T, request message.Message) (*pool.Message, []byte, oscore.Exchange) {
	t.Helper()
	protectedRequest, exchange, err := tc.client.ProtectRequest(request)
	require.NoError(t, err)
	for _, id := range tcpUnknownInnerCriticalOptions {
		require.False(t, protectedRequest.Options.HasOption(id), "option %d must be an inner option", id)
	}
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	requestWire, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return wireRequest, requestWire, exchange
}

func (tc tcpBadOptionTestConn) requireProtectedBadOption(
	t *testing.T, response *pool.Message, responseWire []byte, exchange oscore.Exchange,
) {
	t.Helper()
	require.True(t, response.HasOption(message.OSCORE), "the Bad Option reply must be protected")
	require.NotContains(t, string(responseWire), "unknown critical option")
	for _, id := range tcpUnknownInnerCriticalOptions {
		require.False(t, response.HasOption(id))
		require.NotContains(t, string(responseWire), strconv.Itoa(int(id)))
	}
	outer, err := poolMessageToOSCOREMessage(response)
	require.NoError(t, err)
	plaintext, err := tc.client.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.BadOption, plaintext.Code)
	require.Empty(t, plaintext.Payload)
}

func TestTCPOSCORERequestWithUnknownInnerCriticalOptionGetsProtectedBadOption(t *testing.T) {
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)
	request, requestWire, exchange := tc.protectedRequest(t, message.Message{
		Code:    codes.GET,
		Token:   message.Token{0x48},
		Options: tcpUnknownCriticalOptions(t, nil),
	})
	response, responseWire := tc.exchange(t, request, len(requestWire))
	tc.requireProtectedBadOption(t, response, responseWire, exchange)
	require.Equal(t, message.Token{0x48}, response.Token())
	// Without Observe, the reply uses the request's nonce and has no inner
	// options and no payload, so it is no larger than the request.
	require.LessOrEqual(t, len(responseWire), len(requestWire))
}

// The request monitor runs before the unrecognized critical option check, so
// a request it drops gets no 4.02, and it sees the inner options of a
// protected request.
func TestTCPRequestMonitorSeesRequestWithUnknownCriticalOption(t *testing.T) {
	tests := []struct {
		name      string
		protected bool
		drop      bool
	}{
		{name: "plaintext dropped", drop: true},
		{name: "protected dropped", protected: true, drop: true},
		{name: "protected accepted", protected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := oscore.PlaintextDisabled
			if !tt.protected {
				policy = oscore.PlaintextAllowed
			}
			tc := newTCPBadOptionTestConn(t, policy)
			var monitorCalls atomic.Int32
			tc.session.requestMonitor = func(_ *Conn, req *pool.Message) (bool, error) {
				for _, id := range tcpUnknownInnerCriticalOptions {
					if !req.HasOption(id) {
						return false, fmt.Errorf("the monitor does not see option %d", id)
					}
				}
				monitorCalls.Add(1)
				return tt.drop, nil
			}
			plain := message.Message{
				Code:    codes.GET,
				Token:   message.Token{0x4c},
				Options: tcpUnknownCriticalOptions(t, nil),
			}
			var request *pool.Message
			var requestWire []byte
			var exchange oscore.Exchange
			if tt.protected {
				request, requestWire, exchange = tc.protectedRequest(t, plain)
			} else {
				request = pool.NewMessage(context.Background())
				request.SetMessage(plain)
				var err error
				requestWire, err = request.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
			}
			if tt.drop {
				tc.dropWithoutReply(t, request, len(requestWire))
			} else {
				response, responseWire := tc.exchange(t, request, len(requestWire))
				tc.requireProtectedBadOption(t, response, responseWire, exchange)
			}
			require.Equal(t, int32(1), monitorCalls.Load())
		})
	}
}

func TestTCPPlaintextRequestWithUnknownCriticalOptionGetsDiagnostic(t *testing.T) {
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextAllowed)
	request := pool.NewMessage(context.Background())
	request.SetMessage(message.Message{
		Code:  codes.GET,
		Token: message.Token{0x49},
		// The Uri-Path leaves room in the size-bounded reply for the full
		// diagnostic.
		Options: message.Options{
			{ID: message.URIPath, Value: []byte("a-path-long-enough-for-the-diagnostic")},
			{ID: 65001, Value: []byte{1}},
		},
	})
	requestWire, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	response, responseWire := tc.exchange(t, request, len(requestWire))
	require.Equal(t, codes.BadOption, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "unknown critical option(s): 65001", string(body))
	require.LessOrEqual(t, len(responseWire), len(requestWire))
}

func TestTCPOSCOREBadOptionReregistrationKeepsObservation(t *testing.T) {
	token := message.Token{0x4a}
	key := oscore.ExchangeTrackerKey(token)
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)

	// Register the observation.
	observeRegister := uint32(0)
	registerOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), observeRegister)
	require.NoError(t, err)
	request, _, _ := tc.protectedRequest(t, message.Message{
		Code: codes.GET, Token: token, Options: registerOptions,
	})
	require.NoError(t, tc.cc.unprotectIncomingRequest(request))
	binding, ok := request.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	require.True(t, ok)
	responseOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.ResetOptionsTo(responseOptions)
	require.NoError(t, tc.cc.protectTCPResponseForRequest(response, binding, key, observeRegister, nil))
	tc.cc.oscoreMu.Lock()
	_, observed := tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed)

	// A re-registration with the same token and an unknown critical option is
	// rejected before the handler, so it must not end the observation.
	request, requestWire, exchange := tc.protectedRequest(t, message.Message{
		Code: codes.GET, Token: token, Options: tcpUnknownCriticalOptions(t, &observeRegister),
	})
	badOption, badOptionWire := tc.exchange(t, request, len(requestWire))
	tc.requireProtectedBadOption(t, badOption, badOptionWire, exchange)
	tc.cc.oscoreMu.Lock()
	_, observed = tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed, "the rejected re-registration must keep the observation")

	// The next notification is still protected.
	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.ResetOptionsTo(notificationOptions)
	notification.SetBody(bytes.NewReader([]byte("representation")))
	_, err = tc.cc.protectObservationResponse(notification)
	require.NoError(t, err)
	require.True(t, notification.HasOption(message.OSCORE), "the notification must stay protected")
	body, err := notification.ReadBody()
	require.NoError(t, err)
	require.NotContains(t, string(body), "representation")
}

func TestTCPOSCOREBadOptionProtectionFailureKeepsConnection(t *testing.T) {
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)
	request, requestWire, _ := tc.protectedRequest(t, message.Message{
		Code:    codes.GET,
		Token:   message.Token{0x4c},
		Options: tcpUnknownCriticalOptions(t, nil),
	})
	require.NoError(t, tc.cc.unprotectIncomingRequest(request))
	binding, ok := request.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	require.True(t, ok)
	// Use up the single response the exchange allows, so that protecting the
	// 4.02 fails.
	consumed := pool.NewMessage(context.Background())
	consumed.SetCode(codes.Content)
	consumed.SetToken(request.Token())
	require.NoError(t, protectTCPResponse(consumed, binding))

	written := make(chan struct{})
	go func() {
		defer close(written)
		var b [1]byte
		_ = tc.peerConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if n, _ := tc.peerConn.Read(b[:]); n > 0 {
			tc.reported <- errors.New("a reply was written")
		}
	}()
	drop, err := tc.session.shouldDropRequest(tc.cc, request, len(requestWire))
	require.NoError(t, err, "a protection failure must not close the connection")
	require.True(t, drop)
	<-written
	select {
	case reportedErr := <-tc.reported:
		require.ErrorIs(t, reportedErr, oscore.ErrReplay)
	default:
		require.FailNow(t, "the protection error was not reported")
	}
	select {
	case reportedErr := <-tc.reported:
		require.FailNow(t, "unexpected error", reportedErr)
	default:
	}
}

// newConnWithAtomicStreams creates a connection whose streams are atomic or
// not. AtomicStreams is global and read only when a connection is created, so
// it is restored at once; that is safe only because no test of this package
// runs in parallel.
func newConnWithAtomicStreams(c net.Conn, atomicStreams bool) *coapNet.Conn {
	previous := writecontext.SetAtomicStreams(atomicStreams)
	defer writecontext.SetAtomicStreams(previous)
	return coapNet.NewConn(c)
}

func TestAbortOnMalformedMessageReturnsWhenThePeerStopsReading(t *testing.T) {
	const abortTimeout = 100 * time.Millisecond
	for _, atomicStreams := range []bool{false, true} {
		// An atomic stream, as TLS is and every stream on Windows, starts the
		// write within the frame bounds, so a request deadline alone would let
		// it run on for the frame completion timeout.
		t.Run(fmt.Sprintf("atomic=%v", atomicStreams), func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			conn := newConnWithAtomicStreams(local, atomicStreams)
			reported := make(chan error, 8)
			cfg := DefaultConfig
			cfg.DisableTCPSignalMessageCSM = true
			cfg.WriteTimeout = 0
			cfg.Errors = func(err error) { reported <- err }
			cc := NewConnWithOpts(conn, &cfg)
			cc.session.abortTimeout = abortTimeout

			done := make(chan error, 1)
			start := time.Now()
			go func() {
				done <- cc.Run()
			}()
			// A truncated option; the peer then never reads, so the Abort write
			// blocks until its deadline.
			_, err := peer.Write([]byte{0x10, byte(codes.GET), 0xd0})
			require.NoError(t, err)
			// The frame completion timeout is 5 seconds; the Abort write is
			// bounded by twice the abort timeout.
			select {
			case err := <-done:
				require.ErrorContains(t, err, "option truncated")
			case <-time.After(3 * time.Second):
				require.FailNow(t, "closing on a malformed message stalled on a peer that stops reading")
			}
			require.GreaterOrEqual(t, time.Since(start), abortTimeout, "the Abort write was not attempted")
			var abortErr error
			for len(reported) > 0 {
				if err := <-reported; strings.Contains(err.Error(), "cannot send abort") {
					abortErr = err
				}
			}
			require.ErrorIs(t, abortErr, context.DeadlineExceeded, "the Abort write did not time out")
		})
	}
}

// invalidHeaderPrefixes are invalid headers without their code byte.
var invalidHeaderPrefixes = []struct {
	name   string
	prefix []byte
}{
	// TKL values 9-15 are reserved.
	{name: "reserved token length", prefix: []byte{0x0f}},
	// Len 15 with an extended length that cannot be represented.
	{name: "unrepresentable message length", prefix: []byte{0xf1, 0xff, 0xfe, 0xfe, 0xf3}},
}

func TestDecodeMalformedHeaderWaitsForTheCode(t *testing.T) {
	for _, tt := range invalidHeaderPrefixes {
		for _, code := range []codes.Code{codes.GET, codes.Abort} {
			t.Run(tt.name+"/"+code.String(), func(t *testing.T) {
				s := &Session{maxMessageSize: 1024, messagePool: pool.New(0, 0)}
				// A header error is not reported as malformed before its code
				// byte arrives.
				for n := 1; n <= len(tt.prefix); n++ {
					msg, _, ready, err := s.decodeMessageFromBuffer(bytes.NewBuffer(bytes.Clone(tt.prefix[:n])))
					require.False(t, ready)
					require.Nil(t, msg)
					var malformed *malformedMessageError
					require.NotErrorAs(t, err, &malformed, "prefix %x", tt.prefix[:n])
				}
				var incomplete *incompleteHeaderError
				_, _, _, err := s.decodeMessageFromBuffer(bytes.NewBuffer(bytes.Clone(tt.prefix)))
				require.ErrorAs(t, err, &incomplete)
				frame := append(bytes.Clone(tt.prefix), byte(code))
				_, _, _, err = s.decodeMessageFromBuffer(bytes.NewBuffer(frame))
				var malformed *malformedMessageError
				require.ErrorAs(t, err, &malformed)
				require.Equal(t, code, malformed.code)
			})
		}
	}
}

// pipeSession runs a connection over net.Pipe without a CSM. A write to the
// returned peer returns once Run has read it.
func pipeSession(t *testing.T, abortTimeout time.Duration) (net.Conn, <-chan error) {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.CloseSocket = true
	cc := NewConnWithOpts(coapNet.NewConn(local), &cfg)
	cc.session.abortTimeout = abortTimeout
	done := make(chan error, 1)
	go func() {
		done <- cc.Run()
	}()
	return peer, done
}

// readPipeFrames returns the codes of the frames read from peer until it is
// closed.
func readPipeFrames(peer net.Conn) <-chan []codes.Code {
	frames := make(chan []codes.Code, 1)
	go func() {
		data, _ := io.ReadAll(peer)
		var got []codes.Code
		for len(data) > 0 {
			var m message.Message
			n, err := coder.DefaultCoder.Decode(data, &m)
			if err != nil {
				break
			}
			got = append(got, m.Code)
			data = data[n:]
		}
		frames <- got
	}()
	return frames
}

func TestSplitInvalidHeaderGetsAbortOnlyForNonAbort(t *testing.T) {
	for _, tt := range invalidHeaderPrefixes {
		for _, code := range []codes.Code{codes.GET, codes.Abort} {
			t.Run(tt.name+"/"+code.String(), func(t *testing.T) {
				peer, done := pipeSession(t, time.Second)
				frames := readPipeFrames(peer)
				// net.Pipe returns from Write once Run has read the bytes, so
				// the header is processed without its code byte first.
				_, err := peer.Write(tt.prefix)
				require.NoError(t, err)
				_, err = peer.Write([]byte{byte(code)})
				require.NoError(t, err)
				select {
				case err := <-done:
					require.ErrorContains(t, err, "cannot decode header")
				case <-time.After(5 * time.Second):
					require.FailNow(t, "the connection was not closed")
				}
				want := []codes.Code{codes.Abort}
				if code == codes.Abort {
					want = nil
				}
				require.Equal(t, want, <-frames)
			})
		}
	}
}

func TestInvalidHeaderWithoutCodeClosesWithoutAbort(t *testing.T) {
	const abortTimeout = 100 * time.Millisecond
	t.Run("silent peer", func(t *testing.T) {
		peer, done := pipeSession(t, abortTimeout)
		frames := readPipeFrames(peer)
		// Len 15 and TKL 15: invalid, and its code byte never comes.
		_, err := peer.Write([]byte{0xff})
		require.NoError(t, err)
		select {
		case err := <-done:
			require.ErrorContains(t, err, "cannot decode header")
		case <-time.After(3 * time.Second):
			require.FailNow(t, "the wait for the code byte was not bounded")
		}
		require.Empty(t, <-frames)
	})
	t.Run("peer closes", func(t *testing.T) {
		peer, done := pipeSession(t, time.Minute)
		_, err := peer.Write([]byte{0x0f})
		require.NoError(t, err)
		require.NoError(t, peer.Close())
		select {
		case err := <-done:
			require.ErrorContains(t, err, "cannot decode header")
		case <-time.After(3 * time.Second):
			require.FailNow(t, "the connection was not closed")
		}
	})
}

func TestHandlerResponseAfterAbortKeepsConnectionForDrain(t *testing.T) {
	local, peer := net.Pipe()
	defer peer.Close()
	reported := make(chan error, 8)
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.CloseSocket = true
	cfg.Errors = func(err error) { reported <- err }
	cc := NewConnWithOpts(coapNet.NewConn(local), &cfg)
	// An Abort was written as the last frame; the peer does not read it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, cc.session.connection.WriteFinalWithContext(ctx, []byte{0}))

	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetToken(message.Token{1})
	cc.writeHandlerMessage(resp, true, false)

	// The rejected response neither closes the connection, which Run drains
	// and closes, nor is reported.
	select {
	case <-cc.Context().Done():
		require.FailNow(t, "the connection was closed")
	default:
	}
	require.Empty(t, reported)
}

func TestInvalidHeaderLeavesNoReadDeadlineOnAnOwnedSocket(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	// The caller owns the socket.
	cfg.CloseSocket = false
	cc := NewConnWithOpts(coapNet.NewConn(local), &cfg)
	cc.session.abortTimeout = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		done <- cc.Run()
	}()
	// An invalid header whose code byte never comes.
	_, err := peer.Write([]byte{0xff})
	require.NoError(t, err)
	select {
	case runErr := <-done:
		require.ErrorContains(t, runErr, "cannot decode header")
	case <-time.After(3 * time.Second):
		require.FailNow(t, "the wait for the code byte was not bounded")
	}
	// The owner can still read the socket without the deadline of the wait.
	go func() {
		_, _ = peer.Write([]byte{1})
	}()
	b := make([]byte, 1)
	_, err = local.Read(b)
	require.NoError(t, err)
}

// TestShouldWriteHandlerMessageRefusesNonResponseReply checks that a reply to
// a request is written only with a response code or as a signal: a request
// code or a code of a reserved class is reported and not sent.
func TestShouldWriteHandlerMessageRefusesNonResponseReply(t *testing.T) {
	var reported []error
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	cc := &Conn{session: &Session{
		connection: coapNet.NewConn(local),
		errors:     func(err error) { reported = append(reported, err) },
	}}
	for code := 0; code <= 255; code++ {
		c := codes.Code(code)
		reported = reported[:0]
		want := codes.IsResponseClassCode(c) || isTCPSignalCode(c)
		require.Equal(t, want, cc.shouldWriteHandlerMessage(true, c), "code %v", c)
		if want || c == codes.Empty {
			require.Empty(t, reported, "code %v", c)
		} else {
			require.Len(t, reported, 1, "code %v", c)
		}
		// Handling a received response, only a request or a signal is written.
		require.Equal(t, codes.IsRequestClassCode(c) || isTCPSignalCode(c), cc.shouldWriteHandlerMessage(false, c), "code %v", c)
	}
}
