package observation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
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

func TestFetchObservationAddsAndRetainsRequestTag(t *testing.T) {
	for _, test := range []struct {
		name        string
		requestTag  []byte
		wantTag     []byte
		wantRequest bool
	}{
		{name: "generated tag", wantRequest: false},
		{name: "preserves supplied tag", requestTag: []byte("caller"), wantTag: []byte("caller"), wantRequest: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := new(observationWriteClient)
			handler := NewHandler[*observationWriteClient](cc, nil, nil)
			var sentTag []byte
			cc.write = func(request *pool.Message) error {
				tag, err := request.RequestTag()
				if err != nil {
					return err
				}
				sentTag = bytes.Clone(tag)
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
			if len(test.requestTag) > 0 {
				require.NoError(t, req.SetRequestTag(test.requestTag))
			}

			obs, err := handler.NewObservation(req, func(response *pool.Message) {
				cc.ReleaseMessage(response)
			})
			require.NoError(t, err)
			defer handler.ForgetObservation(req.Token())

			if len(test.requestTag) == 0 {
				require.Len(t, sentTag, message.MaxTokenSize)
				require.False(t, req.HasOption(message.RequestTag), "automatically added tag must not mutate the caller's request")
			} else {
				require.Equal(t, test.requestTag, sentTag)
				start, _, err := req.Options().Find(message.RequestTag)
				require.NoError(t, err)
				require.Equal(t, test.requestTag, req.Options()[start].Value)
			}
			var retainedTag []byte
			for _, option := range obs.Request().Options {
				if option.ID == message.RequestTag {
					retainedTag = option.Value
					break
				}
			}
			require.Equal(t, sentTag, retainedTag, "continuations must retain the tag sent with the registration")
			require.Equal(t, test.wantRequest, obs.registration.Options.HasOption(message.RequestTag), "Cancel repeats the registration as the caller made it")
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
			_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
	require.False(t, loaded)
	require.False(t, observation.Canceled())

	require.True(t, observation.active.CompareAndSwap(true, false))
	_, registered := handler.observations.Load(token.Hash())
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
	require.False(t, loaded)

	// Commit a cleanup after Canceled has seen the observation active and
	// before it looks the observation up, which still finds it registered.
	handler.beforeCanceledLookup = func() {
		require.True(t, observation.active.CompareAndSwap(true, false))
	}
	require.True(t, observation.Canceled(), "a cleanup committed during the lookup was reported as active")
	_, registered := handler.observations.Load(token.Hash())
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
			_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
		_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
		handler.removeObservation(token.Hash(), observation)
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
		_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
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
	_, loaded := handler.observations.LoadOrStore(token.Hash(), existing)
	require.False(t, loaded)

	failed := newObservation(message.Message{Code: codes.GET, Token: token}, handler,
		func(*pool.Message) {}, make(chan respObservationMessage, 1))
	require.False(t, failed.cleanUp())
	current, ok := handler.GetObservation(token.Hash())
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
			_, ok := handler.GetObservation(token.Hash())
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
