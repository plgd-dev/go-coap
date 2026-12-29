package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// outerObserveClient is a connection with OSCORE Outer Block-wise that sent a
// protected Observe registration, and its peer, which holds the context of the
// server.
type outerObserveClient struct {
	t         *testing.T
	cc        *Conn
	session   *recordingSession
	server    *oscore.Context
	processed chan struct{}
	messageID int32
	// confirmable makes the messages of the peer confirmable.
	confirmable bool
	// reported gets the errors of the connection, registered the result of
	// the registration, and bodies the notifications.
	reported   chan error
	registered chan error
	bodies     chan []byte
}

// observeWithOSCOREOuterBlockwise sends a registration that set changes, and
// that fails with the test unless a response completes it within 5 seconds.
func observeWithOSCOREOuterBlockwise(t *testing.T, set func(req *pool.Message)) *outerObserveClient {
	newContext := func(sender, recipient string) *oscore.Context {
		c, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("outer blockwise continuation"),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return c
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{newContext("client", "server")}})
	require.NoError(t, err)
	c := &outerObserveClient{
		t: t, session: newRecordingSession(), server: newContext("server", "client"),
		processed: make(chan struct{}, 8), messageID: 100,
		reported: make(chan error, 8), registered: make(chan error, 1), bodies: make(chan []byte, 2),
	}
	cfg := DefaultConfig
	cfg.Errors = func(err error) { c.reported <- err }
	cfg.OSCORE = processor
	cfg.OSCOREOuterBlockwise = true
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		c.processed <- struct{}{}
	}
	c.cc = NewConnWithOpts(c.session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		b := blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
		b.SetMaxReceiveResponseBodySize(1024)
		return b
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	request := c.cc.AcquireMessage(ctx)
	returned := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		_ = c.cc.Close()
		_ = c.session.Close()
		// The registration reads request until it returns.
		<-returned
		c.cc.ReleaseMessage(request)
	})
	request.SetType(message.NonConfirmable)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x48})
	request.SetObserve(0)
	set(request)
	go func() {
		defer close(returned)
		_, errO := c.cc.doObserve(request, func(n *pool.Message) {
			if body, errB := n.ReadBody(); errB == nil {
				c.bodies <- body
			}
		})
		c.registered <- errO
	}()
	return c
}

// unprotectWritten waits for the message that is the count-th one written, a
// request, and returns its token and its exchange.
func (c *outerObserveClient) unprotectWritten(count int) (message.Token, oscore.Exchange) {
	require.Eventually(c.t, func() bool { return c.session.writtenCount() == count }, time.Second, time.Millisecond)
	wire, err := udpPoolMessageToOSCOREMessage(c.session.lastWritten())
	require.NoError(c.t, err)
	_, exchange, err := c.server.UnprotectRequest(wire)
	require.NoError(c.t, err)
	return wire.Token, exchange
}

// receive gives the connection the message that set sets up.
func (c *outerObserveClient) receive(set func(resp *pool.Message)) {
	resp := pool.NewMessage(context.Background())
	set(resp)
	c.messageID++
	resp.SetMessageID(c.messageID)
	resp.SetType(message.NonConfirmable)
	if c.confirmable {
		resp.SetType(message.Confirmable)
	}
	datagram, err := resp.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(c.t, err)
	require.NoError(c.t, c.cc.Process(nil, datagram))
}

// handle is receive for a message that the handlers get, and waits for them.
func (c *outerObserveClient) handle(set func(resp *pool.Message)) {
	c.receive(set)
	select {
	case <-c.processed:
	case <-time.After(time.Second):
		require.FailNow(c.t, "received message was not processed")
	}
}

// respond sends the protected response with payload and options.
func (c *outerObserveClient) respond(token message.Token, exchange oscore.Exchange, payload []byte, options ...message.Option) {
	protected, err := c.server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Content, Token: token, Options: options, Payload: payload,
	}, exchange)
	require.NoError(c.t, err)
	c.handle(func(resp *pool.Message) { resp.SetMessage(protected) })
}

