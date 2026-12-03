package client

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	coapClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func TestReceivedMessageMetadataCapturedBeforeDelivery(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = false
	cfg.Errors = func(err error) { t.Error(err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		// Simulate immediate reuse after transferring ownership to a handler.
		req.Reset()
		req.SetOptionUint32(message.QBlock2, 0)
	}
	cc := NewConnWithOpts(session, &cfg)
	cc.qDatagramLimit = 1
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetMessageID(123)
	req.SetToken([]byte("owner"))
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	written := session.lastWritten()
	require.NotNil(t, written)
	require.Equal(t, codes.Content, written.Code(),
		"reused input options must not enable Q datagram validation")
	require.Equal(t, message.Confirmable, written.Type(),
		"reused input options must not change the original response mode")
}

func TestHijackedResponseCanBeReleasedImmediately(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	for i := 0; i < 100; i++ {
		token := message.Token{byte(i + 1)}
		responses, removeHandler, err := coapClient.RegisterRequestHandler(
			token, cc.tokenHandlerContainer, &cc.tokenlessHandler,
		)
		require.NoError(t, err)
		released := make(chan struct{})
		go func() {
			response := <-responses
			cc.ReleaseMessage(response)
			close(released)
		}()

		response := cc.AcquireMessage(context.Background())
		response.SetType(message.Confirmable)
		response.SetCode(codes.Content)
		response.SetMessageID(int32(i + 1))
		response.SetToken(token)
		cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)

		<-released
		require.NoError(t, removeHandler(nil))
	}
}

func TestBlock2ResponseFromWrongEndpointCannotMatchTokenHandler(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	peerA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 5683}
	peerB := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 5683}
	session.raddr = peerA
	token := message.Token("endpoint-check")
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(token)

	tokenHandlerCalled := false
	cc.tokenHandlerContainer.Store(token.Hash(), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		tokenHandlerCalled = true
	})
	defer cc.tokenHandlerContainer.Delete(token.Hash())

	response, err := cc.blockWise.Do(request, blockwise.SZX1024, session.MaxMessageSize(), peerA,
		func(*pool.Message) (*pool.Message, error) {
			session.raddr = peerB
			incoming := cc.AcquireMessage(context.Background())
			incoming.SetCode(codes.Content)
			incoming.SetType(message.Confirmable)
			incoming.SetMessageID(0x4567)
			incoming.SetToken(token)
			block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
			require.NoError(t, encodeErr)
			incoming.SetOptionUint32(message.Block2, block)
			cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

			received := cc.AcquireMessage(context.Background())
			received.SetCode(codes.Content)
			return received, nil
		})
	require.NoError(t, err)
	cc.ReleaseMessage(response)

	require.False(t, tokenHandlerCalled, "a token match must not bypass BlockWise endpoint validation")
	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x45, 0x67}, wire, "wrong-endpoint CON Block2 response must receive an Empty RST")
}

func TestBlock2ResponseFromWrongEndpointCannotMatchTokenlessHandler(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	peerA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 5683}
	peerB := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 5683}
	session.raddr = peerA
	tokenlessHandlerCalled := false
	removeTokenlessHandler, err := cc.tokenlessHandler.Register(
		func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			tokenlessHandlerCalled = true
		},
	)
	require.NoError(t, err)
	defer removeTokenlessHandler(true)

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)

	response, err := cc.blockWise.Do(request, blockwise.SZX1024, session.MaxMessageSize(), peerA,
		func(*pool.Message) (*pool.Message, error) {
			session.raddr = peerB
			incoming := cc.AcquireMessage(context.Background())
			incoming.SetCode(codes.Content)
			incoming.SetType(message.Confirmable)
			incoming.SetMessageID(0x456a)
			block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
			require.NoError(t, encodeErr)
			incoming.SetOptionUint32(message.Block2, block)
			cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

			received := cc.AcquireMessage(context.Background())
			received.SetCode(codes.Content)
			return received, nil
		})
	require.NoError(t, err)
	cc.ReleaseMessage(response)

	require.False(t, tokenlessHandlerCalled,
		"a tokenless request handler must not bypass BlockWise endpoint validation")
	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x45, 0x6a}, wire,
		"wrong-endpoint CON Block2 response must receive an Empty RST")
}

