package client

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/responseprotection"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// mixedServer is a connection of a server that accepts plaintext and protected
// requests. Its handler answers a request with its path, "empty" with an Empty
// ACK and "obs" with an Observe registration.
type mixedServer struct {
	t       *testing.T
	cc      *Conn
	session *recordingSession
	client  *oscore.Context
	calls   *atomic.Int32
	// blocked, when a request for "wait" is handled, is received from.
	blocked chan struct{}
}

func newMixedServer(t *testing.T, set func(cfg *Config), opts ...Option) *mixedServer {
	newContext := func(sender, recipient string) *oscore.Context {
		c, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("plaintext and protected requests"),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return c
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{newContext("server", "client")},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	s := &mixedServer{
		t: t, session: newRecordingSession(), client: newContext("client", "server"),
		calls: atomic.NewInt32(0), blocked: make(chan struct{}),
	}
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { t.Logf("reported: %v", err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		s.calls.Add(1)
		path, errP := r.Path()
		if errP != nil || path == "/empty" {
			return
		}
		if path == "/wait" {
			<-s.blocked
		}
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		w.Message().SetBody(strings.NewReader(path))
		if path == "/obs" {
			w.Message().SetObserve(2)
		}
	}
	set(&cfg)
	s.cc = NewConnWithOpts(s.session, &cfg, opts...)
	t.Cleanup(func() {
		_ = s.cc.Close()
		_ = s.session.Close()
	})
	return s
}

func (s *mixedServer) request(typ message.Type, mid int32, token message.Token, path string) message.Message {
	msg := message.Message{Code: codes.GET, Type: typ, MessageID: mid, Token: token}
	if path == "obs" {
		msg.Options = append(msg.Options, message.Option{ID: message.Observe, Value: []byte{}})
	}
	msg.Options = append(msg.Options, message.Option{ID: message.URIPath, Value: []byte(path)})
	return msg
}

func (s *mixedServer) protect(msg message.Message) (message.Message, oscore.Exchange) {
	s.t.Helper()
	protected, exchange, err := s.client.ProtectRequest(msg)
	require.NoError(s.t, err)
	return protected, exchange
}

func (s *mixedServer) datagram(msg message.Message) []byte {
	s.t.Helper()
	req := pool.NewMessage(context.Background())
	req.SetMessage(msg)
	datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(s.t, err)
	return datagram
}

func (s *mixedServer) receive(msg message.Message) {
	s.t.Helper()
	require.NoError(s.t, s.cc.Process(nil, s.datagram(msg)))
}

// reply waits for the message that is the count-th one written.
func (s *mixedServer) reply(count int) message.Message {
	s.t.Helper()
	require.Eventually(s.t, func() bool { return s.session.writtenCount() >= count }, 5*time.Second, time.Millisecond)
	require.Equal(s.t, count, s.session.writtenCount())
	msg, err := udpPoolMessageToOSCOREMessage(s.session.writtenAt(count - 1))
	require.NoError(s.t, err)
	return msg
}

// requireNoReply requires that nothing follows the count messages written.
func (s *mixedServer) requireNoReply(count int) {
	s.t.Helper()
	require.Never(s.t, func() bool { return s.session.writtenCount() > count }, 50*time.Millisecond, 5*time.Millisecond)
}

// requirePlaintext requires that got is the plaintext answer body to req.
func (s *mixedServer) requirePlaintext(req, got message.Message, body string) {
	s.t.Helper()
	require.False(s.t, got.Options.HasOption(message.OSCORE))
	require.Equal(s.t, body, string(got.Payload))
	require.Equal(s.t, req.Token, got.Token)
	s.requireAnswers(req, got)
}

// requireProtected requires that got is the protected answer body to req.
func (s *mixedServer) requireProtected(req message.Message, exchange oscore.Exchange, got message.Message, body string) {
	s.t.Helper()
	plaintext, err := s.client.UnprotectResponse(got, exchange)
	require.NoError(s.t, err)
	require.Equal(s.t, body, string(plaintext.Payload))
	s.requireAnswers(req, got)
}

func (s *mixedServer) requireAnswers(req, got message.Message) {
	s.t.Helper()
	if req.Type == message.Confirmable {
		require.Equal(s.t, message.Acknowledgement, got.Type)
		require.Equal(s.t, req.MessageID, got.MessageID)
		return
	}
	require.Equal(s.t, message.NonConfirmable, got.Type)
}

// OSCORE does not protect the message ID, so a plaintext request and a
// protected one may have the same. Neither is a duplicate of the other: both
// are handled, and each one's own duplicates get its own response again.
func TestOSCORERequestIsNoDuplicateOfPlaintextRequest(t *testing.T) {
	const mid = 1234
	for name, newOptions := range map[string]func() []Option{
		"default cache": func() []Option { return nil },
		"custom cache": func() []Option {
			return []Option{WithResponseMessageCache(customCache{newMessageCache()})}
		},
	} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			for _, protectedFirst := range []bool{false, true} {
				order := map[bool]string{false: "plaintext first", true: "protected first"}[protectedFirst]
				t.Run(name+" "+typ.String()+" "+order, func(t *testing.T) {
					s := newMixedServer(t, func(*Config) {}, newOptions()...)
					plaintext := s.request(typ, mid, message.Token{0x01}, "public")
					protected, exchange := s.protect(s.request(typ, mid, message.Token{0x02}, "private"))

					var toPlaintext, toProtected message.Message
					if protectedFirst {
						s.receive(protected)
						toProtected = s.reply(1)
						s.receive(plaintext)
						toPlaintext = s.reply(2)
					} else {
						s.receive(plaintext)
						toPlaintext = s.reply(1)
						s.receive(protected)
						toProtected = s.reply(2)
					}
					s.requirePlaintext(plaintext, toPlaintext, "/public")
					s.requireProtected(protected, exchange, toProtected, "/private")
					require.Equal(t, int32(2), s.calls.Load())

					s.receive(plaintext)
					require.Equal(t, toPlaintext, s.reply(3))
					s.receive(protected)
					again := s.reply(4)
					// It is not verified again, so the client may drop it.
					require.Equal(t, toProtected.Payload, again.Payload)
					require.True(t, again.Options.HasOption(message.OSCORE))
					require.Equal(t, toProtected.MessageID, again.MessageID)
					s.requireAnswers(protected, again)
					require.Equal(t, int32(2), s.calls.Load(), "a duplicate was handled again")
				})
			}
		}
	}
}

