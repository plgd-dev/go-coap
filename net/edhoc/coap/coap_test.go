package coap_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	edhoccoap "github.com/plgd-dev/go-coap/v3/net/edhoc/coap"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/plgd-dev/go-coap/v3/udp"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// peer is one side's static DH key and credential.
type peer struct {
	key  *ecdh.PrivateKey
	cred edhoc.Credential
}

func newPeer(t *testing.T, curve ecdh.Curve, kid byte) peer {
	t.Helper()
	key, err := curve.GenerateKey(rand.Reader)
	require.NoError(t, err)
	cred, err := edhoc.NewCCS("", []byte{kid}, key.PublicKey())
	require.NoError(t, err)
	return peer{key: key, cred: cred}
}

// config returns a static-static EDHOC configuration for self that accepts
// only other.
func config(self, other peer, suites ...edhoc.Suite) *edhoc.Config {
	return &edhoc.Config{
		Method:     edhoc.MethodStaticStatic,
		Suites:     suites,
		Credential: self.cred,
		Key:        self.key,
		PeerCredential: func(_ context.Context, p *edhoc.PeerInfo) (edhoc.Credential, error) {
			if !p.ID.Equal(other.cred.ID) {
				return edhoc.Credential{}, edhoc.ErrUnknownCredential
			}
			return other.cred, nil
		},
	}
}

func newProcessor(t *testing.T) *oscore.Processor {
	t.Helper()
	return newProcessorAllowing(t, nil, oscore.IsWellKnownEDHOC)
}

// newProcessorAllowing is newProcessor with hook as the IncomingRequestHook
// and plaintextAllowlist as the PlaintextAllowlist.
func newProcessorAllowing(t *testing.T, hook oscore.IncomingRequestHook, plaintextAllowlist func(message.Message) bool) *oscore.Processor {
	t.Helper()
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist:     plaintextAllowlist,
		IncomingRequestHook:    hook,
		SessionContextLimit:    8,
		SessionContextLifetime: time.Hour,
	})
	require.NoError(t, err)
	return processor
}

// established records the contexts passed to an Established callback.
type established struct {
	mu       sync.Mutex
	contexts []*oscore.Context
	peers    []edhoc.Credential
}

func (e *established) record(_ context.Context, session *edhoc.Session, c *oscore.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.contexts = append(e.contexts, c)
	e.peers = append(e.peers, session.PeerCredential())
}

func (e *established) get() ([]*oscore.Context, []edhoc.Credential) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*oscore.Context(nil), e.contexts...), append([]edhoc.Credential(nil), e.peers...)
}

type server struct {
	responder *edhoccoap.Responder
	processor *oscore.Processor
	sessions  *established
	errs      chan error
}

// newServer returns an EDHOC Responder and the router of a server that
// serves it at Path and answers /resource with whether the request was
// OSCORE-protected and its Recipient ID.
func newServer(t *testing.T, cfg edhoccoap.ResponderConfig) (*server, *mux.Router) {
	t.Helper()
	return newServerAllowing(t, cfg, oscore.IsWellKnownEDHOC)
}

// newServerAllowing is newServer whose processor has plaintextAllowlist as
// the PlaintextAllowlist.
func newServerAllowing(t *testing.T, cfg edhoccoap.ResponderConfig, plaintextAllowlist func(message.Message) bool) (*server, *mux.Router) {
	t.Helper()
	s := &server{sessions: &established{}, errs: make(chan error, 16)}
	cfg.Established = s.sessions.record
	cfg.Errors = func(err error) {
		select {
		case s.errs <- err:
		default:
			t.Errorf("unexpected handshake failure: %v", err)
		}
	}
	if cfg.MaxHandshakes == 0 {
		cfg.MaxHandshakes = 4
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = time.Minute
	}
	if cfg.Debug == nil {
		cfg.Debug = edhoccoap.DebugLog(t, "responder")
	}
	var err error
	s.responder, err = edhoccoap.NewResponder(cfg)
	require.NoError(t, err)
	s.processor = newProcessorAllowing(t, s.responder.IncomingRequestHook, plaintextAllowlist)
	router := mux.NewRouter()
	require.NoError(t, router.Handle(edhoccoap.Path, s.responder.Handler(s.processor)))
	router.HandleFunc("/resource", func(w mux.ResponseWriter, r *mux.Message) {
		info, _ := oscore.RequestInfoFromContext(r.Context())
		reply := fmt.Sprintf("protected=%v kid=%x", info.Protected, info.RecipientID)
		if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(reply))); err != nil {
			t.Errorf("set response: %v", err)
		}
	})
	return s, router
}