func TestPendingTokenlessBlockwiseRequestRemainsPairedWithoutDeadline(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, 10*time.Millisecond, func(err error) { t.Error(err) }, nil)
	}))

	request := cc.AcquireMessage(context.Background())
	defer func() {
		require.NoError(t, cc.Close())
		cc.ReleaseMessage(request)
	}()
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	responseResult := make(chan struct {
		response *pool.Message
		err      error
	}, 1)
	go func() {
		response, err := cc.doBlockwise(request)
		responseResult <- struct {
			response *pool.Message
			err      error
		}{response: response, err: err}
	}()

	require.Eventually(t, func() bool {
		return session.writtenCount() == 1
	}, time.Second, time.Millisecond)
	outgoing := session.lastWritten()
	ack := cc.AcquireMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(outgoing.MessageID())
	require.False(t, cc.handleSpecialMessages(ack))
	cc.ReleaseMessage(ack)
	time.Sleep(30 * time.Millisecond)

	incoming := cc.AcquireMessage(context.Background())
	incoming.SetCode(codes.Content)
	incoming.SetType(message.Confirmable)
	incoming.SetMessageID(0x456b)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
	require.NoError(t, err)
	incoming.SetOptionUint32(message.Block2, block)
	cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

	select {
	case result := <-responseResult:
		require.NoError(t, result.err)
		require.NotNil(t, result.response)
		require.Equal(t, codes.Content, result.response.Code())
		cc.ReleaseMessage(result.response)
	case <-time.After(time.Second):
		t.Fatal("same-peer Block2 response was not delivered to the pending tokenless request")
	}
}

func TestWriteMessageBlock2ResponseWithoutBlockwisePairCannotMatchTokenHandler(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	token := message.Token("custom-token-handler")
	handlerCalled := false
	cc.tokenHandlerContainer.Store(token.Hash(), func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
		handlerCalled = true
		require.Equal(t, token, response.Token())
		require.True(t, response.HasOption(message.Block2))
	})
	defer cc.tokenHandlerContainer.Delete(token.Hash())
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken(token)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- cc.WriteMessage(request)
	}()
	require.Eventually(t, func() bool {
		return session.writtenCount() == 1
	}, time.Second, time.Millisecond)
	outgoing := session.lastWritten()
	ack := cc.AcquireMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(outgoing.MessageID())
	require.False(t, cc.handleSpecialMessages(ack))
	cc.ReleaseMessage(ack)
	require.NoError(t, <-writeDone)

	incoming := cc.AcquireMessage(context.Background())
	incoming.SetCode(codes.Content)
	incoming.SetType(message.Confirmable)
	incoming.SetMessageID(0x4568)
	incoming.SetToken(token)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
	require.NoError(t, err)
	incoming.SetOptionUint32(message.Block2, block)
	cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

	require.False(t, handlerCalled,
		"a token handler must not claim a Block2 response without a tracked request")
	require.Equal(t, 2, session.writtenCount(), "the unmatched CON response should receive an Empty RST")
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x45, 0x68}, wire)
}

func TestUnpairedBlock2ResponseCanBeClaimedByUnmatchedResponseHandler(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	handlerCalled := false
	cfg.UnmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
		handlerCalled = true
		return true
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	incoming := cc.AcquireMessage(context.Background())
	incoming.SetCode(codes.Content)
	incoming.SetType(message.Confirmable)
	incoming.SetMessageID(0x4569)
	incoming.SetToken([]byte("multicast"))
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
	require.NoError(t, err)
	incoming.SetOptionUint32(message.Block2, block)
	cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

	require.True(t, handlerCalled, "the unmatched-response handler must still see unpaired Block2 responses")
	require.Equal(t, 1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x60, 0x00, 0x45, 0x69}, wire, "a claimed CON response should receive an Empty ACK")
}

