package observation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/stretchr/testify/require"
)

type ownershipClient struct{}

func (*ownershipClient) Context() context.Context         { return context.Background() }
func (*ownershipClient) WriteMessage(*pool.Message) error { return nil }
func (*ownershipClient) ReleaseMessage(msg *pool.Message) { msg.Reset() }
func (*ownershipClient) AcquireMessage(ctx context.Context) *pool.Message {
	return pool.NewMessage(ctx)
}

type endpointOwnershipClient struct {
	*ownershipClient
	remoteAddr net.Addr
}

type observationWriteClient struct {
	ownershipClient
	write func(*pool.Message) error
}

func (c *observationWriteClient) WriteMessage(msg *pool.Message) error {
	if c.write != nil {
		return c.write(msg)
	}
	return nil
}

func (c *endpointOwnershipClient) RemoteAddr() net.Addr {
	return c.remoteAddr
}

// requestTags returns the values of the Request-Tag options in options.
func requestTags(options message.Options) [][]byte {
	var tags [][]byte
	for _, option := range options {
		if option.ID == message.RequestTag {
			tags = append(tags, bytes.Clone(option.Value))
		}
	}
	return tags
}

// A FETCH observation is registered with one Request-Tag, its own or a
// generated one, which the request kept for continuations carries too. A
// generated tag is not left in the caller's request, and Cancel repeats it,
// as the registration's other options but ETag (RFC 7641 section 3.6); the
// options a transport's prepare adds, a Request-Tag included, stay in the
// caller's request and are not repeated.
func TestFetchObservationAddsAndRetainsRequestTag(t *testing.T) {
	for _, test := range []struct {
		name    string
		callers []byte
		prepare func(req *pool.Message) error
		// prepared is the Request-Tag that prepare sets, if any.
		prepared []byte
	}{
		{name: "generated tag"},
		{name: "caller's tag", callers: []byte("caller")},
		{
			name: "generated tag with prepared options",
			prepare: func(req *pool.Message) error {
				req.SetOptionUint32(message.QBlock2, 0x0e)
				return nil
			},
		},
		{
			name: "tag set by prepare",
			prepare: func(req *pool.Message) error {
				req.SetOptionUint32(message.QBlock2, 0x0e)
				return req.SetRequestTag([]byte("qblock"))
			},
			prepared: []byte("qblock"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := new(observationWriteClient)
			deregistrations := make(chan message.Options, 1)
			handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
				options, err := req.Options().Clone()
				if err != nil {
					return nil, err
				}
				deregistrations <- options
				resp := pool.NewMessage(req.Context())
				resp.SetCode(codes.Content)
				resp.SetToken(req.Token())
				return resp, nil
			})
			var sent message.Options
			cc.write = func(request *pool.Message) error {
				var err error
				sent, err = request.Options().Clone()
				if err != nil {
					return err
				}
				response := pool.NewMessage(context.Background())
				response.SetCode(codes.Content)
				response.SetToken(request.Token())
				response.SetObserve(0)
				require.True(t, handler.HandleNotification(response))
				return nil
			}

			req := pool.NewMessage(context.Background())
			req.SetCode(codes.FETCH)
			req.SetToken(message.Token("fetch"))
			req.SetObserve(0)
			require.NoError(t, req.SetPath("/records"))
			req.SetBody(bytes.NewReader([]byte("selector")))
			if test.callers != nil {
				require.NoError(t, req.SetRequestTag(test.callers))
			}

			obs, err := handler.NewObservationWithPrepare(req, test.prepare, func(response *pool.Message) {
				cc.ReleaseMessage(response)
			})
			require.NoError(t, err)

			sentTags := requestTags(sent)
			require.Len(t, sentTags, 1, "the registration is sent with one Request-Tag")
			sentTag := sentTags[0]
			switch {
			case test.prepared != nil:
				require.Equal(t, test.prepared, sentTag, "no tag is generated beside the one prepare set")
				require.Equal(t, [][]byte{test.prepared}, requestTags(req.Options()), "prepared options stay in the request")
			case test.callers != nil:
				require.Equal(t, test.callers, sentTag)
				require.Equal(t, [][]byte{test.callers}, requestTags(req.Options()))
			default:
				require.Len(t, sentTag, message.MaxTokenSize)
				require.Empty(t, requestTags(req.Options()), "a generated tag is not left in the caller's request")
			}
			require.Equal(t, test.prepare != nil, req.HasOption(message.QBlock2), "prepared options stay in the request")
			require.Equal(t, [][]byte{sentTag}, requestTags(obs.Request().Options), "continuations carry the tag of the registration")

			require.NoError(t, obs.Cancel(t.Context()))
			deregistration := <-deregistrations
			observe, err := deregistration.Observe()
			require.NoError(t, err)
			require.Equal(t, uint32(1), observe)
			require.False(t, deregistration.HasOption(message.QBlock2), "Cancel does not repeat prepared options")
			if test.prepared != nil {
				require.Empty(t, requestTags(deregistration), "Cancel does not repeat a tag that prepare set")
				return
			}
			require.Equal(t, [][]byte{sentTag}, requestTags(deregistration), "Cancel repeats the Request-Tag of the registration")
		})
	}
}