// customCache hides that the cache is the default one.
type customCache struct{ MessageCache }

// A protected request is handled also while a plaintext request with its
// message ID is, and once the response to that one was evicted.
func TestOSCORERequestWithMessageIDOfRememberedPlaintextRequest(t *testing.T) {
	const mid = 1234
	t.Run("in progress", func(t *testing.T) {
		s := newMixedServer(t, func(cfg *Config) {
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
				go cc.ProcessReceivedMessageWithHandler(req, handler)
			}
		})
		// It takes the pending record and the lock of the message ID.
		duplicate, err := s.cc.addPendingMessage(mid, 1<<40, 0, time.Now())
		require.NoError(t, err)
		require.False(t, duplicate)
		plaintext := pool.NewMessage(context.Background())
		plaintext.SetMessage(s.request(message.Confirmable, mid, message.Token{0x01}, "wait"))
		s.cc.ProcessReceivedMessage(plaintext)
		require.Eventually(t, func() bool { return s.calls.Load() == 1 }, 5*time.Second, time.Millisecond)

		protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
		s.receive(protected)
		s.requireProtected(protected, exchange, s.reply(1), "/private")
		close(s.blocked)
		require.Equal(t, "/wait", string(s.reply(2).Payload))
	})
	for _, path := range []string{"public", "empty"} {
		t.Run(path+" evicted", func(t *testing.T) {
			s := newMixedServer(t, func(cfg *Config) { cfg.ResponseMessageCacheMaxEntries = 1 })
			s.receive(s.request(message.Confirmable, mid, message.Token{0x01}, path))
			s.reply(1)
			s.receive(s.request(message.Confirmable, mid+1, message.Token{0x03}, "public"))
			s.reply(2)
			require.NotEqual(t, responseUnknown, s.cc.responseStateOf(mid, time.Now()))
			protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			s.receive(protected)
			s.requireProtected(protected, exchange, s.reply(3), "/private")
		})
	}
}

// A verified request is a new one also when an earlier verified request with its
// message ID is still being handled or has left its response in the cache.
func TestOSCORERequestWithMessageIDOfEarlierProtectedRequest(t *testing.T) {
	const mid = 1234
	for name, remember := range map[string]func(*Conn) error{
		"in progress": func(cc *Conn) error {
			_, err := cc.addPendingMessage(verifiedMessageID(mid), 1<<40, 0, time.Now())
			return err
		},
		"in cache": func(cc *Conn) error {
			resp := pool.NewMessage(context.Background())
			resp.SetMessage(message.Message{Code: codes.Content, Type: message.Acknowledgement, MessageID: mid})
			return cc.addResponseToCache(verifiedMessageID(mid), resp)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMixedServer(t, func(*Config) {})
			require.NoError(t, remember(s.cc))
			protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			s.receive(protected)
			response := s.reply(1)
			s.requireProtected(protected, exchange, response, "/private")
			s.receive(protected)
			require.Equal(t, response.Payload, s.reply(2).Payload)
			require.Equal(t, int32(1), s.calls.Load())
		})
	}
}

// The response to an earlier verified request that is ready only after that to
// a later one with its message ID does not take the place of the latter.
func TestOSCOREResponseOfEarlierRequestIsNotCachedForLaterOne(t *testing.T) {
	for name, newOptions := range map[string]func() []Option{
		"that compares the order": func() []Option { return nil },
		"of the application":      func() []Option { return []Option{WithResponseMessageCache(newMapResponseCache())} },
	} {
		t.Run(name, func(t *testing.T) {
			testOSCOREResponseOfEarlierRequestIsNotCachedForLaterOne(t, newMixedServer(t, func(*Config) {}, newOptions()...))
		})
	}
}

func testOSCOREResponseOfEarlierRequestIsNotCachedForLaterOne(t *testing.T, s *mixedServer) {
	t.Helper()
	const mid = 1234
	store := func(arrival uint64, body string) {
		resp := pool.NewMessage(context.Background())
		resp.SetMessage(message.Message{Code: codes.Content, Type: message.Acknowledgement, MessageID: mid, Payload: []byte(body)})
		ctx := context.WithValue(context.Background(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{arrival: arrival})
		require.NoError(t, s.cc.addVerifiedResponseToCache(ctx, mid, resp))
	}
	cached := func() string {
		resp := pool.NewMessage(context.Background())
		ok, err := s.cc.getResponseFromCache(verifiedMessageID(mid), resp)
		require.NoError(t, err)
		require.True(t, ok)
		body, err := resp.ReadBody()
		require.NoError(t, err)
		return string(body)
	}
	receive := func(arrival uint64) *udpOSCOREMessage {
		s.cc.oscoreMu.Lock()
		defer s.cc.oscoreMu.Unlock()
		request := &udpOSCOREMessage{mid: mid, arrival: arrival}
		s.cc.oscoreRequests.add(request)
		s.cc.oscoreRequests.keep(request, time.Now())
		return request
	}
	second := receive(2)
	store(1, "first")
	require.False(t, second.replied)
	store(2, "second")
	require.True(t, second.replied)
	store(1, "first")
	require.Equal(t, "second", cached())
	store(3, "third")
	require.Equal(t, "third", cached())
	fourth := receive(4)
	store(4, "fourth")
	require.Equal(t, "fourth", cached())
	require.True(t, fourth.cached)
	require.True(t, second.replied)
	require.False(t, second.cached, "a copy of the second request would get the reply to the fourth")
	if cache, ok := s.cc.responseMsgCache.(*messageCache); ok {
		require.Equal(t, 1, cache.length())
	}
}

// slowCache is a cache whose Store returns only once released, after the
// response is stored.
type slowCache struct {
	MessageCache
	stored, release chan struct{}
}

func (c slowCache) Store(key string, msg *pool.Message) error {
	err := c.MessageCache.Store(key, msg)
	c.stored <- struct{}{}
	<-c.release
	return err
}

// A copy of a verified request that arrives while the reply is being stored is
// not dropped: it gets the reply.
func TestOSCORERequestCopyDuringStoreGetsReply(t *testing.T) {
	cache := slowCache{MessageCache: newMapResponseCache(), stored: make(chan struct{}), release: make(chan struct{})}
	s := newMixedServer(t, func(*Config) {}, WithResponseMessageCache(cache))
	protected, _ := s.protect(s.request(message.Confirmable, 1234, message.Token{0x02}, "private"))
	datagram := s.datagram(protected)
	s.receive(protected)
	<-cache.stored
	done := make(chan error, 1)
	go func() { done <- s.cc.Process(nil, datagram) }()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.Fail(t, "the copy was dropped")
	case <-time.After(50 * time.Millisecond):
	}
	close(cache.release)
	require.NoError(t, <-done)
	require.Eventually(t, func() bool { return s.session.writtenCount() == 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, int32(1), s.calls.Load())
}

// rememberResponse caches a response to an earlier verified request with the
// message ID of the test's request.
func (s *mixedServer) rememberResponse(code codes.Code) {
	const mid = 1234
	s.t.Helper()
	resp := pool.NewMessage(context.Background())
	resp.SetMessage(message.Message{Code: code, Type: message.Acknowledgement, MessageID: mid})
	require.NoError(s.t, s.cc.addResponseToCache(verifiedMessageID(mid), resp))
}

// A copy of a verified request that is still being handled gets no reply, also
// not the cached one to an earlier verified request with its message ID.
func TestOSCORERequestCopyGetsNoEarlierResponse(t *testing.T) {
	const mid = 1234
	for name, opts := range map[string][]Option{
		"default": nil,
		"own":     {WithResponseMessageCache(newMapResponseCache())},
	} {
		for _, earlier := range []codes.Code{codes.Content, codes.Empty} {
			t.Run(name+" "+earlier.String(), func(t *testing.T) {
				s := newMixedServer(t, func(*Config) {}, opts...)
				s.rememberResponse(earlier)
				protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "wait"))
				s.receive(protected)
				require.Eventually(t, func() bool { return s.calls.Load() == 1 }, 5*time.Second, time.Millisecond)
				s.receive(protected)
				s.requireNoReply(0)
				close(s.blocked)
				response := s.reply(1)
				s.requireProtected(protected, exchange, response, "/wait")
				s.receive(protected)
				require.Equal(t, response.Payload, s.reply(2).Payload)
			})
		}
	}
}

