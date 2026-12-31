package udp_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/plaintextresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

var oscoreTestBody = bytes.Repeat([]byte("genuine "), 320)

// oscoreTestSmallPath is the resource with a body of 8 bytes.
const oscoreTestSmallPath = "/small"

// oscoreTestHandlerFunc answers GET with a body of several blocks, or of one for
// /small, and POST with the body it got.
func oscoreTestHandlerFunc(t *testing.T, w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
	body, code := oscoreTestBody, codes.Content
	if r.Code() == codes.POST {
		got, err := r.ReadBody()
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		body, code = got, codes.Changed
	} else if path, err := r.Path(); err == nil && path == oscoreTestSmallPath {
		body = body[:8]
	}
	if err := w.SetResponse(code, message.AppOctets, bytes.NewReader(body)); err != nil {
		t.Errorf("set response: %v", err)
	}
}

func startOSCOREUDPServer(t *testing.T, opts ...server.Option) (*server.Server, string) {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(opts...)
	done := make(chan error, 1)
	go func() { done <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
		require.NoError(t, listener.Close())
	})
	return s, listener.LocalAddr().String()
}

func requireGenuineBody(t *testing.T, cc *client.Conn, resp *pool.Message, err error, want []byte) {
	t.Helper()
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, string(want), string(body))
	require.False(t, oscore.IsUnprotectedError(resp.Context()))
}

// expectPlaintextResponses is the option of a connection that expects a
// plaintext response with any token.
type expectPlaintextResponses struct{}

func (expectPlaintextResponses) UDPClientApply(cfg *client.Config) {
	cfg.AwaitsPlaintextResponse = func(message.Token) bool { return true }
}