// testClient is a client connection: it runs the handshake and then sends
// OSCORE-protected requests.
type testClient interface {
	edhoccoap.Client
	Get(ctx context.Context, path string, opts ...message.Option) (*pool.Message, error)
}

type transport struct {
	name  string
	start func(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient
}

const (
	udpName = "udp"
	tcpName = "tcp"
)

var transports = []transport{
	{name: udpName, start: startUDP},
	{name: tcpName, start: startTCP},
}

// parallelTransports are transports whose clients send several requests at
// once: by default a client has one request in flight.
var parallelTransports = []transport{
	{name: udpName, start: func(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient {
		t.Helper()
		return startUDPWith(t, router, processor, false,
			options.WithLimitClientParallelRequest(4), options.WithLimitClientEndpointParallelRequest(4),
			options.WithTransmission(4, 2*time.Second, 4))
	}},
	{name: tcpName, start: func(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient {
		t.Helper()
		return startTCPWith(t, router, processor,
			options.WithLimitClientParallelRequest(4), options.WithLimitClientEndpointParallelRequest(4))
	}},
}

func startUDP(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient {
	t.Helper()
	return startUDPWith(t, router, processor, false)
}

// startUDPOuterBlockwise is startUDP with Outer Block-wise on both ends.
func startUDPOuterBlockwise(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient {
	t.Helper()
	return startUDPWith(t, router, processor, true)
}

func startUDPWith(t *testing.T, router *mux.Router, processor *oscore.Processor, outerBlockwise bool, clientOpts ...udp.Option) func(*oscore.Processor) testClient {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverOptions := []udpServer.Option{options.WithMux(router), options.WithOSCORE(processor)}
	clientOptions := append([]udp.Option{}, clientOpts...)
	if outerBlockwise {
		serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
		clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
	}
	s := udp.NewServer(serverOptions...)
	done := make(chan error, 1)
	go func() { done <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
	})
	return func(clientProcessor *oscore.Processor) testClient {
		cc, err := udp.Dial(listener.LocalAddr().String(), append(clientOptions, options.WithOSCORE(clientProcessor))...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc
	}
}

func startTCP(t *testing.T, router *mux.Router, processor *oscore.Processor) func(*oscore.Processor) testClient {
	t.Helper()
	return startTCPWith(t, router, processor)
}

func startTCPWith(t *testing.T, router *mux.Router, processor *oscore.Processor, clientOpts ...tcp.Option) func(*oscore.Processor) testClient {
	t.Helper()
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := tcp.NewServer(options.WithMux(router), options.WithOSCORE(processor))
	done := make(chan error, 1)
	go func() { done <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
	})
	return func(clientProcessor *oscore.Processor) testClient {
		cc, err := tcp.Dial(listener.Addr().String(), append(append([]tcp.Option{}, clientOpts...), options.WithOSCORE(clientProcessor))...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc
	}
}

// getResource sends an OSCORE-protected GET /resource and returns the reply.
func getResource(ctx context.Context, t *testing.T, cc testClient) string {
	t.Helper()
	resp, err := cc.Get(ctx, "/resource")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	return string(body)
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestInitiate runs a handshake over UDP and TCP, with and without message_4
// and with suites that map to different OSCORE algorithms, then sends an
// OSCORE-protected request with the new context.
func TestInitiate(t *testing.T) {
	for _, tr := range transports {
		for _, test := range []struct {
			suite    edhoc.Suite
			curve    ecdh.Curve
			message4 bool
		}{
			{edhoc.Suite2, ecdh.P256(), false},
			{edhoc.Suite2, ecdh.P256(), true},
			{edhoc.Suite4, ecdh.X25519(), false},
			{edhoc.Suite24, ecdh.P384(), false},
		} {
			t.Run(fmt.Sprintf("%s %d message4 %v", tr.name, test.suite, test.message4), func(t *testing.T) {
				ctx := testContext(t)
				initiatorPeer, responderPeer := newPeer(t, test.curve, 1), newPeer(t, test.curve, 2)
				srv, router := newServer(t, edhoccoap.ResponderConfig{
					Config:   config(responderPeer, initiatorPeer, test.suite),
					Message4: test.message4,
				})
				dial := tr.start(t, router, srv.processor)
				clientProcessor := newProcessor(t)
				cc := dial(clientProcessor)
				clientSessions := &established{}
				clientContext, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
					Debug:       edhoccoap.DebugLog(t, "initiator"),
					Config:      config(initiatorPeer, responderPeer, test.suite),
					Processor:   clientProcessor,
					Message4:    test.message4,
					Established: clientSessions.record,
				})
				require.NoError(t, err)

				serverContexts, serverPeers := srv.sessions.get()
				require.Len(t, serverContexts, 1)
				require.Equal(t, initiatorPeer.cred.Raw, serverPeers[0].Raw)
				clientContexts, clientPeers := clientSessions.get()
				require.Equal(t, []*oscore.Context{clientContext}, clientContexts)
				require.Equal(t, responderPeer.cred.Raw, clientPeers[0].Raw)
				require.Equal(t, clientContext.SenderID(), serverContexts[0].RecipientID())
				require.Equal(t, clientContext.RecipientID(), serverContexts[0].SenderID())

				require.Equal(t, fmt.Sprintf("protected=true kid=%x", clientContext.SenderID()), getResource(ctx, t, cc))
				require.Empty(t, srv.errs)
			})
		}
	}
}

// TestInitiateRekey: a second handshake on a client whose processor
// already holds a context from the first succeeds, as EDHOC requests are
// sent in plaintext without picking a context, and once the caller removes
// the old context requests use the new one.
func TestInitiateRekey(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testContext(t)
			initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
			srv, router := newServer(t, edhoccoap.ResponderConfig{Config: config(responderPeer, initiatorPeer, edhoc.Suite2)})
			clientProcessor := newProcessor(t)
			cc := tr.start(t, router, srv.processor)(clientProcessor)
			cfg := edhoccoap.InitiatorConfig{
				Debug:     edhoccoap.DebugLog(t, "initiator"),
				Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
				Processor: clientProcessor,
			}
			first, err := edhoccoap.Initiate(ctx, cc, cfg)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("protected=true kid=%x", first.SenderID()), getResource(ctx, t, cc))

			second, err := edhoccoap.Initiate(ctx, cc, cfg)
			require.NoError(t, err)
			require.NotEqual(t, first.SenderID(), second.SenderID())
			require.NoError(t, clientProcessor.RemoveContext(first.RecipientID(), nil))
			require.Equal(t, fmt.Sprintf("protected=true kid=%x", second.SenderID()), getResource(ctx, t, cc))
			serverContexts, _ := srv.sessions.get()
			require.Len(t, serverContexts, 2)
			require.Empty(t, srv.errs)
		})
	}
}