// The rejection of a verified request with an unknown critical option takes the
// place of the cached response to an earlier one with its message ID.
func TestOSCORERejectedRequestCopyGetsRejection(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	s.rememberResponse(codes.Content)
	request := s.request(message.Confirmable, mid, message.Token{0x02}, "private")
	request.Options = append(request.Options, message.Option{ID: unknownInnerCriticalOptions[0], Value: []byte{1}})
	protected, exchange := s.protect(request)
	s.receive(protected)
	rejection := s.reply(1)
	plain, err := s.client.UnprotectResponse(rejection, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.BadOption, plain.Code)
	s.receive(protected)
	require.Equal(t, rejection.Payload, s.reply(2).Payload)
	require.Zero(t, s.calls.Load())
}

// replaceContext configures a processor that gives a received message another
// context.
func replaceContext(cfg *Config) {
	type key struct{}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		req.SetContext(context.WithValue(cc.Context(), key{}, true))
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
}

// A verified message is told from a plaintext one with its message ID, and its
// copy is acknowledged again, also when the processor replaces its context.
func TestOSCOREMessageWithReplacedContextIsVerified(t *testing.T) {
	const mid = 0
	for _, plaintextFirst := range []bool{false, true} {
		first := map[bool]string{false: "alone", true: "after a plaintext request"}[plaintextFirst]
		start := func(t *testing.T) (*mixedServer, int) {
			s := newMixedServer(t, replaceContext)
			if !plaintextFirst {
				return s, 0
			}
			s.receive(s.request(message.Confirmable, mid, message.Token{0x01}, "public"))
			s.reply(1)
			return s, 1
		}
		requireAck := func(s *mixedServer, count int) {
			s.reply(count)
			requireEmptyAck(s.t, s.session.lastWritten(), mid)
		}
		t.Run("request "+first, func(t *testing.T) {
			s, written := start(t)
			protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "empty"))
			s.receive(protected)
			requireAck(s, written+1)
			s.receive(protected)
			requireAck(s, written+2)
			require.Equal(t, int32(written+1), s.calls.Load())
		})
		t.Run("response "+first, func(t *testing.T) {
			s, written := start(t)
			response := s.answerGet(written+1, message.Confirmable, mid)
			requireAck(s, written+2)
			s.receive(response)
			requireAck(s, written+3)
		})
	}
}

// A copy of a verified request gets the reply that was sent, also when the
// application set it after the handler, in place of an Empty ACK. Once the
// cache evicted that reply, the copy gets nothing, no Empty ACK either.
func TestOSCORERequestCopyGetsChangedReply(t *testing.T) {
	for _, evicted := range []bool{false, true} {
		t.Run(fmt.Sprintf("evicted=%t", evicted), func(t *testing.T) {
			s := newMixedServer(t, func(cfg *Config) {
				if evicted {
					cfg.ResponseMessageCacheMaxEntries = 1
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
						handler(w, r)
						require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, strings.NewReader("changed")))
						w.Message().SetToken(r.Token())
					})
				}
			})
			protected, exchange := s.protect(s.request(message.Confirmable, 1234, message.Token{0x02}, "empty"))
			s.receive(protected)
			response := s.reply(1)
			s.requireProtected(protected, exchange, response, "changed")
			if evicted {
				s.receive(s.request(message.Confirmable, 1235, message.Token{0x01}, "public"))
				s.reply(2)
				s.receive(protected)
				s.requireNoReply(2)
				return
			}
			s.receive(protected)
			require.Equal(t, response.Payload, s.reply(2).Payload)
		})
	}
}

// A reply that a processor drops is not cached: neither one that is not protected
// yet, nor an Empty ACK that the handler set itself, whatever the context is.
func TestOSCOREDroppedReplyIsNotCached(t *testing.T) {
	for _, test := range []struct{ emptyAck, replacedBefore, replaced bool }{
		{replaced: true}, {emptyAck: true}, {emptyAck: true, replaced: true}, {emptyAck: true, replacedBefore: true},
	} {
		t.Run(fmt.Sprintf("%+v", test), func(t *testing.T) {
			calls := atomic.NewInt32(0)
			s := newMixedServer(t, func(cfg *Config) {
				handle := cfg.Handler
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					calls.Add(1)
					if test.emptyAck {
						w.Message().SetCode(codes.Empty)
						return
					}
					handle(w, r)
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					if test.replacedBefore {
						req.SetContext(context.Background())
					}
					cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
						if test.replaced {
							r.SetContext(context.Background())
						}
						handler(w, r)
						w.Message().SetModified(false)
					})
				}
			})
			protected, _ := s.protect(s.request(message.Confirmable, 1234, message.Token{0x02}, "private"))
			for range 2 {
				s.receive(protected)
				s.requireNoReply(0)
			}
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

// The Empty ACK that the handler sets itself is sent again to a copy of a verified
// request, also when a processor replaced the context.
func TestOSCOREExplicitEmptyAckIsRepeated(t *testing.T) {
	const mid = 1234
	for _, contextReplaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("context replaced %v", contextReplaced), func(t *testing.T) {
			s := newMixedServer(t, func(cfg *Config) {
				if contextReplaced {
					replaceContext(cfg)
				}
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					w.Message().SetCode(codes.Empty)
				}
			})
			protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			for i := range 2 {
				s.receive(protected)
				s.reply(i + 1)
				requireEmptyAck(t, s.session.lastWritten(), mid)
			}
		})
	}
}