func TestNotificationCleanupUsesMetadataBeforeCallback(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(map[bool]string{false: "notification", true: "terminal"}[terminal], func(t *testing.T) {
			cc := new(ownershipClient)
			handler := NewHandler(cc, nil, nil)
			token := message.Token("observe")
			called := 0
			observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
				func(response *pool.Message) {
					called++
					cc.ReleaseMessage(response)
					if terminal {
						response.SetObserve(123)
					}
				}, make(chan respObservationMessage, 1))
			_, loaded := handler.observations.LoadOrStore(string(token), observation)
			require.False(t, loaded)
			response := pool.NewMessage(context.Background())
			response.SetCode(codes.Content)
			response.SetToken(token)
			if !terminal {
				response.SetObserve(1)
			}
			require.True(t, handler.HandleNotification(response))
			require.Equal(t, 1, called)
			require.Equal(t, terminal, observation.Canceled())
		})
	}
}

func TestForgetObservationRemovesLocalRegistration(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	require.True(t, handler.ForgetObservation(token))
	require.True(t, observation.Canceled())
	require.False(t, handler.ForgetObservation(token))
}

// cleanUp commits by clearing the active flag before it removes the
// registration. A concurrent caller that loses that race (for example
// NewObservation handling a response without Observe, RFC 7641 §3.2) returns
// before the removal, so Canceled must already report the committed cleanup.
func TestCanceledReportsCommittedCleanupBeforeRemoval(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)
	require.False(t, observation.Canceled())

	require.True(t, observation.active.CompareAndSwap(true, false))
	_, registered := handler.observations.Load(string(token))
	require.True(t, registered)
	require.True(t, observation.Canceled())
	require.False(t, observation.cleanUp(), "the losing cleanup must not report removal")
}

// A cleanup committed while Canceled looks the observation up is reported:
// Canceled checks the active flag again after the lookup.
func TestCanceledReportsCleanupCommittedDuringLookup(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	// Commit a cleanup after Canceled has seen the observation active and
	// before it looks the observation up, which still finds it registered.
	handler.beforeCanceledLookup = func() {
		require.True(t, observation.active.CompareAndSwap(true, false))
	}
	require.True(t, observation.Canceled(), "a cleanup committed during the lookup was reported as active")
	_, registered := handler.observations.Load(string(token))
	require.True(t, registered)
}

func TestHandleNotificationOrNextForwardsUnmatchedMessages(t *testing.T) {
	cc := new(ownershipClient)
	nextCalled := false
	handler := NewHandler(cc, func(*responsewriter.ResponseWriter[*ownershipClient], *pool.Message) {
		nextCalled = true
	}, nil)
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(message.Token("unknown"))
	writer := responsewriter.New(pool.NewMessage(context.Background()), cc)

	require.False(t, handler.HandleNotificationOrNext(writer, response))
	require.True(t, nextCalled, "unmatched messages must reach the next handler")
}

