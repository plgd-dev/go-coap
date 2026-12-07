package observation

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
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

func (c *endpointOwnershipClient) RemoteAddr() net.Addr {
	return c.remoteAddr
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
		_, loaded := handler.observations.LoadOrStore(token.Hash(), o)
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
	closedHandler.observations.Store(token.Hash(), closed)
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
		_, loaded := handler.observations.LoadOrStore(token.Hash(), o)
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