// A connection without OSCORE that handles a message with the context of a
// protected request of another connection leaves the receipt of that one alone,
// also when a processor replaced that context before.
func TestOSCOREReceiptOfAnotherConnection(t *testing.T) {
	const mid = 1234
	for _, contextReplaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("context replaced %v", contextReplaced), func(t *testing.T) {
			other := newMixedServer(t, func(cfg *Config) { cfg.OSCORE = nil })
			s := newMixedServer(t, func(cfg *Config) {
				if contextReplaced {
					replaceContext(cfg)
				}
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					forwarded := other.cc.AcquireMessage(r.Context())
					forwarded.SetMessage(other.request(message.Confirmable, mid+1, message.Token{0x03}, "public"))
					other.cc.ProcessReceivedMessage(forwarded)
					w.Message().SetType(message.Reset)
					w.Message().SetCode(codes.Empty)
				}
			})
			rejected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			for i := range 2 {
				s.receive(rejected)
				require.Equal(t, message.Reset, s.reply(i+1).Type)
			}
			other.reply(1)
		})
	}
}

// A connection without OSCORE whose processor uses the context of a protected
// request of another connection still handles a request only once.
func TestDuplicateWithContextOfProtectedRequestOfAnotherConnection(t *testing.T) {
	const mid = 1234
	retained := make(chan context.Context, 1)
	s := newMixedServer(t, func(cfg *Config) {
		cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			retained <- r.Context()
			w.Message().SetCode(codes.Empty)
		}
	})
	protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
	s.receive(protected)
	s.reply(1)
	borrowed := <-retained
	for _, path := range []string{"/public", "/empty", "/explicit"} {
		t.Run(path[1:], func(t *testing.T) {
			other := newMixedServer(t, func(cfg *Config) {
				cfg.OSCORE = nil
				handle := cfg.Handler
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					handle(w, r)
					if path == "/explicit" {
						w.Message().SetCode(codes.Empty)
					}
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					req.SetContext(borrowed)
					cc.ProcessReceivedMessageWithHandler(req, handler)
				}
			})
			request := other.request(message.Confirmable, mid+1, message.Token{0x03}, path[1:])
			other.receive(request)
			first := other.reply(1)
			other.receive(request)
			again := other.reply(2)
			require.Equal(t, first.Type, again.Type)
			require.Equal(t, first.Code, again.Code)
			require.Equal(t, first.Payload, again.Payload)
			require.Equal(t, int32(1), other.calls.Load())
		})
	}
}

// So does a connection that is given a message which has that context, or the one
// of a protected response, when it is received.
func TestDuplicateReceivedWithContextOfAnotherConnection(t *testing.T) {
	const mid = 1234
	retained := make(chan context.Context, 1)
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			retained <- req.Context()
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
	s.receive(protected)
	s.reply(1)
	ofRequest := <-retained
	require.NotNil(t, ofRequest.Value(udpOSCORERequestContextKey{}))
	s.answerGet(2, message.Confirmable, mid+1)
	ofResponse := <-retained
	require.Equal(t, s.cc, verifiedBy(ofResponse))

	for _, tc := range []struct {
		name     string
		borrowed context.Context
		oscore   bool
	}{
		{name: "context of a request", borrowed: ofRequest},
		{name: "context of a response", borrowed: ofResponse},
		// With the context of the request, its reply would be protected for that.
		{name: "context of a response, with OSCORE", borrowed: ofResponse, oscore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := newMixedServer(t, func(cfg *Config) {
				if !tc.oscore {
					cfg.OSCORE = nil
				}
			})
			for i := range 2 {
				forwarded := other.cc.AcquireMessage(tc.borrowed)
				forwarded.SetMessage(other.request(message.Confirmable, mid+2, message.Token{0x03}, "public"))
				other.cc.ProcessReceivedMessage(forwarded)
				other.reply(i + 1)
			}
			require.Equal(t, int32(1), other.calls.Load())
		})
	}
}

// A processor may give a verified response the context of a request, of this
// connection or of another: the receipt is that of the response.
func TestOSCOREReceiptOfResponseWithContextOfRequest(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	for _, conn := range []*Conn{s.cc, {}} {
		ctx := context.WithValue(context.Background(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{conn: conn, arrival: 100})
		resp := pool.NewMessage(ctx)
		resp.SetCode(codes.Content)
		resp.SetMessageID(mid)
		require.Equal(t, receipt{id: mid}, s.cc.receiptOf(resp), "no connection verified the response")
		s.cc.setResponseProtection(resp, responseprotection.Verified)
		s.cc.recordIncomingOSCOREResponse(resp, nil, []byte("response"))
		s.cc.oscoreMu.Lock()
		received := s.cc.oscoreResponses.byMessageID[mid]
		arrival := received[len(received)-1].arrival
		s.cc.oscoreMu.Unlock()
		require.Equal(t, receipt{id: verifiedResponseID(mid), arrival: arrival}, s.cc.receiptOf(resp))
	}
}

// blockingBody is a body whose first Read waits until it is released.
type blockingBody struct {
	*strings.Reader
	reading, release chan struct{}
}

func (b *blockingBody) Read(p []byte) (int, error) {
	select {
	case <-b.release:
	default:
		b.reading <- struct{}{}
		<-b.release
	}
	return b.Reader.Read(p)
}

// A plaintext reply whose body blocks while it is stored does not hold up the
// protected messages, nor the check of expired records, which one goroutine
// does for all connections of a server.
func TestOSCOREPlaintextReplyStoredWithoutLock(t *testing.T) {
	body := &blockingBody{Reader: strings.NewReader("slow"), reading: make(chan struct{}), release: make(chan struct{})}
	s := newMixedServer(t, func(cfg *Config) {
		handler := cfg.Handler
		cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if path, err := r.Path(); err == nil && path == "/slow" {
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, body))
				return
			}
			handler(w, r)
		}
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			go cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	plaintext := s.request(message.Confirmable, 1234, message.Token{0x01}, "slow")
	s.receive(plaintext)
	<-body.reading
	done := make(chan struct{})
	protected, exchange := s.protect(s.request(message.Confirmable, 1235, message.Token{0x02}, "private"))
	datagram := s.datagram(protected)
	go func() {
		defer close(done)
		s.cc.CheckExpirations(time.Now())
		_ = s.cc.Process(nil, datagram)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(body.release)
		t.Fatal("the connection waits for the body")
	}
	s.requireProtected(protected, exchange, s.reply(1), "/private")
	close(body.release)
	s.requirePlaintext(plaintext, s.reply(2), "slow")
}