func TestHandleNotificationOrNextMatchesActiveObservation(t *testing.T) {
	cc := new(ownershipClient)
	nextCalled := false
	callbacks := 0
	handler := NewHandler(cc, func(*responsewriter.ResponseWriter[*ownershipClient], *pool.Message) {
		nextCalled = true
	}, nil)
	token := message.Token("observe")
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) { callbacks++ }, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)
	response := pool.NewMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.SetObserve(1)
	writerMessage := pool.NewMessage(context.Background())
	defer cc.ReleaseMessage(writerMessage)
	writer := responsewriter.New(writerMessage, cc)

	require.True(t, handler.HandleNotificationOrNext(writer, response))
	require.Equal(t, 1, callbacks)
	require.False(t, nextCalled, "matched notifications must not reach the next handler")
}

func TestHandleNotificationOrNextForwardsRequestWithoutEndingObservation(t *testing.T) {
	cc := new(ownershipClient)
	nextCalled := false
	callbacks := 0
	handler := NewHandler(cc, func(*responsewriter.ResponseWriter[*ownershipClient], *pool.Message) {
		nextCalled = true
	}, nil)
	token := message.Token("observe")
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) { callbacks++ }, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Acknowledgement)
	request.SetToken(token)
	request.SetOptionUint32(message.Block2, 1)
	writer := responsewriter.New(pool.NewMessage(context.Background()), cc)

	require.False(t, handler.HandleNotificationOrNext(writer, request))
	require.True(t, nextCalled, "non-response messages must reach the next handler")
	require.Zero(t, callbacks)
	require.False(t, observation.Canceled(), "a request must not terminate the active observation")
}

func TestHandleNotificationFromChecksPeerAndLogsBeforeOwnershipTransfer(t *testing.T) {
	peerA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	peerB := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 5683}
	cc := &endpointOwnershipClient{ownershipClient: new(ownershipClient), remoteAddr: peerA}
	var logs []string
	handler := NewHandler[*endpointOwnershipClient](cc, nil, nil)
	handler.SetDebug(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	token := message.Token("endpoint")
	callbacks := 0
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(response *pool.Message) {
			callbacks++
			cc.ReleaseMessage(response)
		}, make(chan respObservationMessage, 1))
	observation.peerEndpoint = peerA.String()
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetMessageID(77)
	response.SetToken(token)
	response.SetObserve(1)
	require.False(t, handler.HandleNotificationFrom(response, peerB))
	require.Zero(t, callbacks)

	require.True(t, handler.HandleNotificationFrom(response, peerA))
	require.Equal(t, 1, callbacks)
	require.Contains(t, logs[len(logs)-1], fmt.Sprintf("matched=true code=%v mid=%d token=%x", codes.Content, 77, token))
}

func TestHandleNotificationFromRequiresKnownMatchingPeer(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	tests := []struct {
		name        string
		storedPeer  string
		remoteAddr  net.Addr
		wantHandled bool
	}{
		{
			name:        "matching endpoint",
			storedPeer:  peer.String(),
			remoteAddr:  peer,
			wantHandled: true,
		},
		{
			name:       "unknown endpoint and remote address",
			remoteAddr: peer,
		},
		{
			name: "unknown endpoint and nil remote address",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := &endpointOwnershipClient{ownershipClient: new(ownershipClient), remoteAddr: peer}
			handler := NewHandler[*endpointOwnershipClient](cc, nil, nil)
			token := message.Token("endpoint-policy")
			callbacks := 0
			observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
				func(response *pool.Message) {
					callbacks++
					cc.ReleaseMessage(response)
				}, make(chan respObservationMessage, 1))
			observation.peerEndpoint = test.storedPeer
			_, loaded := handler.observations.LoadOrStore(string(token), observation)
			require.False(t, loaded)

			response := pool.NewMessage(context.Background())
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetObserve(1)
			handled := handler.HandleNotificationFrom(response, test.remoteAddr)
			if !handled {
				cc.ReleaseMessage(response)
			}

			require.Equal(t, test.wantHandled, handled)
			if test.wantHandled {
				require.Equal(t, 1, callbacks)
			} else {
				require.Zero(t, callbacks)
			}
		})
	}
}