// TestOSCOREUDPPlaintextResponseWithoutExchangeIsNotDelivered checks that a
// plaintext response that arrives after a response was verified, but before it
// is delivered or the next block is requested, answers no protected request.
func TestOSCOREUDPPlaintextResponseWithoutExchangeIsNotDelivered(t *testing.T) {
	block2 := message.Options{{ID: message.Block2, Value: nil}}
	firstBlock := message.Options{{ID: message.Block2, Value: []byte{0x0d}}}
	lastBlock := message.Options{{ID: message.Block2, Value: []byte{0x15}}}
	for _, mode := range []struct {
		name    string
		common  []udp.Option
		server  []server.Option
		plain   message.Options
		allow   bool
		replace bool
		// refused reports that every plaintext response is refused although
		// its token is expected.
		refused bool
	}{
		{name: "inner"},
		{name: "inner, plaintext requests allowed", allow: true},
		{name: "inner, response with Block2", plain: block2},
		{
			name:   "outer",
			common: []udp.Option{options.WithOSCOREOuterBlockwise()},
			server: []server.Option{options.WithOSCOREOuterBlockwise()},
		},
		{
			name:   "outer, response with Block2",
			common: []udp.Option{options.WithOSCOREOuterBlockwise()},
			server: []server.Option{options.WithOSCOREOuterBlockwise()},
			plain:  block2,
		},
		{
			name:   "outer, response with Block2, plaintext requests allowed",
			common: []udp.Option{options.WithOSCOREOuterBlockwise()},
			server: []server.Option{options.WithOSCOREOuterBlockwise()},
			plain:  block2,
			allow:  true,
		},
		{
			name:   "Q-Block",
			common: []udp.Option{options.WithQBlockwise(options.QBlockwiseOnly)},
			server: []server.Option{options.WithQBlockwise(options.QBlockwiseAuto)},
		},
		// Every token is that of a request sent without protection too.
		{name: "inner, response expected", common: []udp.Option{expectPlaintextResponses{}}},
		{name: "inner, response with Block2 expected", common: []udp.Option{expectPlaintextResponses{}}, plain: block2},
		{name: "inner, first block expected", common: []udp.Option{expectPlaintextResponses{}}, plain: firstBlock, refused: true},
		{name: "inner, last block expected", common: []udp.Option{expectPlaintextResponses{}}, plain: lastBlock, refused: true},
		{
			name:    "outer, first block expected",
			common:  []udp.Option{options.WithOSCOREOuterBlockwise(), expectPlaintextResponses{}},
			server:  []server.Option{options.WithOSCOREOuterBlockwise()},
			plain:   firstBlock,
			refused: true,
		},
		// The processor of received messages replaces their context.
		{name: "inner, context replaced", replace: true},
		{name: "inner, context replaced, plaintext requests allowed", replace: true, allow: true},
		{
			name:    "outer, context replaced",
			common:  []udp.Option{options.WithOSCOREOuterBlockwise()},
			server:  []server.Option{options.WithOSCOREOuterBlockwise()},
			replace: true,
		},
		{
			name:    "outer, context replaced, plaintext requests allowed",
			common:  []udp.Option{options.WithOSCOREOuterBlockwise()},
			server:  []server.Option{options.WithOSCOREOuterBlockwise()},
			replace: true,
			allow:   true,
		},
		{
			name:    "Q-Block, context replaced, plaintext requests allowed",
			common:  []udp.Option{options.WithQBlockwise(options.QBlockwiseOnly)},
			server:  []server.Option{options.WithQBlockwise(options.QBlockwiseAuto)},
			replace: true,
			allow:   true,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			var notify sync.Once
			notified := make(chan *client.Conn, 1)
			observed := make(chan message.Token, 1)
			// With Outer Block-wise, only a request sent in blocks gets a
			// response of several blocks, and a notification of several
			// blocks is not reassembled. With it or Q-Block, a deregistration
			// gets no response of several blocks either.
			outer := strings.HasPrefix(mode.name, "outer")
			notification := oscoreTestBody
			if outer {
				notification = oscoreTestBody[:8]
			}
			_, addr := startOSCOREUDPServer(t, append(mode.server,
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if observe, err := r.Observe(); err == nil && observe == 0 {
						notify.Do(func() {
							observed <- append(message.Token(nil), r.Token()...)
							notified <- w.Conn()
						})
						if err = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(oscoreTestBody[:8]),
							message.Option{ID: message.Observe, Value: []byte{1}}); err != nil {
							t.Errorf("set response: %v", err)
						}
						return
					} else if err == nil && !strings.HasPrefix(mode.name, "inner") {
						r.MustSetPath(oscoreTestSmallPath)
					}
					oscoreTestHandlerFunc(t, w, r)
				}),
			)...)
			injector := &plaintextresponse.Injector{Options: mode.plain, ReplaceContext: mode.replace}
			cc, err := udp.Dial(addr, append(mode.common,
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", mode.allow)),
				options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
				options.WithErrors(injector.Errors),
				options.WithProcessReceivedMessageFunc(injector.Process),
			)...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			t.Run("GET of one block", func(t *testing.T) {
				resp, getErr := cc.Get(ctx, oscoreTestSmallPath)
				requireGenuineBody(t, cc, resp, getErr, oscoreTestBody[:8])
			})
			if !outer {
				t.Run("GET with Block2", func(t *testing.T) {
					resp, getErr := cc.Get(ctx, "/large")
					requireGenuineBody(t, cc, resp, getErr, oscoreTestBody)
				})
			}
			t.Run("POST with Block1 and Block2", func(t *testing.T) {
				resp, postErr := cc.Post(ctx, "/large", message.AppOctets, bytes.NewReader(oscoreTestBody))
				requireGenuineBody(t, cc, resp, postErr, oscoreTestBody)
			})
			t.Run("notifications", func(t *testing.T) {
				bodies := make(chan string, 16)
				obs, obsErr := cc.Observe(ctx, "/observed", func(n *pool.Message) {
					body, readErr := n.ReadBody()
					if readErr != nil {
						t.Errorf("read notification: %v", readErr)
					}
					bodies <- string(body)
				})
				require.NoError(t, obsErr)
				require.Equal(t, string(oscoreTestBody[:8]), <-bodies)
				serverConn, token := <-notified, <-observed
				for sequence := uint32(2); sequence < 5; sequence++ {
					n := serverConn.AcquireMessage(ctx)
					n.SetCode(codes.Content)
					n.SetToken(token)
					n.SetObserve(sequence)
					n.SetContentFormat(message.AppOctets)
					require.NoError(t, n.AddETag([]byte{byte(sequence)}))
					n.SetBody(bytes.NewReader(notification))
					require.NoError(t, serverConn.WriteMessage(n))
					select {
					case body := <-bodies:
						require.Equal(t, string(notification), body)
					case <-ctx.Done():
						require.Fail(t, "no notification")
					}
				}
				require.NoError(t, obs.Cancel(ctx))
			})
			require.Positive(t, injector.Sent())
			if mode.refused || !mode.allow && !slices.Contains(mode.common, udp.Option(expectPlaintextResponses{})) {
				require.Equal(t, injector.Sent(), injector.Refused())
			}
		})
	}
}