// A copy of a verified request gets what its original got, also when a
// processor changed the reply of the handler from or to a Reset. It gets nothing
// while the processor runs, and never the reply to an earlier request with its
// message ID.
func TestOSCOREResetChangedByProcessor(t *testing.T) {
	const answer = "answer"
	reset := func(w *responsewriter.ResponseWriter[*Conn]) {
		w.Message().SetType(message.Reset)
		w.Message().SetCode(codes.Empty)
		w.Message().SetToken(nil)
		w.Message().ResetOptionsTo(nil)
		w.Message().SetBody(nil)
	}
	content := func(w *responsewriter.ResponseWriter[*Conn]) {
		w.Message().SetType(message.Acknowledgement)
		_ = w.SetResponse(codes.Content, message.TextPlain, strings.NewReader(answer))
	}
	for _, test := range []struct {
		name               string
		handler, processor func(w *responsewriter.ResponseWriter[*Conn])
		want               message.Type
		silent             bool
	}{
		{name: "Reset replaced", handler: reset, processor: content, want: message.Acknowledgement},
		{name: "Reset set", handler: content, processor: reset, want: message.Reset},
		{name: "Reset dropped", handler: reset, silent: true, processor: func(w *responsewriter.ResponseWriter[*Conn]) {
			w.Message().SetModified(false)
		}},
	} {
		for _, contextReplaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, context replaced %v", test.name, contextReplaced), func(t *testing.T) {
				const mid = 1234
				changing, change, processed := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
				s := newMixedServer(t, func(cfg *Config) {
					cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) { test.handler(w) }
					cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
						token := req.Token()
						if contextReplaced {
							req.SetContext(context.Background())
						}
						cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
							handler(w, r)
							w.Message().SetToken(token)
							changing <- struct{}{}
							<-change
							test.processor(w)
						})
						processed <- struct{}{}
					}
				})
				s.rememberResponse(codes.Content)
				protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
				s.receive(protected)
				<-changing
				// The reply of the handler, not protected yet, is not cached.
				s.receive(protected)
				s.requireNoReply(0)
				close(change)
				if test.silent {
					// A copy is ignored also while the request is handled.
					<-processed
					s.receive(protected)
					s.requireNoReply(0)
					return
				}
				first := s.reply(1)
				require.Equal(t, test.want, first.Type)
				if test.want == message.Acknowledgement {
					s.requireProtected(protected, exchange, first, answer)
				}
				s.receive(protected)
				again := s.reply(2)
				require.Equal(t, test.want, again.Type)
				require.Equal(t, first.MessageID, again.MessageID)
				require.Equal(t, first.Payload, again.Payload)
			})
		}
	}
}

// A copy of a verified request that the application rejected with a Reset gets
// the Reset again, and not the reply to an earlier request with its message ID.
func TestOSCORERejectedRequestCopyGetsReset(t *testing.T) {
	const mid = 1234
	for name, earlier := range map[string]bool{"alone": false, "after an earlier request": true, "with a new context": false} {
		t.Run(name, func(t *testing.T) {
			handled := atomic.NewInt32(0)
			s := newMixedServer(t, func(cfg *Config) {
				if name == "with a new context" {
					replaceContext(cfg)
				}
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					handled.Add(1)
					w.Message().SetType(message.Reset)
					w.Message().SetCode(codes.Empty)
				}
			})
			if earlier {
				s.rememberResponse(codes.Content)
			}
			protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			for i := range 3 {
				s.receive(protected)
				reset := s.reply(i + 1)
				require.Equal(t, message.Reset, reset.Type)
				require.Equal(t, codes.Empty, reset.Code)
				require.Equal(t, int32(mid), reset.MessageID)
				require.Empty(t, reset.Token)
			}
			require.Equal(t, int32(1), handled.Load())

			// A copy of a non-confirmable one is ignored.
			protected, _ = s.protect(s.request(message.NonConfirmable, mid+1, message.Token{0x03}, "private"))
			s.receive(protected)
			require.Equal(t, message.Reset, s.reply(4).Type)
			s.receive(protected)
			s.requireNoReply(4)
			require.Equal(t, int32(2), handled.Load())
		})
	}
}

// The callbacks after the write also run for a reply that is sent again.
func TestAfterWriteOfRepeatedResponse(t *testing.T) {
	calls := atomic.NewInt32(0)
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				require.True(t, responsewriter.AfterWrite(r.Context(), func() { calls.Add(1) }))
				handler(w, r)
			})
		}
	})
	request := s.request(message.Confirmable, 1234, message.Token{0x01}, "public")
	for i := range 2 {
		s.receive(request)
		s.reply(i + 1)
		require.Eventually(t, func() bool { return calls.Load() == int32(i+1) }, 5*time.Second, time.Millisecond)
	}
	require.Equal(t, int32(1), s.calls.Load())
}

// A verified request that finds the queue of received messages full leaves no
// record that it is being processed.
func TestDroppedOSCORERequestIsNotPending(t *testing.T) {
	const mid = 1234
	fill := atomic.NewBool(false)
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ReceivedMessageQueueSize = 1
	}, WithRequestMonitor(func(cc *Conn, _ *pool.Message) (bool, error) {
		for fill.Load() {
			if queued, _ := cc.receivedMessageReader.TryPush(cc.Context(), pool.NewMessage(cc.Context())); !queued {
				break
			}
		}
		return false, nil
	}))
	s.receive(s.request(message.Confirmable, mid, message.Token{0x01}, "wait"))
	require.Eventually(t, func() bool { return s.calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, pendingMessageCount(s.cc))

	fill.Store(true)
	protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
	require.ErrorIs(t, s.cc.ProcessNonBlocking(nil, s.datagram(protected)), ErrReceivedMessageQueueFull)
	require.Equal(t, 1, pendingMessageCount(s.cc))
	close(s.blocked)
}