// respondBlock sends the protected block num of the two blocks of body.
func (c *outerObserveClient) respondBlock(token message.Token, exchange oscore.Exchange, body []byte, num int64, observe bool) {
	var options []message.Option
	if observe {
		options = append(options, message.Option{ID: message.Observe, Value: []byte{1}})
	}
	value, err := blockwise.EncodeBlockOption(blockwise.SZX64, num, num == 0)
	require.NoError(c.t, err)
	buf := make([]byte, 4)
	n, err := message.EncodeUint32(buf, value)
	require.NoError(c.t, err)
	options = append(options, message.Option{ID: message.Block2, Value: buf[:n]})
	c.respond(token, exchange, body[num*64:min(num*64+64, int64(len(body)))], options...)
}

// requireRegistered requires that the registration succeeds with body as its
// first notification.
func (c *outerObserveClient) requireRegistered(body []byte) {
	require.NoError(c.t, <-c.registered)
	select {
	case got := <-c.bodies:
		require.Equal(c.t, body, got)
	case <-time.After(time.Second):
		require.Fail(c.t, "the notification was not delivered")
	}
}

// With OSCORE Outer Block-wise, a plaintext response over the size limit to
// the request that fetches the rest of a protected notification does not end
// that request: the protected block still completes the registration.
func TestOSCOREOuterBlockwisePlaintextRefusalKeepsContinuation(t *testing.T) {
	for name, block := range map[string]message.OptionID{"Block2": message.Block2, "Block1": message.Block1} {
		t.Run(name, func(t *testing.T) {
			c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
			body := bytes.Repeat([]byte{0x5a}, 100)
			token, exchange := c.unprotectWritten(1)
			c.respondBlock(token, exchange, body, 0, true)
			next, nextExchange := c.unprotectWritten(2)
			require.NotEqual(t, token, next)
			c.handle(func(resp *pool.Message) {
				value, errB := blockwise.EncodeBlockOption(blockwise.SZX64, 0, false)
				require.NoError(t, errB)
				resp.SetCode(codes.Content)
				resp.SetToken(next)
				resp.SetOptionUint32(block, value)
				resp.SetOptionUint32(message.Size2, 4096)
				resp.SetBody(bytes.NewReader(make([]byte, 64)))
			})
			c.respondBlock(next, nextExchange, body, 1, false)
			c.requireRegistered(body)
		})
	}
}

// plaintext sends a response with code and token without OSCORE protection, as
// block num, with option block, of a body that has more blocks when more is set.
func (c *outerObserveClient) plaintext(code codes.Code, token message.Token, block message.OptionID, num int64, more bool) {
	c.handle(func(resp *pool.Message) {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX64, num, more)
		require.NoError(c.t, err)
		resp.SetCode(code)
		resp.SetToken(token)
		resp.SetOptionUint32(block, value)
		resp.SetBody(bytes.NewReader([]byte("plaintext")))
	})
}

// With OSCORE Outer Block-wise, a plaintext response that OSCORE refuses, also
// one within the size limit, does not end the request that fetches the rest of
// a protected notification: it is reported, a confirmable one is reset, and
// the protected block still completes the registration. An error that may come
// unprotected (RFC 8613 section 8.3), or that a proxy sent, ends that request,
// and the next notification completes the registration.
func TestOSCOREOuterBlockwisePlaintextReplyToContinuation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		code        codes.Code
		proxied     bool
		confirmable bool
		// ends tells that the reply ends the request.
		ends bool
	}{
		{name: "success", code: codes.Content},
		{name: "confirmable success", code: codes.Content, confirmable: true},
		{name: "error", code: codes.BadGateway},
		{name: "processing error", code: codes.Unauthorized, ends: true},
		{name: "proxied success", code: codes.Content, proxied: true},
		{name: "proxy error", code: codes.BadGateway, proxied: true, ends: true},
	} {
		// With a Block option, block-wise gets the reply before OSCORE does.
		for block, blockName := range map[message.OptionID]string{message.Block1: "Block1", message.Block2: "Block2"} {
			t.Run(tc.name+" with "+blockName, func(t *testing.T) {
				c := observeWithOSCOREOuterBlockwise(t, func(req *pool.Message) {
					if tc.proxied {
						require.NoError(t, req.SetOptionString(message.ProxyURI, "coap://example.com/obs"))
					}
				})
				body := bytes.Repeat([]byte{0x5a}, 100)
				token, exchange := c.unprotectWritten(1)
				c.respondBlock(token, exchange, body, 0, true)
				next, nextExchange := c.unprotectWritten(2)
				c.confirmable = tc.confirmable
				c.plaintext(tc.code, next, block, 0, false)
				if tc.ends {
					require.Empty(t, c.reported)
					c.respondBlock(next, nextExchange, body, 1, false)
					c.respond(token, exchange, []byte("next"), message.Option{ID: message.Observe, Value: []byte{2}})
					c.requireRegistered([]byte("next"))
					return
				}
				require.Len(t, c.reported, 1)
				require.ErrorIs(t, <-c.reported, oscore.ErrOSCORERequired)
				if tc.confirmable {
					require.Equal(t, 3, c.session.writtenCount())
					reset := c.session.lastWritten()
					require.Equal(t, message.Reset, reset.Type())
					require.Equal(t, c.messageID, reset.MessageID())
				} else {
					require.Equal(t, 2, c.session.writtenCount())
				}
				c.respondBlock(next, nextExchange, body, 1, false)
				c.requireRegistered(body)
			})
		}
	}
}

