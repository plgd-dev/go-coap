package blockwise

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

const (
	tokenlessObservationResponseSize = 3 * testBlock1Size
	tokenlessObservationNotified     = "observed"
)

// tokenlessObservationServer serves GET requests of the Block2 transfers in
// the tokenless observation tests. The handler runs synchronously in Handle,
// on the goroutine of the test; the counters are atomic anyway, so that they
// stay race free if a test starts handling requests concurrently.
type tokenlessObservationServer struct {
	r *block1Receiver
	// version is the byte that the representation is made of.
	version atomic.Uint32
	// calls counts the requests the handler built the representation for.
	calls atomic.Int32
	// declineObserve makes the handler answer an Observe registration with
	// the representation and without Observe (RFC 7641 section 4.1).
	declineObserve bool
}

func newTokenlessObservationServer(t *testing.T) *tokenlessObservationServer {
	s := &tokenlessObservationServer{r: newBlock1Receiver(t, time.Minute)}
	s.version.Store('A')
	return s
}

func (s *tokenlessObservationServer) representation() []byte {
	return bytes.Repeat([]byte{byte(s.version.Load())}, tokenlessObservationResponseSize)
}

func (s *tokenlessObservationServer) handle(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
	t := s.r.t
	if req.HasOption(message.Observe) && !s.declineObserve {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(tokenlessObservationNotified))))
		w.Message().SetObserve(0)
		return
	}
	s.calls.Add(1)
	require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(s.representation())))
}

type tokenlessObservationRequest struct {
	info     *oscore.RequestInfo
	path     string
	token    message.Token
	blockNum int64
	observe  bool
}

// send handles req and returns the body of the response.
func (s *tokenlessObservationServer) send(req tokenlessObservationRequest) []byte {
	t := s.r.t
	t.Helper()
	msg := s.r.cc.AcquireMessage(t.Context())
	defer s.r.cc.ReleaseMessage(msg)
	msg.SetCode(codes.GET)
	msg.SetToken(req.token)
	require.NoError(t, msg.SetPath(req.path))
	if req.info != nil {
		msg.SetContext(oscore.ContextWithRequestInfo(msg.Context(), *req.info))
	}
	if req.blockNum > 0 {
		block, err := EncodeBlockOption(SZX1024, req.blockNum, false)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, block)
	}
	if req.observe {
		msg.SetObserve(0)
	}
	w := responsewriter.New(s.r.cc.AcquireMessage(t.Context()), s.r.cc)
	defer func() { s.r.cc.ReleaseMessage(w.Message()) }()
	s.r.bw.Handle(w, msg, SZX1024, 64*1024, s.r.remote, s.handle)
	require.Equal(t, codes.Content, w.Message().Code())
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	return body
}

// observe makes the representation change and then either registers an
// observation of path with Handle, or writes a notification with
// WriteMessage, for identity info.
func (s *tokenlessObservationServer) observe(notification bool, info *oscore.RequestInfo, path string) {
	t := s.r.t
	t.Helper()
	s.version.Store('B')
	if notification {
		s.r.writeLargeMessageWithRequestInfo(codes.Content, message.Token{0x7e}, observeValue(1), []byte(tokenlessObservationNotified), info)
		return
	}
	require.Equal(t, []byte(tokenlessObservationNotified), s.send(tokenlessObservationRequest{info: info, path: path, observe: true}))
}

func block(version byte) []byte {
	return bytes.Repeat([]byte{version}, testBlock1Size)
}

var tokenlessObservationModes = []struct {
	name         string
	notification bool
}{
	{name: "registration"},
	{name: "notification", notification: true},
}

type tokenlessObservationIdentity struct {
	name string
	info *oscore.RequestInfo
}

// tokenlessObservationIdentities returns an unprotected identity and an
// OSCORE one.
func tokenlessObservationIdentities() []tokenlessObservationIdentity {
	return []tokenlessObservationIdentity{
		{name: "unprotected"},
		{name: "oscore", info: &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}},
	}
}

// An Observe registration of a resource, or a GET notification written with
// WriteMessage, drops the cached Block2 transfer of a request without a token
// for the endpoint and OSCORE identity of the registration or notification,
// so that a continuation does not combine blocks of two representations (RFC
// 7959 sections 2.4 and 2.6). The transfer of a tokenless request protected
// by OSCORE is stored under a key scoped to its OSCORE identity, and it is
// dropped as well. Transfers of another OSCORE identity, which RFC 8613
// section 3.3 tells apart by Recipient ID and ID Context, are kept, and so are
// those of unprotected requests for a protected registration or notification
// and the other way round. A registration drops only the transfers of its own
// resource; a notification, which names no resource, drops those of every
// resource.
func TestObserveInvalidatesTokenlessBlock2Transfer(t *testing.T) {
	clientA := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := &oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	clientAOtherContext := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID), IDContext: []byte("other-context"), IDContextSet: true}
	// An empty ID Context that is present differs from an absent one.
	clientAEmptyContext := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID), IDContextSet: true}
	for _, mode := range tokenlessObservationModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tt := range []struct {
				name         string
				transfer     *oscore.RequestInfo
				observer     *oscore.RequestInfo
				observedPath string
				// byRegistration and byNotification tell whether a
				// registration, or a notification, drops the transfer.
				byRegistration bool
				byNotification bool
			}{
				{name: "unprotected", byRegistration: true, byNotification: true},
				{name: "oscore", transfer: clientA, observer: clientA, byRegistration: true, byNotification: true},
				{name: "oscore another identity", transfer: clientA, observer: clientB},
				{name: "oscore another ID Context", transfer: clientA, observer: clientAOtherContext},
				{name: "oscore empty ID Context", transfer: clientA, observer: clientAEmptyContext},
				{name: "oscore without ID Context", transfer: clientAEmptyContext, observer: clientA},
				{name: "unprotected observer", transfer: clientA},
				{name: "oscore observer", observer: clientA},
				{name: "oscore another resource", transfer: clientA, observer: clientA, observedPath: "/b", byNotification: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s := newTokenlessObservationServer(t)
					observedPath := tt.observedPath
					if observedPath == "" {
						observedPath = "/a"
					}
					require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.transfer, path: "/a"}))
					s.observe(mode.notification, tt.observer, observedPath)
					continued := s.send(tokenlessObservationRequest{info: tt.transfer, path: "/a", blockNum: 1})
					invalidated := tt.byRegistration
					if mode.notification {
						invalidated = tt.byNotification
					}
					if invalidated {
						require.Equal(t, int32(2), s.calls.Load(), "the continuation must not be served from the dropped transfer")
						require.Equal(t, block('B'), continued)
						return
					}
					require.Equal(t, int32(1), s.calls.Load(), "the transfer must be kept")
					require.Equal(t, block('A'), continued)
				})
			}
		})
	}
}