// TestOSCOREUDPOuterBlockwisePlaintextBlockBeforeVerifiedResponse checks that a
// plaintext block that Outer Block-wise received while the request waited for
// its response does not answer it once the response was verified.
func TestOSCOREUDPOuterBlockwisePlaintextBlockBeforeVerifiedResponse(t *testing.T) {
	var cc *client.Conn
	injector := &plaintextresponse.Injector{Options: message.Options{{ID: message.Block2, Value: nil}}}
	_, addr := startOSCOREUDPServer(t,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			datagram, err := injector.Datagram(r.Token(), 1)
			if err == nil {
				err = cc.Process(nil, datagram)
			}
			if err != nil {
				t.Errorf("plaintext response: %v", err)
			}
			oscoreTestHandlerFunc(t, w, r)
		}),
	)
	verified := make(chan struct{})
	var once sync.Once
	var err error
	cc, err = udp.Dial(addr,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(injector.Errors),
		options.WithRequestMonitor(func(_ *client.Conn, r *pool.Message) (bool, error) {
			// OSCORE has processed r.
			if codes.IsResponseClassCode(r.Code()) && !r.HasOption(message.Block2) {
				once.Do(func() { close(verified) })
			}
			return false, nil
		}),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, conn *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			if codes.IsResponseClassCode(req.Code()) && req.HasOption(message.Block2) {
				select {
				case <-verified:
				case <-time.After(5 * time.Second):
				}
			}
			conn.ProcessReceivedMessageWithHandler(req, handler)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, oscoreTestSmallPath)
	requireGenuineBody(t, cc, resp, err, oscoreTestBody[:8])
	require.Eventually(t, func() bool { return injector.Refused() == 1 }, 5*time.Second, time.Millisecond)
}

// TestOSCOREServerDiscoversWithoutProtection checks that a server with OSCORE
// gets the plaintext responses to its discovery, also in Outer Block-wise
// mode, and refuses others. It also refuses a block of a larger response: it
// neither passes it on as a whole one nor asks for the rest.
func TestOSCOREServerDiscoversWithoutProtection(t *testing.T) {
	for _, outer := range []bool{false, true} {
		for _, large := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer=%v, Block2=%v", outer, large), func(t *testing.T) {
				var refused atomic.Int32
				opts := []server.Option{
					options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
					options.WithErrors(func(error) { refused.Add(1) }),
				}
				if outer {
					opts = append(opts, options.WithOSCOREOuterBlockwise())
				}
				s, _ := startOSCOREUDPServer(t, opts...)
				peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				require.NoError(t, err)
				defer func() { require.NoError(t, peer.Close()) }()
				require.NoError(t, peer.SetDeadline(time.Now().Add(10*time.Second)))

				injector := &plaintextresponse.Injector{}
				if large {
					// The only block of the response.
					injector.Options = message.Options{{ID: message.Block2, Value: nil}}
				}
				token := message.Token{1, 2, 3, 4, 5, 6, 7, 8}
				peerDone := make(chan error, 1)
				go func() {
					buffer := make([]byte, 1500)
					_, addr, readErr := peer.ReadFromUDP(buffer)
					if readErr != nil {
						peerDone <- readErr
						return
					}
					first := &plaintextresponse.Injector{Options: message.Options{{ID: message.Block2, Value: []byte{0x0d}}}}
					for mid, tok := range []message.Token{token, token, {9, 9}, token} {
						sender := injector
						if mid == 0 {
							sender = first
						}
						datagram, encodeErr := sender.Datagram(tok, int32(mid)+1)
						if encodeErr == nil {
							_, encodeErr = peer.WriteToUDP(datagram, addr)
						}
						if encodeErr != nil {
							peerDone <- encodeErr
							return
						}
					}
					peerDone <- nil
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				req := pool.NewMessage(ctx)
				require.NoError(t, req.SetupGet("/oic/res", token))
				req.SetType(message.NonConfirmable)
				req.SetMessageID(message.GetMID())
				var got atomic.Int32
				err = s.DiscoveryRequest(req, peer.LocalAddr().String(), func(_ *client.Conn, resp *pool.Message) {
					body, readErr := resp.ReadBody()
					if readErr != nil || string(body) != plaintextresponse.Payload || !bytes.Equal(resp.Token(), token) {
						t.Errorf("discovery response %q with token %v: %v", body, resp.Token(), readErr)
					}
					if got.Add(1) == 2 {
						cancel()
					}
				})
				require.NoError(t, err)
				require.NoError(t, <-peerDone)
				require.Equal(t, int32(2), got.Load())
				require.Equal(t, int32(2), refused.Load())
				require.NoError(t, peer.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
				_, _, err = peer.ReadFromUDP(make([]byte, 1500))
				require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the server sent only the discovery")
			})
		}
	}
}