func TestHandleNotificationWithoutPeerEndpointRemainsAvailable(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("endpoint-unavailable")
	callbacks := 0
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(response *pool.Message) {
			callbacks++
			cc.ReleaseMessage(response)
		}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.SetObserve(1)

	require.True(t, handler.HandleNotification(response))
	require.Equal(t, 1, callbacks)
}

func TestHandleNotificationDebugDoesNotReadMessageReleasedConcurrently(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	cc := &endpointOwnershipClient{ownershipClient: new(ownershipClient), remoteAddr: peer}
	var logs []string
	handler := NewHandler[*endpointOwnershipClient](cc, nil, nil)
	handler.SetDebug(func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})

	for i := range 100 {
		token := message.Token(fmt.Sprintf("observe-%d", i))
		releaseMessage := make(chan struct{})
		released := make(chan struct{})
		observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
			func(response *pool.Message) {
				go func() {
					<-releaseMessage
					runtime.Gosched()
					cc.ReleaseMessage(response)
					close(released)
				}()
				close(releaseMessage)
			}, make(chan respObservationMessage, 1))
		observation.peerEndpoint = peer.String()
		_, loaded := handler.observations.LoadOrStore(string(token), observation)
		require.False(t, loaded)

		response := pool.NewMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetMessageID(int32(i))
		response.SetToken(token)
		response.SetObserve(1)
		require.True(t, handler.HandleNotificationFrom(response, peer))
		<-released
		require.Contains(t, logs[len(logs)-1],
			fmt.Sprintf("matched=true code=%v mid=%d token=%x", codes.Content, i, token))
		handler.removeObservation(string(token), observation)
	}
}

func TestNotificationRacingObservationCancellation(t *testing.T) {
	for range 100 {
		cc := new(ownershipClient)
		var callbacks, forwarded atomic.Int32
		handler := NewHandler(cc, func(*responsewriter.ResponseWriter[*ownershipClient], *pool.Message) {
			forwarded.Add(1)
		}, nil)
		token := message.Token("observe")
		observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
			func(*pool.Message) { callbacks.Add(1) }, make(chan respObservationMessage, 1))
		_, loaded := handler.observations.LoadOrStore(string(token), observation)
		require.False(t, loaded)

		response := pool.NewMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetToken(token)
		response.SetObserve(1)
		writer := responsewriter.New(pool.NewMessage(context.Background()), cc)
		start := make(chan struct{})
		matched := make(chan bool, 1)
		cancelled := make(chan bool, 1)
		go func() {
			<-start
			matched <- handler.HandleNotificationOrNext(writer, response)
		}()
		go func() {
			<-start
			cancelled <- handler.ForgetObservation(token)
		}()
		close(start)

		require.True(t, <-cancelled)
		wasMatched := <-matched
		require.Equal(t, wasMatched, callbacks.Load() == 1)
		require.Equal(t, !wasMatched, forwarded.Load() == 1)
	}
}

func TestCancellationAllowsAdmittedNotificationToFinish(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	callbacks := atomic.Int32{}
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {
			callbacks.Add(1)
			close(callbackStarted)
			<-releaseCallback
		}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.SetObserve(1)
	notificationDone := make(chan bool, 1)
	go func() { notificationDone <- handler.HandleNotification(response) }()
	<-callbackStarted

	cancellationDone := make(chan bool, 1)
	go func() { cancellationDone <- handler.ForgetObservation(token) }()
	require.True(t, <-cancellationDone)
	require.False(t, handler.HandleNotification(response), "cancellation must prevent new notification delivery")
	close(releaseCallback)
	require.True(t, <-notificationDone)
	require.Equal(t, int32(1), callbacks.Load(), "only the notification admitted before cancellation may run")
}

func TestFailedObservationRegistrationDoesNotRemoveExistingObservation(t *testing.T) {
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	existing := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	_, loaded := handler.observations.LoadOrStore(string(token), existing)
	require.False(t, loaded)

	failed := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	require.False(t, failed.cleanUp())
	current, ok := handler.GetObservationByToken(token)
	require.True(t, ok)
	require.Same(t, existing, current)
}