func TestBlock2ResponseFromWrongEndpointCannotMatchObservation(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	peerA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 20), Port: 5683}
	peerB := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 21), Port: 5683}
	session.raddr = peerA
	token := message.Token("observed-endpoint")
	observeRequest := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(observeRequest)
	observeRequest.SetCode(codes.GET)
	observeRequest.SetType(message.NonConfirmable)
	observeRequest.SetToken(token)
	observeRequest.SetObserve(0)

	var callbackCount int
	observationReady := make(chan error, 1)
	go func() {
		_, err := cc.observationHandler.NewObservation(observeRequest, func(*pool.Message) {
			callbackCount++
		})
		observationReady <- err
	}()
	require.Eventually(t, func() bool {
		_, ok := cc.observationHandler.GetObservation(token.Hash())
		return ok
	}, time.Second, time.Millisecond)

	initial := cc.AcquireMessage(context.Background())
	initial.SetCode(codes.Content)
	initial.SetType(message.NonConfirmable)
	initial.SetToken(token)
	initial.SetObserve(0)
	cc.ProcessReceivedMessageWithHandler(initial, cc.handleReq)
	require.NoError(t, <-observationReady)
	require.Equal(t, 1, callbackCount, "the initial observation response should be delivered")
	callbackCount = 0

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(token)
	writtenBefore := session.writtenCount()
	response, err := cc.blockWise.Do(request, blockwise.SZX1024, session.MaxMessageSize(), peerA,
		func(*pool.Message) (*pool.Message, error) {
			session.raddr = peerB
			incoming := cc.AcquireMessage(context.Background())
			incoming.SetCode(codes.Content)
			incoming.SetType(message.Confirmable)
			incoming.SetMessageID(0x5678)
			incoming.SetToken(token)
			incoming.SetObserve(1)
			block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
			require.NoError(t, encodeErr)
			incoming.SetOptionUint32(message.Block2, block)
			cc.ProcessReceivedMessageWithHandler(incoming, cc.handleReq)

			received := cc.AcquireMessage(context.Background())
			received.SetCode(codes.Content)
			return received, nil
		})
	require.NoError(t, err)
	cc.ReleaseMessage(response)

	require.Zero(t, callbackCount, "a notification from another endpoint must not reach the active observation")
	require.Equal(t, writtenBefore+1, session.writtenCount())
	wire, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, []byte{0x70, 0x00, 0x56, 0x78}, wire, "wrong-endpoint CON Block2 response must receive an Empty RST")
	observation, ok := cc.observationHandler.GetObservation(token.Hash())
	require.True(t, ok)
	require.False(t, observation.Canceled(),
		"an endpoint-rejected notification must not cancel the observation")
}

func TestExternalHandlerDebugLogUsesCapturedMessageMetadata(t *testing.T) {
	session := newRecordingSession()
	var cc *Conn
	released := make(chan struct{})
	cfg := DefaultConfig
	cfg.BlockwiseEnable = false
	cfg.UnmatchedResponseHandler = func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) bool {
		go func() {
			cc.ReleaseMessage(response)
			reused := cc.AcquireMessage(context.Background())
			reused.SetCode(codes.NotFound)
			reused.SetType(message.NonConfirmable)
			reused.SetMessageID(99)
			reused.SetToken([]byte("reused"))
			cc.ReleaseMessage(reused)
			close(released)
		}()
		return true
	}
	cc = NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	var logs []string
	cc.debug = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	token := message.Token("original")
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.Content)
	request.SetType(message.Confirmable)
	request.SetMessageID(0x6789)
	request.SetToken(token)
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	require.True(t, cc.handleResponseClass(writer, request))
	<-released
	require.Contains(t, logs[len(logs)-1],
		fmt.Sprintf("code=%v type=%v mid=%d token=%x", codes.Content, message.Confirmable, 0x6789, token))
	require.NotContains(t, logs[len(logs)-1], "reused")
}