// The transfer of a GET with a token is only unindexed by a registration or
// notification of the same identity: a continuation with the original token
// is still served from it, without the handler (RFC 7959 section 2.4).
func TestObserveKeepsOSCOREBlock2TransferWithToken(t *testing.T) {
	clientA := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x5c}
	for _, mode := range tokenlessObservationModes {
		t.Run(mode.name, func(t *testing.T) {
			s := newTokenlessObservationServer(t)
			require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: clientA, path: "/a", token: token}))
			s.observe(mode.notification, clientA, "/a")
			require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: clientA, path: "/a", token: token, blockNum: 1}))
			require.Equal(t, int32(1), s.calls.Load(), "the continuation must be served from the stored transfer")
		})
	}
}

// A tokenless transfer whose last block was sent to a continuation with a
// changed token is kept, completed and no longer indexed, so that a repeated
// last-block request still finds it. A registration or notification of the
// same identity drops it too, so a later tokenless continuation is not served
// from the superseded representation.
func TestObserveInvalidatesCompletedTokenlessBlock2Transfer(t *testing.T) {
	for _, mode := range tokenlessObservationModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tt := range tokenlessObservationIdentities() {
				t.Run(tt.name, func(t *testing.T) {
					s := newTokenlessObservationServer(t)
					require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a"}))
					require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", token: message.Token{0x33}, blockNum: 2}))
					require.Equal(t, int32(1), s.calls.Load(), "the last block must be served from the transfer")
					s.observe(mode.notification, tt.info, "/a")
					require.Equal(t, block('B'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", blockNum: 1}))
					require.Equal(t, int32(2), s.calls.Load(), "the continuation must not be served from the dropped transfer")
				})
			}
		})
	}
}

// A tokenless GET with Observe that the handler answers without Observe is
// stored under a key that keeps Observe. Once its last block was sent to a
// continuation with a changed token, it is no longer indexed; a registration
// of the resource with a token still drops it, so a later tokenless block
// asked for with Observe is not served from the superseded representation.
func TestRegistrationInvalidatesCompletedTokenlessDeclinedRegistration(t *testing.T) {
	for _, tt := range tokenlessObservationIdentities() {
		t.Run(tt.name, func(t *testing.T) {
			s := newTokenlessObservationServer(t)
			s.declineObserve = true
			require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", observe: true}))
			require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", token: message.Token{0x33}, blockNum: 2}))
			require.Equal(t, int32(1), s.calls.Load(), "the last block must be served from the transfer")
			s.declineObserve = false
			s.version.Store('B')
			require.Equal(t, []byte(tokenlessObservationNotified), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", token: message.Token{0x55}, observe: true}))
			s.declineObserve = true
			require.Equal(t, block('B'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", observe: true, blockNum: 1}))
			require.Equal(t, int32(2), s.calls.Load(), "the continuation must not be served from the dropped transfer")
		})
	}
}

// A tokenless GET with Observe that the handler answers without Observe is
// stored under a key that keeps Observe, scoped to the OSCORE identity. A
// notification drops that transfer too, so a later block asked for with
// Observe is not served from the superseded representation.
func TestNotificationInvalidatesTokenlessDeclinedRegistration(t *testing.T) {
	for _, tt := range tokenlessObservationIdentities() {
		t.Run(tt.name, func(t *testing.T) {
			s := newTokenlessObservationServer(t)
			s.declineObserve = true
			require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", observe: true}))
			s.observe(true, tt.info, "/a")
			require.Equal(t, block('B'), s.send(tokenlessObservationRequest{info: tt.info, path: "/a", observe: true, blockNum: 1}))
			require.Equal(t, int32(2), s.calls.Load(), "the continuation must not be served from the dropped transfer")
		})
	}
}

// Handle stores the transfer of a tokenless OSCORE request under its matching
// key scoped to the OSCORE identity of the request.
func TestTokenlessOSCOREBlock2TransferKey(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	s := newTokenlessObservationServer(t)
	require.Equal(t, block('A'), s.send(tokenlessObservationRequest{info: &clientA, path: "/a"}))

	req := s.r.cc.AcquireMessage(t.Context())
	defer s.r.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a"))
	matchingKey := getRequestMatchingKey(req, s.r.remote)
	require.Nil(t, s.r.bw.sendingMessagesCache.Load(matchingKey), "the transfer must not be stored under the unscoped key")
	require.NotNil(t, s.r.bw.sendingMessagesCache.Load(scopeExchangeKeyToIdentity(matchingKey, blockProtectionIdentityFromRequestInfo(clientA))))
}