// A copy of a protected request whose response is no longer cached gets
// nothing: neither the response to a plaintext request with its message ID nor
// the Empty ACK that acknowledged that one.
func TestOSCORERequestCopyGetsNoPlaintextResponse(t *testing.T) {
	const mid = 1234
	for _, path := range []string{"public", "empty"} {
		t.Run(path, func(t *testing.T) {
			s := newMixedServer(t, func(cfg *Config) { cfg.ResponseMessageCacheMaxEntries = 1 })
			protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			s.receive(protected)
			s.reply(1)
			s.receive(s.request(message.Confirmable, mid, message.Token{0x01}, path))
			s.reply(2)
			s.receive(protected)
			s.requireNoReply(2)
			require.Equal(t, int32(2), s.calls.Load())
		})
	}
}

// A cached response is sent again as it was, although its token has become that
// of a protected observation: it is no notification, and leaves the observation
// as it is.
func TestOSCORERepeatedPlaintextResponseIsNotProtected(t *testing.T) {
	const mid = 1234
	token := message.Token{0x02}
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			s := newMixedServer(t, func(cfg *Config) { cfg.MaxPendingMessages = 0 })
			plaintext := s.request(typ, mid, token, "public")
			s.receive(plaintext)
			first := s.reply(1)
			s.requirePlaintext(plaintext, first, "/public")

			registration, exchange := s.protect(s.request(typ, mid+1, token, "obs"))
			s.receive(registration)
			s.requireProtected(registration, exchange, s.reply(2), "/obs")
			observation := s.observation(token)

			// Without the record of pending messages, a duplicate is told by its
			// message ID, whatever its token is.
			s.receive(s.request(typ, mid, message.Token{0x03}, "public"))
			require.Equal(t, first, s.reply(3))
			require.Equal(t, observation, s.observation(token))
			require.Equal(t, int32(2), s.calls.Load())
		})
	}
}

// An application that runs the handler itself may change the reply that came
// from the cache. The message is then sent as any other with its token: it is
// protected when the token has become that of a protected observation.
func TestOSCOREChangedRepeatedResponseIsProtected(t *testing.T) {
	const mid = 1234
	token := message.Token{0x02}
	setNotification := func(msg *pool.Message) {
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		msg.SetObserve(3)
		// As long as the cached payload.
		msg.SetBody(strings.NewReader("changed"))
	}
	for name, change := range map[string]func(w *responsewriter.ResponseWriter[*Conn]){
		"replaced": func(w *responsewriter.ResponseWriter[*Conn]) {
			msg := w.Conn().AcquireMessage(w.Conn().Context())
			setNotification(msg)
			w.SetMessage(msg)
		},
		"replaced by an equal one": func(w *responsewriter.ResponseWriter[*Conn]) {
			msg := w.Conn().AcquireMessage(w.Conn().Context())
			require.NoError(t, w.Message().Clone(msg))
			w.SetMessage(msg)
		},
		"changed in place": func(w *responsewriter.ResponseWriter[*Conn]) { setNotification(w.Message()) },
		"payload changed": func(w *responsewriter.ResponseWriter[*Conn]) {
			w.Message().SetBody(strings.NewReader("changed"))
		},
	} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			t.Run(name+" "+typ.String(), func(t *testing.T) {
				changed := atomic.NewBool(false)
				s := newMixedServer(t, func(cfg *Config) {
					cfg.MaxPendingMessages = 0
					cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
						cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
							handler(w, r)
							if changed.Load() {
								change(w)
							}
						})
					}
				})
				plaintext := s.request(typ, mid, token, "public")
				s.receive(plaintext)
				first := s.reply(1)
				registration, exchange := s.protect(s.request(typ, mid+1, token, "obs"))
				s.receive(registration)
				s.requireProtected(registration, exchange, s.reply(2), "/obs")

				// Without the record of pending messages, a duplicate is told by its
				// message ID, whatever its token is.
				duplicate := s.request(typ, mid, message.Token{0x03}, "public")
				s.receive(duplicate)
				require.Equal(t, first, s.reply(3), "an unchanged reply is sent as it was")

				changed.Store(true)
				s.receive(duplicate)
				plain, err := s.client.UnprotectResponse(s.reply(4), exchange)
				require.NoError(t, err)
				if name == "replaced by an equal one" {
					require.Equal(t, "/public", string(plain.Payload))
					return
				}
				require.Equal(t, "changed", string(plain.Payload))
			})
		}
	}
}

// answerGet lets the connection send a request, which is the count-th message
// written, and answers it with a protected response in a message of its own,
// which it returns.
func (s *mixedServer) answerGet(count int, typ message.Type, mid int32) message.Message {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := s.cc.Get(ctx, "/sensor")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer s.cc.ReleaseMessage(resp)
		body, err := resp.ReadBody()
		done <- result{body, err}
	}()
	request := s.reply(count)
	plain, exchange, err := s.client.UnprotectRequest(request)
	require.NoError(s.t, err)
	s.receive(message.Message{Code: codes.Empty, Type: message.Acknowledgement, MessageID: request.MessageID})
	response, err := s.client.ProtectResponse(message.Message{
		Code: codes.Content, Type: typ, MessageID: mid, Token: plain.Token, Payload: []byte("measured"),
	}, exchange)
	require.NoError(s.t, err)
	s.receive(response)
	got := <-done
	require.NoError(s.t, got.err)
	require.Equal(s.t, "measured", string(got.body))
	return response
}

// The Reset of a verified response whose handling took longer than the peer
// keeps its message ID does not reject a later one with that message ID.
func TestOSCOREResetIsNotOfLaterResponse(t *testing.T) {
	const mid = 1234
	handled, reject, rejected := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var responses atomic.Int32
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if req.Code() != codes.Content || responses.Add(1) > 1 {
				cc.ProcessReceivedMessageWithHandler(req, handler)
				return
			}
			go func() {
				defer close(rejected)
				cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					handler(w, r)
					close(handled)
					<-reject
					w.Message().SetType(message.Reset)
					w.Message().SetCode(codes.Empty)
				})
			}()
		}
	})
	s.answerGet(1, message.Confirmable, mid)
	<-handled
	written := s.session.writtenCount()
	s.cc.oscoreMu.Lock()
	s.cc.oscoreResponses.byMessageID[mid][0].expires = time.Now().Add(-time.Second)
	s.cc.oscoreMu.Unlock()
	s.cc.pendingMessagesMutex.Lock()
	clear(s.cc.pendingMessages)
	s.cc.pendingMessagesMutex.Unlock()

	later := s.answerGet(written+1, message.Confirmable, mid)
	s.reply(written + 2)
	requireEmptyAck(t, s.session.lastWritten(), mid)
	close(reject)
	<-rejected
	written = s.session.writtenCount()
	s.receive(later)
	s.reply(written + 1)
	requireEmptyAck(t, s.session.lastWritten(), mid)
}

