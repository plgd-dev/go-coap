package udp_test

import (
	"bytes"
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// outerBlockwiseServer answers the datagrams of a client with OSCORE and Outer
// Block-wise, step by step.
type outerBlockwiseServer struct {
	t         *testing.T
	conn      net.PacketConn
	peer      net.Addr
	context   *oscore.Context
	messageID int32
}

func newOuterBlockwiseServer(t *testing.T, opts ...udp.Option) (*outerBlockwiseServer, *client.Conn) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	cc, err := udp.Dial(conn.LocalAddr().String(), append([]udp.Option{
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(func(err error) { t.Log(err) }),
	}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	_, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	return &outerBlockwiseServer{t: t, conn: conn, context: serverContext, messageID: 1000}, cc
}

func (s *outerBlockwiseServer) read() message.Message {
	s.t.Helper()
	buf := make([]byte, 1500)
	require.NoError(s.t, s.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, peer, err := s.conn.ReadFrom(buf)
	require.NoError(s.t, err)
	s.peer = peer
	msg := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(buf[:n], &msg)
	require.NoError(s.t, err)
	return msg
}

// readRequest returns the next request and the exchange that answers it.
func (s *outerBlockwiseServer) readRequest() (message.Message, oscore.Exchange) {
	s.t.Helper()
	request := s.read()
	_, exchange, err := s.context.UnprotectRequest(request)
	require.NoError(s.t, err)
	return request, exchange
}

func (s *outerBlockwiseServer) write(msg message.Message) {
	s.t.Helper()
	buf := make([]byte, 1500)
	n, err := coder.DefaultCoder.Encode(msg, buf)
	require.NoError(s.t, err)
	_, err = s.conn.WriteTo(buf[:n], s.peer)
	require.NoError(s.t, err)
}

func (s *outerBlockwiseServer) acknowledge(request message.Message) {
	s.t.Helper()
	s.write(message.Message{Type: message.Acknowledgement, Code: codes.Empty, MessageID: request.MessageID})
}

// protect returns the protected response with inner options to the request with
// token. It carries an outer Block option, so it is unprotected after block-wise.
func (s *outerBlockwiseServer) protect(token message.Token, exchange oscore.Exchange, inner ...message.Option) message.Message {
	s.t.Helper()
	response := message.Message{Code: codes.Content, Token: token, Payload: make([]byte, 16)}
	protect := s.context.ProtectResponse
	for _, option := range inner {
		response.Options = response.Options.Add(option)
		if option.ID == message.Observe {
			protect = s.context.ProtectResponseWithPartialIV
		}
	}
	protected, err := protect(response, exchange)
	require.NoError(s.t, err)
	s.messageID++
	protected.Type, protected.MessageID = message.NonConfirmable, s.messageID
	return withOption(protected, testBlockOption(s.t, message.Block2, blockwise.SZX1024, 0, false))
}

// tampered returns response as somebody without the keys could send it.
func tampered(response message.Message) message.Message {
	response.Payload = bytes.Clone(response.Payload)
	response.Payload[0] ^= 1
	response.MessageID += 1000
	return response
}

func firstInnerBlock(t *testing.T) message.Option {
	t.Helper()
	return testBlockOption(t, message.Block2, blockwise.SZX16, 0, true)
}

// A response that the server protected and that is refused is the only one that
// its request can get, so Do returns the error. One that is not authentic changes
// nothing.
func TestOSCOREOuterBlockwiseRefusedResponseEndsDo(t *testing.T) {
	for _, test := range []struct {
		name string
		typ  message.Type
		// acknowledged tells that an Empty ACK comes before the response.
		acknowledged bool
		// inBlocks tells that the response comes in several outer blocks.
		inBlocks  bool
		authentic bool
	}{
		{name: "piggybacked", typ: message.Acknowledgement, authentic: true},
		{name: "piggybacked in blocks", typ: message.Acknowledgement, inBlocks: true, authentic: true},
		{name: "separate Confirmable", typ: message.Confirmable, acknowledged: true, authentic: true},
		{name: "separate Non-confirmable", typ: message.NonConfirmable, acknowledged: true, authentic: true},
		{name: "before the acknowledgement", typ: message.NonConfirmable, authentic: true},
		{name: "not authentic", typ: message.NonConfirmable, acknowledged: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, cc := newOuterBlockwiseServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			type result struct {
				code codes.Code
				err  error
			}
			results := make(chan result, 1)
			get := func() {
				response, err := cc.Get(ctx, "/")
				if err != nil {
					results <- result{err: err}
					return
				}
				results <- result{code: response.Code()}
				cc.ReleaseMessage(response)
			}
			go get()
			request, exchange := s.readRequest()
			if test.acknowledged {
				s.acknowledge(request)
			}

			if !test.authentic {
				response := s.protect(request.Token, exchange)
				s.write(tampered(response))
				s.write(response)
				require.Equal(t, result{code: codes.Content}, <-results)
				return
			}
			refused := s.protect(request.Token, exchange, firstInnerBlock(t))
			refused.Type = test.typ
			if test.typ == message.Acknowledgement {
				refused.MessageID = request.MessageID
			}
			if test.inBlocks {
				s.writeInBlocks(refused)
			} else {
				s.write(refused)
			}
			if !test.acknowledged && test.typ != message.Acknowledgement {
				s.acknowledge(request)
			}
			require.ErrorIs(t, (<-results).err, blockwise.ErrRequestEntityIncomplete)
			if test.typ == message.Confirmable {
				// It answered the request, so it is acknowledged, also when it is
				// sent again.
				acknowledgement := s.read()
				require.Equal(t, message.Acknowledgement, acknowledgement.Type)
				require.Equal(t, refused.MessageID, acknowledgement.MessageID)
				s.write(refused)
				require.Equal(t, acknowledgement, s.read())
			}

			// The connection goes on.
			go get()
			request, exchange = s.readRequest()
			s.acknowledge(request)
			s.write(s.protect(request.Token, exchange))
			require.Equal(t, result{code: codes.Content}, <-results)
		})
	}
}

// The refused response to a probe for Q-Block tells nothing about Q-Block, so the
// request that waits for the probe is sent without it.
func TestOSCOREOuterBlockwiseRefusedProbeResponseKeepsRequest(t *testing.T) {
	s, cc := newOuterBlockwiseServer(t, options.WithQBlockwise(options.QBlockwiseAuto))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	results := make(chan error, 1)
	go func() {
		response, err := cc.Get(ctx, "/a")
		if err == nil {
			cc.ReleaseMessage(response)
		}
		results <- err
	}()
	probe, exchange := s.readRequest()
	s.acknowledge(probe)
	s.write(s.protect(probe.Token, exchange, firstInnerBlock(t)))

	request := s.read()
	plaintext, exchange, err := s.context.UnprotectRequest(request)
	require.NoError(t, err)
	path, err := plaintext.Options.Path()
	require.NoError(t, err)
	require.Equal(t, "/a", path)
	require.False(t, plaintext.Options.HasOption(message.QBlock2))
	s.acknowledge(request)
	s.write(s.protect(request.Token, exchange))
	require.NoError(t, <-results)
}

// writeInBlocks sends response, which is piggybacked, in outer blocks of 16 bytes.
func (s *outerBlockwiseServer) writeInBlocks(response message.Message) {
	s.t.Helper()
	blocks := slices.Collect(slices.Chunk(response.Payload, 16))
	require.Greater(s.t, len(blocks), 1)
	outer := slices.DeleteFunc(slices.Clone(response.Options), func(o message.Option) bool { return o.ID == message.Block2 })
	for num, block := range blocks {
		if num > 0 {
			response.MessageID = s.read().MessageID
		}
		response.Payload, response.Options = block, outer
		s.write(withOption(response, testBlockOption(s.t, message.Block2, blockwise.SZX16, int64(num), num+1 < len(blocks))))
	}
}

// The first response to a registration decides it, so DoObserve returns the error
// of a refused one.
func TestOSCOREOuterBlockwiseRefusedResponseEndsRegistration(t *testing.T) {
	for name, inner := range map[string][]message.Option{
		"without Observe": {firstInnerBlock(t)},
		"notification":    {firstInnerBlock(t), {ID: message.Observe}},
	} {
		t.Run(name, func(t *testing.T) {
			s, cc := newOuterBlockwiseServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			registered := make(chan error, 1)
			go func() {
				_, err := cc.Observe(ctx, "/", func(*pool.Message) { t.Error("unexpected notification") })
				registered <- err
			}()
			request, exchange := s.readRequest()
			s.acknowledge(request)
			refused := s.protect(request.Token, exchange, inner...)
			s.write(tampered(refused))
			s.write(refused)
			require.ErrorIs(t, <-registered, blockwise.ErrRequestEntityIncomplete)
		})
	}
}

// A refused notification changes nothing for an observation that is registered, nor
// for its deregistration, which only its own response ends.
func TestOSCOREOuterBlockwiseRefusedNotificationKeepsObservation(t *testing.T) {
	s, cc := newOuterBlockwiseServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	notifications := make(chan codes.Code, 4)
	registered := make(chan error, 1)
	var observation mux.Observation
	go func() {
		var err error
		observation, err = cc.Observe(ctx, "/", func(n *pool.Message) { notifications <- n.Code() })
		registered <- err
	}()
	registration, exchange := s.readRequest()
	s.acknowledge(registration)
	observe := message.Option{ID: message.Observe}
	s.write(s.protect(registration.Token, exchange, observe))
	require.NoError(t, <-registered)
	require.Equal(t, codes.Content, <-notifications)
	s.write(s.protect(registration.Token, exchange, observe, firstInnerBlock(t)))
	// A Reset would end the observation at the server. Block-wise matches only the
	// notification with Block2 to the registration.
	for _, outer := range []message.OptionID{message.Block2, message.Block1} {
		confirmable := s.protect(registration.Token, exchange, observe, firstInnerBlock(t))
		confirmable.Type = message.Confirmable
		confirmable.Options = confirmable.Options.Remove(message.Block2)
		confirmable = withOption(confirmable, testBlockOption(t, outer, blockwise.SZX1024, 0, false))
		for range 2 {
			s.write(confirmable)
			reply := s.read()
			require.Equal(t, message.Acknowledgement, reply.Type)
			require.Equal(t, codes.Empty, reply.Code)
			require.Equal(t, confirmable.MessageID, reply.MessageID)
		}
	}
	s.write(s.protect(registration.Token, exchange, observe))
	require.Equal(t, codes.Content, <-notifications)

	canceled := make(chan error, 1)
	go func() { canceled <- observation.Cancel(ctx) }()
	deregistration, cancelExchange := s.readRequest()
	s.acknowledge(deregistration)
	// A Reset tells that the client handled the refused notification.
	late := s.protect(registration.Token, exchange, observe, firstInnerBlock(t))
	late.Type = message.Confirmable
	s.write(late)
	require.Equal(t, message.Reset, s.read().Type)
	require.Empty(t, canceled)
	s.write(s.protect(deregistration.Token, cancelExchange, firstInnerBlock(t)))
	require.ErrorIs(t, <-canceled, blockwise.ErrRequestEntityIncomplete)
	require.Empty(t, notifications)
}

// The response to a deregistration is not taken for one to the registration, also
// when that was not answered yet.
func TestOSCOREOuterBlockwiseRefusedResponseEndsEarlyDeregistration(t *testing.T) {
	s, cc := newOuterBlockwiseServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	request, err := cc.NewGetRequest(ctx, "/")
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	request.SetType(message.NonConfirmable)
	request.SetObserve(0)
	require.NoError(t, cc.WriteMessage(request))
	s.readRequest()

	request.SetObserve(1)
	request.SetMessageID(cc.GetMessageID())
	result := make(chan error, 1)
	go func() {
		_, err := cc.Do(request)
		result <- err
	}()
	deregistration, exchange := s.readRequest()
	s.write(s.protect(deregistration.Token, exchange, firstInnerBlock(t)))
	require.ErrorIs(t, <-result, blockwise.ErrRequestEntityIncomplete)
}