type registrationClient struct {
	ownershipClient
	write func(*pool.Message) error
}

func (c *registrationClient) WriteMessage(req *pool.Message) error {
	return c.write(req)
}

func newRegistrationRequest(ctx context.Context, token message.Token) *pool.Message {
	req := pool.NewMessage(ctx)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetObserve(0)
	return req
}

func newRegistrationResponse(token message.Token, code codes.Code, observe bool) *pool.Message {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(code)
	resp.SetToken(token)
	if observe {
		resp.SetObserve(1)
	}
	return resp
}

func TestRefusedObservationRegistrationDoesNotInvokeCallback(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%t", observe), func(t *testing.T) {
			token := message.Token("refused")
			cc := &registrationClient{}
			handler := newRegistrationHandler(cc)
			cc.write = func(*pool.Message) error {
				require.True(t, handler.HandleNotification(newRegistrationResponse(token, codes.NotFound, observe)))
				return nil
			}
			var callbacks atomic.Int32
			o, err := handler.NewObservation(newRegistrationRequest(context.Background(), token), func(*pool.Message) {
				callbacks.Add(1)
			})
			require.Error(t, err)
			require.Nil(t, o)
			require.Zero(t, callbacks.Load(), "callback must not run for a refused registration")
			_, ok := handler.GetObservationByToken(token)
			require.False(t, ok)
			require.False(t, handler.HandleNotification(newRegistrationResponse(token, codes.Content, true)))
			require.Zero(t, callbacks.Load())
		})
	}
}