// TestInitiateRetriesSuite: the server rejects the Initiator's preferred
// suite and the Initiator starts again with the one the server supports.
func TestInitiateRetriesSuite(t *testing.T) {
	ctx := testContext(t)
	initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
	srv, router := newServer(t, edhoccoap.ResponderConfig{Config: config(responderPeer, initiatorPeer, edhoc.Suite2)})
	clientProcessor := newProcessor(t)
	cc := startUDP(t, router, srv.processor)(clientProcessor)
	_, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
		Debug:     edhoccoap.DebugLog(t, "initiator"),
		Config:    config(initiatorPeer, responderPeer, edhoc.Suite3, edhoc.Suite2),
		Processor: clientProcessor,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(getResource(ctx, t, cc), "protected=true"))
	// The first message_1 was rejected with the server's suites.
	var peerErr *edhoc.Error
	require.ErrorAs(t, <-srv.errs, &peerErr)
	require.Equal(t, edhoc.ErrCodeWrongSelectedSuite, peerErr.Code)
}

// TestInitiateRejected: each side refuses the other's credential in turn.
// The failing side sends an EDHOC error message, and neither side adds a
// context.
func TestInitiateRejected(t *testing.T) {
	initiatorPeer, responderPeer, stranger := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2), newPeer(t, ecdh.P256(), 3)
	for _, test := range []struct {
		name                 string
		initiator, responder *edhoc.Config
		wantPeerErr          bool // the server sent an EDHOC error message
	}{
		{
			name:        "server refuses the client",
			initiator:   config(initiatorPeer, responderPeer, edhoc.Suite2),
			responder:   config(responderPeer, stranger, edhoc.Suite2),
			wantPeerErr: true,
		},
		{
			name:      "client refuses the server",
			initiator: config(initiatorPeer, stranger, edhoc.Suite2),
			responder: config(responderPeer, initiatorPeer, edhoc.Suite2),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := testContext(t)
			srv, router := newServer(t, edhoccoap.ResponderConfig{Config: test.responder})
			clientProcessor := newProcessor(t)
			cc := startUDP(t, router, srv.processor)(clientProcessor)
			_, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{Debug: edhoccoap.DebugLog(t, "initiator"), Config: test.initiator, Processor: clientProcessor})
			require.Error(t, err)
			var peerErr *edhoc.PeerError
			if test.wantPeerErr {
				require.ErrorAs(t, err, &peerErr)
				require.Equal(t, edhoc.ErrCodeUnknownCredential, peerErr.Code)
			} else {
				require.ErrorIs(t, err, edhoc.ErrUnknownCredential)
				require.NotErrorAs(t, err, &peerErr)
				// The server got the client's error message in place of
				// message_3.
				var serverErr *edhoc.PeerError
				require.ErrorAs(t, <-srv.errs, &serverErr)
				require.Equal(t, edhoc.ErrCodeUnknownCredential, serverErr.Code)
			}
			serverContexts, _ := srv.sessions.get()
			require.Empty(t, serverContexts)
			_, err = cc.Get(ctx, "/resource")
			require.ErrorIs(t, err, oscore.ErrNoSecurityContext)
		})
	}
}