// An Empty ACK of a verified response that is stored late does not acknowledge a
// later one with its message ID.
func TestOSCOREEmptyAckIsNotOfLaterResponse(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	receive := func(datagram string) receipt {
		resp := s.cc.AcquireMessage(s.cc.Context())
		defer s.cc.ReleaseMessage(resp)
		resp.SetMessageID(mid)
		s.cc.setResponseProtection(resp, responseprotection.Verified)
		s.cc.recordIncomingOSCOREResponse(resp, nil, []byte(datagram))
		return s.cc.receiptOf(resp)
	}
	acknowledged := func(arrival uint64) bool {
		ack := s.cc.AcquireMessage(s.cc.Context())
		defer s.cc.ReleaseMessage(ack)
		setEmptyAcknowledgementMessage(ack, mid)
		require.NoError(t, s.cc.addOrderedResponseToCache(verifiedResponseID(mid), arrival, ack))
		s.cc.oscoreMu.Lock()
		defer s.cc.oscoreMu.Unlock()
		newest := s.cc.oscoreResponses.byMessageID[mid]
		return newest[len(newest)-1].acknowledged
	}
	// repeat receives the later response again and returns how many replies it
	// got.
	repeat := func() int {
		written := s.session.writtenCount()
		resp := s.cc.AcquireMessage(s.cc.Context())
		defer s.cc.ReleaseMessage(resp)
		resp.SetMessageID(mid)
		handled, err := s.cc.processIncomingOSCOREResponseRetransmission(resp, []byte("later"))
		require.NoError(t, err)
		require.True(t, handled)
		return s.session.writtenCount() - written
	}
	first, later := receive("first"), receive("later")
	require.False(t, acknowledged(first.arrival))
	require.Zero(t, repeat(), "the ACK of the first response was sent for the later one")
	require.True(t, acknowledged(later.arrival))
	require.Equal(t, 1, repeat())
}

// So it is with an Empty ACK that was stored before the later response came and
// that the cache still holds.
func TestOSCOREEmptyAckInCacheIsNotOfLaterResponse(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	resp := s.cc.AcquireMessage(s.cc.Context())
	defer s.cc.ReleaseMessage(resp)
	resp.SetMessageID(mid)
	s.cc.setResponseProtection(resp, responseprotection.Verified)
	s.cc.recordIncomingOSCOREResponse(resp, nil, []byte("first"))
	ack := s.cc.AcquireMessage(s.cc.Context())
	defer s.cc.ReleaseMessage(ack)
	setEmptyAcknowledgementMessage(ack, mid)
	require.NoError(t, s.cc.addOrderedResponseToCache(verifiedResponseID(mid), s.cc.receiptOf(resp).arrival, ack))
	s.cc.recordIncomingOSCOREResponse(resp, nil, []byte("later"))

	written := s.session.writtenCount()
	handled, err := s.cc.processIncomingOSCOREResponseRetransmission(resp, []byte("later"))
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, written, s.session.writtenCount())
}

// The Reset of a request is not taken for that of another one which is handled
// with a context derived from its context.
func TestOSCOREResetWithContextOfAnotherRequest(t *testing.T) {
	const mid = 1234
	retained, other := make(chan context.Context, 1), make(chan struct{})
	s := newMixedServer(t, func(cfg *Config) {
		cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if r.Type() == message.NonConfirmable {
				close(other)
				return
			}
			retained <- r.Context()
			<-other
			w.Message().SetType(message.Reset)
			w.Message().SetCode(codes.Empty)
		}
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if req.Type() == message.NonConfirmable {
				req.SetContext(<-retained)
			}
			go cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	rejected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
	s.receive(rejected)
	s.receive(s.request(message.NonConfirmable, mid+1, message.Token{0x03}, "public"))
	require.Equal(t, message.Reset, s.reply(1).Type)
	s.receive(rejected)
	require.Equal(t, message.Reset, s.reply(2).Type)
}

// A copy of a plaintext request that is handled with the context of a protected
// one with its message ID changes nothing for the latter.
func TestOSCOREPlaintextCopyWithContextOfProtectedRequest(t *testing.T) {
	const mid = 1234
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", rejected), func(t *testing.T) {
			retained := make(chan context.Context, 1)
			s := newMixedServer(t, func(cfg *Config) {
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					if r.Token().String() != (message.Token{0x02}).String() {
						return
					}
					retained <- r.Context()
					if rejected {
						w.Message().SetType(message.Reset)
						w.Message().SetCode(codes.Empty)
						return
					}
					_ = w.SetResponse(codes.Content, message.TextPlain, strings.NewReader("private"))
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					select {
					case ctx := <-retained:
						req.SetContext(ctx)
					default:
					}
					cc.ProcessReceivedMessageWithHandler(req, handler)
				}
			})
			plaintext := s.request(message.Confirmable, mid, message.Token{0x01}, "public")
			s.receive(plaintext)
			require.Equal(t, codes.Empty, s.reply(1).Code)
			protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
			s.receive(protected)
			reply := s.reply(2)
			require.Equal(t, rejected, reply.Type == message.Reset)
			s.receive(plaintext)
			require.Equal(t, codes.Empty, s.reply(3).Code)
			s.receive(protected)
			again := s.reply(4)
			require.Equal(t, reply.Type, again.Type)
			require.Equal(t, reply.Code, again.Code)
			require.Equal(t, reply.Payload, again.Payload)
		})
	}
}