// TestOSCOREServerAcknowledgesRepeatedDiscoveryResponse checks that a device
// whose Confirmable discovery response was accepted gets the Empty ACK again when
// it repeats the response after the discovery ended.
func TestOSCOREServerAcknowledgesRepeatedDiscoveryResponse(t *testing.T) {
	for _, outer := range []bool{false, true} {
		t.Run(fmt.Sprintf("outer=%v", outer), func(t *testing.T) {
			var reported atomic.Int32
			opts := []server.Option{
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithErrors(func(error) { reported.Add(1) }),
			}
			if outer {
				opts = append(opts, options.WithOSCOREOuterBlockwise())
			}
			s, _ := startOSCOREUDPServer(t, opts...)
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer func() { require.NoError(t, peer.Close()) }()
			require.NoError(t, peer.SetDeadline(time.Now().Add(10*time.Second)))

			// 2.05 Confirmable with the Message ID 0x1234, and its Empty ACK.
			token := message.Token{1, 2, 3, 4, 5, 6, 7, 8}
			response := append([]byte{0x48, byte(codes.Content), 0x12, 0x34}, token...)
			ack := []byte{0x60, 0, 0x12, 0x34}
			// exchange sends the response and returns the reply.
			exchange := func(addr *net.UDPAddr) ([]byte, error) {
				if _, writeErr := peer.WriteToUDP(response, addr); writeErr != nil {
					return nil, writeErr
				}
				buffer := make([]byte, 1500)
				n, _, readErr := peer.ReadFromUDP(buffer)
				return buffer[:n], readErr
			}
			type result struct {
				addr  *net.UDPAddr
				reply []byte
				err   error
			}
			first := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			go func() {
				_, addr, readErr := peer.ReadFromUDP(make([]byte, 1500))
				if readErr != nil {
					first <- result{err: readErr}
					return
				}
				reply, exchangeErr := exchange(addr)
				first <- result{addr: addr, reply: reply, err: exchangeErr}
				cancel()
			}()
			req := pool.NewMessage(ctx)
			require.NoError(t, req.SetupGet("/oic/res", token))
			req.SetType(message.NonConfirmable)
			req.SetMessageID(message.GetMID())
			var got atomic.Int32
			require.NoError(t, s.DiscoveryRequest(req, peer.LocalAddr().String(), func(*client.Conn, *pool.Message) { got.Add(1) }))
			accepted := <-first
			require.NoError(t, accepted.err)
			require.Equal(t, ack, accepted.reply)

			reply, err := exchange(accepted.addr)
			require.NoError(t, err)
			require.Equal(t, ack, reply)
			require.Equal(t, int32(1), got.Load())
			require.Zero(t, reported.Load())
		})
	}
}

// TestOSCOREUDPUnprotectedErrorIsMarkedWithReplacedContext checks that a request
// tells an unprotected error response from a protected one also when the
// processor of received messages replaces their context.
func TestOSCOREUDPUnprotectedErrorIsMarkedWithReplacedContext(t *testing.T) {
	for _, outer := range []bool{false, true} {
		t.Run(fmt.Sprintf("outer=%v", outer), func(t *testing.T) {
			_, addr := startOSCOREUDPServer(t,
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "other", false)),
				options.WithOSCOREErrorResponses(),
			)
			opts := []udp.Option{
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
				options.WithProcessReceivedMessageFunc(func(req *pool.Message, conn *client.Conn, handler config.HandlerFunc[*client.Conn]) {
					req.SetContext(conn.Context())
					conn.ProcessReceivedMessageWithHandler(req, handler)
				}),
			}
			if outer {
				opts = append(opts, options.WithOSCOREOuterBlockwise())
			}
			cc, err := udp.Dial(addr, opts...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/a")
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			require.Equal(t, codes.Unauthorized, resp.Code())
			require.True(t, oscore.IsUnprotectedError(resp.Context()))
		})
	}
}