// With OSCORE Outer Block-wise, a protected response without Block2 to the
// request that fetches the rest of a protected notification ends that request
// only once OSCORE verified it.
func TestOSCOREOuterBlockwiseProtectedReplyToContinuation(t *testing.T) {
	setBlock1 := func(resp *pool.Message) {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX64, 0, false)
		require.NoError(t, err)
		resp.SetOptionUint32(message.Block1, value)
	}
	for _, verifies := range []bool{false, true} {
		t.Run(map[bool]string{false: "not verified", true: "verified"}[verifies], func(t *testing.T) {
			c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
			body := bytes.Repeat([]byte{0x5a}, 100)
			token, exchange := c.unprotectWritten(1)
			c.respondBlock(token, exchange, body, 0, true)
			next, nextExchange := c.unprotectWritten(2)
			if verifies {
				protected, err := c.server.ProtectResponseWithPartialIV(message.Message{
					Code: codes.Content, Token: next, Payload: []byte("short"),
				}, nextExchange)
				require.NoError(t, err)
				c.handle(func(resp *pool.Message) {
					resp.SetMessage(protected)
					setBlock1(resp)
				})
				c.requireRegistered([]byte("short"))
				require.Empty(t, c.reported)
				return
			}
			c.receive(func(resp *pool.Message) {
				resp.SetCode(codes.Content)
				resp.SetToken(next)
				resp.SetOptionBytes(message.OSCORE, []byte{0x01, 0x07})
				setBlock1(resp)
				resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
			})
			require.Len(t, c.reported, 1)
			c.respondBlock(next, nextExchange, body, 1, false)
			c.requireRegistered(body)
		})
	}
}

// With OSCORE Outer Block-wise, a plaintext block that OSCORE refuses does not
// end or start the transfer of a protected response, to a request sent with Do
// or to a registration that is answered without Observe: the protected blocks
// complete it.
func TestOSCOREOuterBlockwisePlaintextBlockKeepsTransfer(t *testing.T) {
	for _, before := range []bool{false, true} {
		when := map[bool]string{false: "during the transfer", true: "before the transfer"}[before]
		// interleave sends the two protected blocks, and the plaintext one
		// before the first or before the second.
		interleave := func(c *outerObserveClient, token message.Token, block func(num int64)) {
			if before {
				c.plaintext(codes.Content, token, message.Block2, 0, true)
			}
			block(0)
			if !before {
				c.plaintext(codes.Content, token, message.Block2, 1, false)
			}
			require.Len(c.t, c.reported, 1)
			require.ErrorIs(c.t, <-c.reported, oscore.ErrOSCORERequired)
			block(1)
		}
		body := bytes.Repeat([]byte{0x5a}, 80)
		t.Run("registration, "+when, func(t *testing.T) {
			c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
			token, exchange := c.unprotectWritten(1)
			interleave(c, token, func(num int64) {
				c.respondBlock(token, exchange, body, num, false)
				if num == 0 {
					// The request for the next block has the token too.
					_, exchange = c.unprotectWritten(2)
				}
			})
			c.requireRegistered(body)
		})
		t.Run("Do, "+when, func(t *testing.T) {
			c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
			token, exchange := c.unprotectWritten(1)
			c.respond(token, exchange, []byte("registered"), message.Option{ID: message.Observe, Value: []byte{1}})
			c.requireRegistered([]byte("registered"))
			done := make(chan []byte, 1)
			token, exchange = c.doInBackground(done)
			// The blocks of the protected response are verified only once
			// they are reassembled.
			protected, err := c.server.ProtectResponseWithPartialIV(message.Message{
				Code: codes.Content, Token: token, Payload: body,
			}, exchange)
			require.NoError(t, err)
			interleave(c, token, func(num int64) {
				c.handle(func(resp *pool.Message) {
					outer := protected
					outer.Payload = protected.Payload[num*64 : min(num*64+64, int64(len(protected.Payload)))]
					resp.SetMessage(outer)
					value, errB := blockwise.EncodeBlockOption(blockwise.SZX64, num, num == 0)
					require.NoError(t, errB)
					resp.SetOptionUint32(message.Block2, value)
				})
			})
			require.Equal(t, body, <-done)
		})
	}
}