// A verified response with the message ID of a verified request is another
// message too: that it was acknowledged does not acknowledge the request.
func TestOSCOREResponseIsNoDuplicateOfProtectedRequest(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(cfg *Config) { cfg.ResponseMessageCacheMaxEntries = 1 })
	protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "private"))
	s.receive(protected)
	s.requireProtected(protected, exchange, s.reply(1), "/private")
	s.answerGet(2, message.Confirmable, mid)
	s.reply(3)
	requireEmptyAck(t, s.session.lastWritten(), mid)
	s.receive(s.request(message.Confirmable, mid+1, message.Token{0x03}, "public"))
	s.reply(4)
	// The response to the request is no longer cached, so its copy gets nothing.
	s.receive(protected)
	s.requireNoReply(4)
}

// A verified response is handled while a verified request with its message ID
// still is, as the handler of that may wait for it.
func TestOSCOREResponseIsHandledDuringRequest(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			go cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	protected, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "wait"))
	s.receive(protected)
	require.Eventually(t, func() bool { return s.calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	s.answerGet(1, message.Confirmable, mid)
	s.reply(2)
	requireEmptyAck(t, s.session.lastWritten(), mid)
	close(s.blocked)
	s.requireProtected(protected, exchange, s.reply(3), "/wait")
}

// A verified response is no duplicate of a plaintext request with its message
// ID, whether the response to that request is cached or was evicted: it
// reaches the request it answers, and a confirmable one is acknowledged, as is
// its retransmission.
func TestOSCOREResponseIsNoDuplicateOfPlaintextRequest(t *testing.T) {
	const mid = 1234
	const evicted, custom = "evicted", "own cache"
	for _, name := range []string{"default cache", evicted, custom} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			t.Run(name+" "+typ.String(), func(t *testing.T) {
				var opts []Option
				if name == custom {
					opts = append(opts, WithResponseMessageCache(customCache{newMessageCache()}))
				}
				s := newMixedServer(t, func(cfg *Config) {
					if name == evicted {
						cfg.ResponseMessageCacheMaxEntries = 1
					}
				}, opts...)
				plaintext := s.request(message.Confirmable, mid, message.Token{0x01}, "public")
				s.receive(plaintext)
				toPlaintext := s.reply(1)
				s.receive(s.request(message.Confirmable, mid+1, message.Token{0x03}, "public"))
				s.reply(2)

				response := s.answerGet(3, typ, mid)
				written := 3
				if typ == message.Confirmable {
					written++
					s.reply(written)
					requireEmptyAck(t, s.session.lastWritten(), mid)
					s.receive(response)
					written++
					s.reply(written)
					requireEmptyAck(t, s.session.lastWritten(), mid)
				}
				s.requireNoReply(written)
				if name != evicted {
					s.receive(plaintext)
					require.Equal(t, toPlaintext, s.reply(written+1))
				}
				require.Equal(t, int32(2), s.calls.Load())
			})
		}
	}
}

func (s *mixedServer) observation(token message.Token) udpOSCORERequestContext {
	s.t.Helper()
	s.cc.oscoreMu.Lock()
	defer s.cc.oscoreMu.Unlock()
	observation, ok := s.cc.oscoreObservations[oscore.ExchangeTrackerKey(token)]
	require.True(s.t, ok)
	return observation
}

// A plaintext request is handled also when a protected one with its message ID
// was answered with an Empty ACK before, and gets its own response.
func TestOSCOREEmptyAckIsNotRepeatedToPlaintextRequest(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	protected, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "empty"))
	s.receive(protected)
	require.Equal(t, codes.Empty, s.reply(1).Code)
	plaintext := s.request(message.Confirmable, mid, message.Token{0x01}, "public")
	s.receive(plaintext)
	s.requirePlaintext(plaintext, s.reply(2), "/public")
	s.receive(protected)
	require.Equal(t, codes.Empty, s.reply(3).Code)
	require.Equal(t, int32(2), s.calls.Load())
	// No request is still recorded as being processed.
	require.Eventually(t, func() bool { return pendingMessageCount(s.cc) == 0 }, 5*time.Second, time.Millisecond)
}

// The peer repeats the last block of a request in Outer Block-wise when the
// challenge that answers the request was lost: it gets the challenge again. The
// request is verified only as a whole, so its blocks are known by their message
// IDs alone.
func TestOSCOREChallengeIsRepeatedForLastOuterBlock(t *testing.T) {
	const lastMID = 103
	newContext := func(sender, recipient string, echo bool) *oscore.Context {
		c, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !echo,
			RequireEchoRecovery:          echo,
			MasterSecret:                 []byte("challenge in outer blocks"),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return c
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{newContext("server", "client", true)}})
	require.NoError(t, err)
	s := newMixedServer(t, func(cfg *Config) {
		cfg.OSCORE = processor
		cfg.OSCOREOuterBlockwise = true
	}, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Logf("reported: %v", err) }, nil)
	}))
	s.client = newContext("client", "server", false)
	request := s.request(message.Confirmable, lastMID, message.Token{0x01}, "upload")
	request.Code = codes.POST
	request.Payload = []byte("a body in blocks")
	protected, exchange := s.protect(request)
	block := func(num uint32) message.Message {
		msg := pool.NewMessage(context.Background())
		msg.SetMessage(protected)
		from := int(num) * 16
		to := min(from+16, len(protected.Payload))
		value, errE := blockwise.EncodeBlockOption(blockwise.SZX16, int64(num), to < len(protected.Payload))
		require.NoError(t, errE)
		msg.SetOptionUint32(message.Block1, value)
		msg.SetBody(bytes.NewReader(protected.Payload[from:to]))
		part, errP := udpPoolMessageToOSCOREMessage(msg)
		require.NoError(t, errP)
		part.MessageID = lastMID - 2 + int32(num)
		return part
	}
	require.Greater(t, len(protected.Payload), 32)
	require.LessOrEqual(t, len(protected.Payload), 48)
	for num := range uint32(2) {
		s.receive(block(num))
		require.Equal(t, codes.Continue, s.reply(int(num)+1).Code)
	}
	challenge := func(after int) message.Message {
		require.Eventually(t, func() bool { return s.session.writtenCount() > after }, 5*time.Second, time.Millisecond)
		got, errP := udpPoolMessageToOSCOREMessage(s.session.writtenAt(after))
		require.NoError(t, errP)
		return got
	}
	s.receive(block(2))
	first := challenge(2)
	plain, err := s.client.UnprotectResponse(first, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.Unauthorized, plain.Code)
	require.True(t, plain.Options.HasOption(message.Echo))
	// The block is then acknowledged, as its request is not handled.
	s.reply(4)
	s.receive(block(2))
	require.Equal(t, first, challenge(4))
	s.requireNoReply(5)
	require.Zero(t, s.calls.Load())
}