// A Q-Block transfer takes a response with an outer Block option without
// reassembling it, so it must verify a response that only claims to be
// protected. The genuine response that follows still answers the request.
func TestOSCOREUDPQBlockRefusesUnverifiedOuterBlock(t *testing.T) {
	for _, block := range []message.OptionID{message.Block1, message.Block2} {
		for _, size := range []int{8, len(oscoreTestBody)} {
			t.Run(fmt.Sprintf("%v/%d", block, size), func(t *testing.T) {
				_, address := startOSCOREUDPServer(t,
					options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
					options.WithQBlockwise(options.QBlockwiseOnly),
					options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
						oscoreTestHandlerFunc(t, w, r)
					}))
				relay := startForgingRelay(t, address, message.Options{{ID: message.OSCORE}, {ID: block}})
				refused := make(chan struct{}, 64)
				cc, err := udp.Dial(relay,
					options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
					options.WithOSCOREOuterBlockwise(), options.WithQBlockwise(options.QBlockwiseOnly),
					options.WithErrors(func(err error) {
						if strings.Contains(err.Error(), "cannot unprotect") {
							select {
							case refused <- struct{}{}:
							default:
							}
						}
					}))
				require.NoError(t, err)
				defer func() { require.NoError(t, cc.Close()) }()
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				body := oscoreTestBody[:size]
				resp, err := cc.Post(ctx, "/", message.AppOctets, bytes.NewReader(body))
				requireGenuineBody(t, cc, resp, err, body)
				// The error is reported on another goroutine.
				select {
				case <-refused:
				case <-ctx.Done():
					require.Fail(t, "no forged response was refused")
				}
			})
		}
	}
}

// startForgingRelay relays between one client and the server at address. Before
// it forwards a request, it answers it with a 2.04 with options, without a key.
func startForgingRelay(t *testing.T, address string, options message.Options) string {
	t.Helper()
	return startRelay(t, address, func(request message.Message) *message.Message {
		return &message.Message{
			Type: message.NonConfirmable, Code: codes.Changed, MessageID: request.MessageID ^ 0x5555,
			Token: request.Token, Options: options, Payload: []byte("forged"),
		}
	}, func(message.Message) message.Options { return nil })
}

// startRelay relays between one client and the server at address. Before it
// forwards a request, it answers it with the message that forge returns, if any.
// It adds the options that extra returns to a response.
func startRelay(
	t *testing.T, address string, forge func(message.Message) *message.Message, extra func(message.Message) message.Options,
) string {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	serverAddr, err := net.ResolveUDPAddr("udp4", address)
	require.NoError(t, err)
	back, err := net.DialUDP("udp4", nil, serverAddr)
	require.NoError(t, err)
	var peer atomic.Pointer[net.UDPAddr]
	var wg sync.WaitGroup
	decode := func(datagram []byte) (message.Message, bool) {
		msg := message.Message{Options: make(message.Options, 0, 16)}
		_, errD := coder.DefaultCoder.Decode(datagram, &msg)
		return msg, errD == nil
	}
	send := func(msg message.Message, to *net.UDPAddr) {
		out := make([]byte, 4*1024)
		size, errE := coder.DefaultCoder.Encode(msg, out)
		if errE != nil {
			t.Errorf("encode: %v", errE)
			return
		}
		_, _ = front.WriteToUDP(out[:size], to)
	}
	wg.Go(func() {
		buf := make([]byte, 64*1024)
		for {
			n, from, errR := front.ReadFromUDP(buf)
			if errR != nil {
				return
			}
			peer.Store(from)
			if request, ok := decode(buf[:n]); ok && codes.IsRequestClassCode(request.Code) {
				if forged := forge(request); forged != nil {
					send(*forged, from)
				}
			}
			_, _ = back.Write(buf[:n])
		}
	})
	wg.Go(func() {
		buf := make([]byte, 64*1024)
		for {
			n, errR := back.Read(buf)
			if errR != nil {
				return
			}
			if response, ok := decode(buf[:n]); ok && codes.IsResponseClassCode(response.Code) {
				if added := extra(response); len(added) > 0 {
					response.Options = append(response.Options, added...)
					slices.SortStableFunc(response.Options, func(a, b message.Option) int { return int(a.ID) - int(b.ID) })
					send(response, peer.Load())
					continue
				}
			}
			_, _ = front.WriteToUDP(buf[:n], peer.Load())
		}
	})
	t.Cleanup(func() {
		require.NoError(t, front.Close())
		require.NoError(t, back.Close())
		wg.Wait()
	})
	return front.LocalAddr().String()
}