func TestObservationRegistrationResultMatchesCallbackDelivery(t *testing.T) {
	for range 200 {
		token := message.Token("racing")
		cc := &registrationClient{}
		handler := newRegistrationHandler(cc)
		delivered := make(chan struct{})
		cc.write = func(*pool.Message) error {
			go func() {
				defer close(delivered)
				handler.HandleNotification(newRegistrationResponse(token, codes.Content, true))
			}()
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var callbacks atomic.Int32
		o, err := handler.NewObservation(newRegistrationRequest(ctx, token), func(*pool.Message) {
			callbacks.Add(1)
		})
		<-delivered
		if err != nil {
			require.Nil(t, o)
			require.Zero(t, callbacks.Load(), "callback must not run when registration failed")
			continue
		}
		require.NotNil(t, o)
		require.Equal(t, int32(1), callbacks.Load())
	}
}

// The registration response and the end of the request context are both
// ready when register waits: whichever wins, the result matches the callback.
// When the response decided the registration first, NewObservation reports it,
// also if its wait ended with the context.
func TestObservationRegistrationReportsAResponseThatWonTheRace(t *testing.T) {
	for range 32 {
		token := message.Token("racing")
		cc := &registrationClient{}
		handler := newRegistrationHandler(cc)
		ctx, cancel := context.WithCancel(context.Background())
		cc.write = func(*pool.Message) error {
			handler.HandleNotification(newRegistrationResponse(token, codes.Content, true))
			cancel()
			return nil
		}
		var callbacks atomic.Int32
		o, err := handler.NewObservation(newRegistrationRequest(ctx, token), func(*pool.Message) {
			callbacks.Add(1)
		})
		require.NoError(t, err)
		require.NotNil(t, o)
		require.Equal(t, int32(1), callbacks.Load())
		cancel()
	}
}

// newRegistrationHandler returns a handler whose deregistration of a given-up
// registration gets no response.
func newRegistrationHandler(cc *registrationClient) *Handler[*registrationClient] {
	return NewHandler(cc, nil, func(*pool.Message) (*pool.Message, error) {
		return nil, errors.New("no response")
	})
}

type closedOwnershipClient struct{ ownershipClient }

func (*closedOwnershipClient) Context() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestFailedCancelCanBeRepeated(t *testing.T) {
	token := message.Token("observe")
	var deregistrations []*pool.Message
	var doErr error
	do := func(req *pool.Message) (*pool.Message, error) {
		if doErr != nil {
			return nil, doErr
		}
		sent := pool.NewMessage(req.Context())
		require.NoError(t, req.Clone(sent))
		deregistrations = append(deregistrations, sent)
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		return resp, nil
	}
	handler := NewHandler(new(ownershipClient), nil, do)
	newStored := func() *Observation[*ownershipClient] {
		o := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
			func(*pool.Message) {}, make(chan respObservationMessage, 1))
		_, loaded := handler.observations.LoadOrStore(string(token), o)
		require.False(t, loaded)
		return o
	}

	observation := newStored()
	doErr = context.DeadlineExceeded
	require.ErrorIs(t, observation.Cancel(context.Background()), context.DeadlineExceeded)
	require.True(t, observation.Canceled())
	require.ErrorIs(t, observation.Cancel(context.Background()), context.DeadlineExceeded)
	require.Empty(t, deregistrations)

	doErr = nil
	require.NoError(t, observation.Cancel(context.Background()))
	require.Len(t, deregistrations, 1)
	observe, err := deregistrations[0].Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
	require.Equal(t, token, deregistrations[0].Token())
	require.NoError(t, observation.Cancel(context.Background()))
	require.Len(t, deregistrations, 1)

	doErr = context.DeadlineExceeded
	ended := newStored()
	require.ErrorIs(t, ended.Cancel(context.Background()), context.DeadlineExceeded)
	successor := newStored()
	doErr = nil
	require.NoError(t, ended.Cancel(context.Background()))
	require.Len(t, deregistrations, 1)
	require.False(t, successor.Canceled())

	closedHandler := NewHandler(new(closedOwnershipClient), nil, func(*pool.Message) (*pool.Message, error) {
		return nil, context.Canceled
	})
	closed := newObservation(message.Message{Code: codes.GET, Token: token}, closedHandler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	closedHandler.observations.Store(string(token), closed)
	require.ErrorIs(t, closed.Cancel(context.Background()), context.Canceled)
	require.NoError(t, closed.Cancel(context.Background()))
}

func TestCancelRejectedByUnprotectedOSCOREErrorCanBeRepeated(t *testing.T) {
	token := message.Token("observe")
	var respCode codes.Code
	var markResp func(context.Context) context.Context
	sent := 0
	handler := NewHandler(new(ownershipClient), nil, func(req *pool.Message) (*pool.Message, error) {
		sent++
		resp := pool.NewMessage(context.Background())
		resp.SetCode(respCode)
		resp.SetToken(req.Token())
		if markResp != nil {
			resp.SetContext(markResp(resp.Context()))
		}
		return resp, nil
	})
	newStored := func() *Observation[*ownershipClient] {
		o := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
			func(*pool.Message) {}, make(chan respObservationMessage, 1))
		_, loaded := handler.observations.LoadOrStore(string(token), o)
		require.False(t, loaded)
		return o
	}

	for _, mark := range []func(context.Context) context.Context{
		oscore.ContextWithUnprotectedProcessingError,
		oscore.ContextWithUnprotectedProxyError,
	} {
		sent = 0
		observation := newStored()
		respCode, markResp = codes.Unauthorized, mark
		require.Error(t, observation.Cancel(context.Background()))
		respCode, markResp = codes.Content, nil
		require.NoError(t, observation.Cancel(context.Background()))
		require.Equal(t, 2, sent)
		require.NoError(t, observation.Cancel(context.Background()))
		require.Equal(t, 2, sent)
	}

	// An error response from the origin server still deregisters (RFC 7641 section 4.1).
	sent = 0
	observation := newStored()
	respCode, markResp = codes.NotFound, nil
	require.Error(t, observation.Cancel(context.Background()))
	require.NoError(t, observation.Cancel(context.Background()))
	require.Equal(t, 1, sent)
}