// combinedClient is a client connection without OSCORE, on which the test
// builds a combined request itself.
type combinedClient interface {
	testClient
	AcquireMessage(ctx context.Context) *pool.Message
	ReleaseMessage(m *pool.Message)
	Do(req *pool.Message) (*pool.Message, error)
}

// combinedTransports start a server, with OSCORE error responses if
// errorResponses is set, and dial it without OSCORE. prepare sets what the
// transport needs on a request.
var combinedTransports = []struct {
	name  string
	start func(t *testing.T, router *mux.Router, processor *oscore.Processor, errorResponses bool) (cc combinedClient, prepare func(*pool.Message))
}{
	{name: udpName, start: func(t *testing.T, router *mux.Router, processor *oscore.Processor, errorResponses bool) (combinedClient, func(*pool.Message)) {
		listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
		require.NoError(t, err)
		opts := []udpServer.Option{options.WithMux(router), options.WithOSCORE(processor)}
		if errorResponses {
			opts = append(opts, options.WithOSCOREErrorResponses())
		}
		s := udp.NewServer(opts...)
		done := make(chan error, 1)
		go func() { done <- s.Serve(listener) }()
		t.Cleanup(func() {
			s.Stop()
			require.NoError(t, <-done)
		})
		cc, err := udp.Dial(listener.LocalAddr().String())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc, func(req *pool.Message) {
			req.SetType(message.Confirmable)
			req.SetMessageID(cc.GetMessageID())
		}
	}},
	{name: tcpName, start: func(t *testing.T, router *mux.Router, processor *oscore.Processor, errorResponses bool) (combinedClient, func(*pool.Message)) {
		listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		opts := []tcpServer.Option{options.WithMux(router), options.WithOSCORE(processor)}
		if errorResponses {
			opts = append(opts, options.WithOSCOREErrorResponses())
		}
		s := tcp.NewServer(opts...)
		done := make(chan error, 1)
		go func() { done <- s.Serve(listener) }()
		t.Cleanup(func() {
			s.Stop()
			require.NoError(t, <-done)
		})
		cc, err := tcp.Dial(listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc, func(*pool.Message) {}
	}},
}

// TestCombinedRequest sends message_3 combined with the first OSCORE request
// (RFC 9668) over UDP and TCP connections without OSCORE, so the test builds
// the combined request itself.
func TestCombinedRequest(t *testing.T) {
	initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
	for _, tr := range combinedTransports {
		for _, test := range []struct {
			name     string
			message4 bool // the Responder sends message_4, so it rejects combined requests
			corrupt  bool // flip a bit of message_3
			occupy   bool // another context of the processor takes C_R first
			// flip a bit of the OSCORE ciphertext: the session completes, but
			// the request fails with an OSCORE error response, which the server
			// sends only with WithOSCOREErrorResponses
			corruptOSCORE bool
			want          string // empty: the request fails
			wantCode      codes.Code
		}{
			{name: "accepted", want: "protected=true"},
			{name: "message_3 fails", corrupt: true, wantCode: codes.BadRequest},
			{name: "responder sends message_4", message4: true, wantCode: codes.BadRequest},
			{name: "context not added", occupy: true, wantCode: codes.InternalServerError},
			{name: "OSCORE fails", corruptOSCORE: true, wantCode: codes.BadRequest},
		} {
			t.Run(tr.name+" "+test.name, func(t *testing.T) {
				ctx := testContext(t)
				srv, router := newServer(t, edhoccoap.ResponderConfig{
					Config:   config(responderPeer, initiatorPeer, edhoc.Suite2),
					Message4: test.message4,
				})
				// OSCORE error responses are off unless the OSCORE request is
				// to fail: the EDHOC error message is sent anyway (RFC 9668,
				// Section 3.3.1).
				cc, prepare := tr.start(t, router, srv.processor, test.corruptOSCORE)

				initiator, err := edhoc.NewInitiator(config(initiatorPeer, responderPeer, edhoc.Suite2), []byte{0x37})
				require.NoError(t, err)
				defer initiator.Close()
				msg1, err := initiator.WriteMessage1()
				require.NoError(t, err)
				resp, err := cc.Post(ctx, edhoccoap.Path, message.AppCIDEDHOCCBORSeq, bytes.NewReader(append([]byte{0xf5}, msg1...)))
				require.NoError(t, err)
				require.Equal(t, codes.Changed, resp.Code())
				msg2, err := resp.ReadBody()
				require.NoError(t, err)
				_, err = initiator.ReadMessage2(ctx, msg2)
				require.NoError(t, err)
				msg3, err := initiator.WriteMessage3()
				require.NoError(t, err)
				session, err := initiator.Session()
				require.NoError(t, err)
				params, err := session.OSCORE()
				require.NoError(t, err)
				clientContext, err := oscore.NewContext(oscore.ContextConfig{
					MasterSecret:                 params.MasterSecret,
					MasterSalt:                   params.MasterSalt,
					SenderID:                     params.SenderID,
					RecipientID:                  params.RecipientID,
					UnsafeVolatileSenderSequence: true,
					AcceptReplayStateLoss:        true,
				})
				require.NoError(t, err)
				if test.corrupt {
					msg3[len(msg3)-1] ^= 1
				}
				if test.occupy {
					occupant, occupantErr := oscore.NewContext(oscore.ContextConfig{
						MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						SenderID:                     []byte{0x01},
						RecipientID:                  params.SenderID,
						UnsafeVolatileSenderSequence: true,
						AcceptReplayStateLoss:        true,
					})
					require.NoError(t, occupantErr)
					require.NoError(t, srv.processor.AddContext(occupant))
				}

				protected, exchange, err := clientContext.ProtectRequest(message.Message{
					Code:    codes.GET,
					Token:   message.Token{0x21},
					Options: message.Options{{ID: message.URIPath, Value: []byte("resource")}},
				})
				require.NoError(t, err)
				if test.corruptOSCORE {
					protected.Payload[len(protected.Payload)-1] ^= 1
				}
				req := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(req)
				req.SetCode(protected.Code)
				req.SetToken(protected.Token)
				prepare(req)
				req.ResetOptionsTo(protected.Options.Add(message.Option{ID: message.EDHOC}))
				req.SetBody(bytes.NewReader(append(append([]byte(nil), msg3...), protected.Payload...)))
				resp, err = cc.Do(req)
				require.NoError(t, err)
				serverContexts, _ := srv.sessions.get()
				if test.want == "" {
					require.Equal(t, test.wantCode, resp.Code())
					require.False(t, resp.HasOption(message.OSCORE))
					if test.corruptOSCORE {
						// The session completed: its context stays for the
						// next request.
						require.Len(t, serverContexts, 1)
						require.True(t, srv.processor.HasRecipientID(clientContext.SenderID()))
						return
					}
					require.Empty(t, serverContexts)
					if test.occupy {
						// message_3 was processed: no error message follows
						// (RFC 9528, Section 5.1).
						require.False(t, resp.HasOption(message.ContentFormat))
						body, bodyErr := resp.ReadBody()
						require.NoError(t, bodyErr)
						require.Empty(t, body)
						return
					}
					format, formatErr := resp.ContentFormat()
					require.NoError(t, formatErr)
					require.Equal(t, message.AppEDHOCCBORSeq, format)
					body, bodyErr := resp.ReadBody()
					require.NoError(t, bodyErr)
					require.Equal(t, byte(edhoc.ErrCodeUnspecified), body[0], "EDHOC error message with ERR_CODE 1")
					require.Empty(t, serverContexts)
					return
				}
				require.Len(t, serverContexts, 1)
				body, err := resp.ReadBody()
				require.NoError(t, err)
				plaintext, err := clientContext.UnprotectResponse(message.Message{
					Code: resp.Code(), Token: resp.Token(), Options: resp.Options(), Payload: body,
				}, exchange)
				require.NoError(t, err)
				require.Equal(t, codes.Content, plaintext.Code)
				require.Equal(t, fmt.Sprintf("%s kid=%x", test.want, clientContext.SenderID()), string(plaintext.Payload))
			})
		}
	}
}

// TestInitiateNotEDHOCResponse: an error response without an EDHOC error
// message is reported with its code.
func TestInitiateNotEDHOCResponse(t *testing.T) {
	ctx := testContext(t)
	router := mux.NewRouter()
	require.NoError(t, router.Handle(edhoccoap.Path, mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if err := w.SetResponse(codes.MethodNotAllowed, message.TextPlain, bytes.NewReader([]byte("no"))); err != nil {
			t.Errorf("set response: %v", err)
		}
	})))
	serverProcessor, clientProcessor := newProcessor(t), newProcessor(t)
	cc := startUDP(t, router, serverProcessor)(clientProcessor)
	initiatorPeer, responderPeer := newPeer(t, ecdh.P256(), 1), newPeer(t, ecdh.P256(), 2)
	_, err := edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
		Debug:     edhoccoap.DebugLog(t, "initiator"),
		Config:    config(initiatorPeer, responderPeer, edhoc.Suite2),
		Processor: clientProcessor,
	})
	require.ErrorContains(t, err, codes.MethodNotAllowed.String())
}