// doInBackground sends a protected request with Do, whose response body, nil
// when it fails, goes to done, and returns its token and its exchange.
func (c *outerObserveClient) doInBackground(done chan<- []byte) (message.Token, oscore.Exchange) {
	written := c.session.writtenCount()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		request := c.cc.AcquireMessage(ctx)
		defer c.cc.ReleaseMessage(request)
		request.SetType(message.NonConfirmable)
		request.SetCode(codes.GET)
		request.SetToken(message.Token{0x49})
		resp, err := c.cc.Do(request)
		if err != nil {
			c.t.Logf("Do: %v", err)
			done <- nil
			return
		}
		defer c.cc.ReleaseMessage(resp)
		body, _ := resp.ReadBody()
		done <- body
	}()
	return c.unprotectWritten(written + 1)
}

// With OSCORE Outer Block-wise, a plaintext error that may come unprotected
// (RFC 8613 section 8.3) answers a request sent with Do, also in a block.
func TestOSCOREOuterBlockwisePlaintextProcessingErrorAnswersDo(t *testing.T) {
	c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
	token, exchange := c.unprotectWritten(1)
	c.respond(token, exchange, []byte("registered"), message.Option{ID: message.Observe, Value: []byte{1}})
	c.requireRegistered([]byte("registered"))
	done := make(chan []byte, 1)
	token, _ = c.doInBackground(done)
	c.plaintext(codes.Unauthorized, token, message.Block2, 0, false)
	require.Equal(t, []byte("plaintext"), <-done)
	require.Empty(t, c.reported)
}

// Only a protected response without Block2 to the request that fetches the
// rest of a notification is verified before block-wise gets it: the response
// to another request, which may acknowledge an upload with Block1, and a block
// that needs reassembly are not.
func TestOSCOREOuterBlockwiseWholeContinuationReply(t *testing.T) {
	c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
	token, exchange := c.unprotectWritten(1)
	c.respondBlock(token, exchange, bytes.Repeat([]byte{0x5a}, 100), 0, true)
	continuation, _ := c.unprotectWritten(2)
	done := make(chan []byte, 1)
	request, requestExchange := c.doInBackground(done)
	for _, tc := range []struct {
		name  string
		token message.Token
		block message.OptionID
		want  bool
	}{
		{name: "whole reply to the continuation", token: continuation, block: message.Block1, want: true},
		{name: "block for the continuation", token: continuation, block: message.Block2},
		{name: "response to another request", token: request, block: message.Block1},
		{name: "response to no request", token: message.Token{0x50}, block: message.Block1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := pool.NewMessage(t.Context())
			resp.SetCode(codes.Content)
			resp.SetToken(tc.token)
			resp.SetOptionBytes(message.OSCORE, []byte{0x01, 0x07})
			resp.SetOptionUint32(tc.block, 0)
			require.Equal(t, tc.want, c.cc.isWholeContinuationReply(resp))
		})
	}
	c.respond(request, requestExchange, []byte("done"))
	require.Equal(t, []byte("done"), <-done)
}