// While Cancel repeats a failed deregistration, its token stays reserved, as
// it is while the first Cancel deregisters (see
// TestCancelHoldsTokenWhileDeregistering): a registration with the same token
// cannot start, so the repeated deregistration cannot end it at the server.
// A repeat that fails again stays repeatable. The token is free afterwards.
func TestRepeatedCancelReservesToken(t *testing.T) {
	token := message.Token("observe")
	var handler *Handler[*ownershipClient]
	fail := true
	sent := 0
	handler = NewHandler(new(ownershipClient), nil, func(req *pool.Message) (*pool.Message, error) {
		sent++
		if fail {
			return nil, context.DeadlineExceeded
		}
		_, ok := handler.GetObservationByToken(token)
		require.False(t, ok, "a reserved token has no active observation")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		o, err := handler.NewObservation(newRegistrationRequest(ctx, token), func(*pool.Message) {})
		require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)
		require.Nil(t, o)
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		return resp, nil
	})
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	handler.observations.Store(string(token), observation)

	require.ErrorIs(t, observation.Cancel(context.Background()), context.DeadlineExceeded)
	require.False(t, handler.Observing())
	// A repeat that fails again is remembered, and the token is released.
	require.ErrorIs(t, observation.Cancel(context.Background()), context.DeadlineExceeded)
	require.False(t, handler.Observing())
	fail = false
	require.NoError(t, observation.Cancel(context.Background()))
	require.Equal(t, 3, sent)
	require.False(t, handler.Observing())
	require.NoError(t, observation.Cancel(context.Background()))
	require.Equal(t, 3, sent)
}

// Concurrent Cancel calls never lose a failed deregistration: whichever call
// fails last, a later Cancel still repeats it. This is a stress test; the
// window between the release of the token and the mark of the failure is
// covered deterministically by TestFailureMarkedAfterTokenRelease.
func TestConcurrentFailedCancelsStayRepeatable(t *testing.T) {
	token := message.Token("observe")
	for range 200 {
		var fail atomic.Bool
		fail.Store(true)
		var sent atomic.Int32
		handler := NewHandler(new(ownershipClient), nil, func(req *pool.Message) (*pool.Message, error) {
			sent.Add(1)
			if fail.Load() {
				runtime.Gosched()
				return nil, context.DeadlineExceeded
			}
			resp := pool.NewMessage(req.Context())
			resp.SetCode(codes.Content)
			resp.SetToken(req.Token())
			return resp, nil
		})
		observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
			func(*pool.Message) {}, make(chan respObservationMessage, 1))
		handler.observations.Store(string(token), observation)
		require.Error(t, observation.Cancel(context.Background()))

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = observation.Cancel(context.Background())
			}()
		}
		wg.Wait()
		require.False(t, handler.Observing())

		fail.Store(false)
		before := sent.Load()
		require.NoError(t, observation.Cancel(context.Background()))
		require.Equal(t, before+1, sent.Load(), "the failed deregistration must be repeated")
	}
}

type associationAddr struct{}

func (associationAddr) Network() string { return "dtls" }
func (associationAddr) String() string  { return "association" }

// With SetPeerEndpoint, an observation records the identity it returns, not
// the RemoteAddr of the connection, and accepts a notification only from that
// identity: a DTLS connection keeps its observations when its peer address
// changes.
func TestHandleNotificationFromUsesPeerEndpoint(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	cc := &endpointOwnershipClient{ownershipClient: new(ownershipClient), remoteAddr: peer}
	handler := NewHandler[*endpointOwnershipClient](cc, nil, nil)
	require.Equal(t, peer, handler.registrationPeer(), "without SetPeerEndpoint the identity is RemoteAddr")
	handler.SetPeerEndpoint(func() net.Addr { return associationAddr{} })
	require.Equal(t, associationAddr{}, handler.registrationPeer())

	token := message.Token("association")
	callbacks := 0
	observation := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(response *pool.Message) {
			callbacks++
			cc.ReleaseMessage(response)
		}, make(chan respObservationMessage, 1))
	observation.peerEndpoint = handler.registrationPeer().String()
	_, loaded := handler.observations.LoadOrStore(string(token), observation)
	require.False(t, loaded)

	notification := func() *pool.Message {
		response := pool.NewMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetType(message.NonConfirmable)
		response.SetToken(token)
		response.SetObserve(2)
		return response
	}
	// The address of the connection is not the identity of its observations.
	require.False(t, handler.HandleNotificationFrom(notification(), peer))
	require.Zero(t, callbacks)
	require.True(t, handler.HandleNotificationFrom(notification(), associationAddr{}))
	require.Equal(t, 1, callbacks)
}