// startQBlockObserveServer starts a server that accepts observations. The
// function that it sends on the channel notifies the observer with a body in
// several Q-Block2 blocks.
func startQBlockObserveServer(t *testing.T, mode options.QBlockwiseMode) (string, <-chan func()) {
	t.Helper()
	notify := make(chan func(), 1)
	_, address := startOSCOREUDPServer(t,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithQBlockwise(mode),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			observe, err := r.Observe()
			oscoreTestHandlerFunc(t, w, r)
			if err != nil || observe != 0 {
				return
			}
			w.Message().SetObserve(1)
			cc, token, ctx := w.Conn(), slices.Clone(r.Token()), context.WithoutCancel(r.Context())
			notify <- func() {
				n := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(n)
				n.SetCode(codes.Content)
				n.SetToken(token)
				n.SetObserve(2)
				n.SetContentFormat(message.AppOctets)
				n.SetBody(bytes.NewReader(oscoreTestBody))
				if errW := cc.WriteMessage(n); errW != nil {
					t.Errorf("notify: %v", errW)
				}
			}
		}))
	return address, notify
}

// observeBodies observes path. It sends the bodies of the notifications on the
// channel.
func observeBodies(ctx context.Context, t *testing.T, cc *client.Conn, path string) <-chan string {
	t.Helper()
	bodies := make(chan string, 16)
	_, err := cc.Observe(ctx, path, func(n *pool.Message) {
		body, errR := n.ReadBody()
		if errR != nil {
			t.Errorf("read notification: %v", errR)
		}
		bodies <- string(body)
	})
	require.NoError(t, err)
	return bodies
}

func requireNextBody(ctx context.Context, t *testing.T, bodies <-chan string, want []byte) {
	t.Helper()
	select {
	case body := <-bodies:
		require.Equal(t, string(want), body)
	case <-ctx.Done():
		require.Fail(t, "the notification did not arrive")
	}
}

// Anyone on the path can add an outer Block option to a block of a protected
// notification. The block still belongs to its Q-Block2 body, and is not the
// whole one.
func TestOSCOREUDPQBlockNotificationWithAddedOuterBlock(t *testing.T) {
	for _, block := range []message.OptionID{message.Block1, message.Block2} {
		for _, path := range []string{"/", oscoreTestSmallPath} {
			t.Run(fmt.Sprintf("%v%v", block, path), func(t *testing.T) {
				address, notify := startQBlockObserveServer(t, options.QBlockwiseOnly)
				relay := startRelay(t, address, func(message.Message) *message.Message { return nil },
					func(message.Message) message.Options { return message.Options{{ID: block}} })
				cc, err := udp.Dial(relay, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
					options.WithOSCOREOuterBlockwise(), options.WithQBlockwise(options.QBlockwiseOnly))
				require.NoError(t, err)
				defer func() { require.NoError(t, cc.Close()) }()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				bodies := observeBodies(ctx, t, cc, path)
				first := oscoreTestBody
				if path == oscoreTestSmallPath {
					first = first[:8]
				}
				requireNextBody(ctx, t, bodies, first)
				(<-notify)()
				requireNextBody(ctx, t, bodies, oscoreTestBody)
			})
		}
	}
}

// The inner blocks of a protected Q-Block transfer are verified on receipt, also
// by a client with Outer Block-wise, so its transfers and notifications go on.
func TestOSCOREUDPQBlockWithOuterBlockwise(t *testing.T) {
	for _, mode := range []options.QBlockwiseMode{options.QBlockwiseAuto, options.QBlockwiseOnly} {
		t.Run(fmt.Sprintf("mode=%v", mode), func(t *testing.T) {
			address, notify := startQBlockObserveServer(t, mode)
			cc, err := udp.Dial(address, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
				options.WithOSCOREOuterBlockwise(), options.WithQBlockwise(mode))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			resp, err := cc.Post(ctx, "/", message.AppOctets, bytes.NewReader(oscoreTestBody))
			requireGenuineBody(t, cc, resp, err, oscoreTestBody)
			resp, err = cc.Get(ctx, "/")
			requireGenuineBody(t, cc, resp, err, oscoreTestBody)

			bodies := observeBodies(ctx, t, cc, oscoreTestSmallPath)
			requireNextBody(ctx, t, bodies, oscoreTestBody[:8])
			(<-notify)()
			requireNextBody(ctx, t, bodies, oscoreTestBody)
		})
	}
}
