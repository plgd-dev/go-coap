package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// heldWriteSession holds every write until resume is closed.
type heldWriteSession struct {
	*recordingSession
	started chan struct{}
	resume  chan struct{}
}

func (s *heldWriteSession) WriteMessage(req *pool.Message) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.resume
	return s.recordingSession.WriteMessage(req)
}

func marshalForProcess(t *testing.T, typ message.Type, code codes.Code, mid int32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(code)
	m.SetMessageID(mid)
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// The CoAP ping reply and the library's message ID handlers run on the read
// path, which UDP server connections share, but are not active handlers, so
// stopping received message processing does not wait for them. Counted as
// active handlers, they would defer the OnClose callbacks of a closing
// connection although no handler of the user runs. Callbacks they run through runReceivedMessageHandler,
// such as those passed to AsyncPing (keepalive's and Client.Ping's included),
// still count.
func TestReadPathLibraryWorkIsNotAnActiveHandler(t *testing.T) {
	newConn := func(t *testing.T) (*Conn, *heldWriteSession, func()) {
		session := &heldWriteSession{
			recordingSession: newRecordingSession(),
			started:          make(chan struct{}, 1),
			resume:           make(chan struct{}),
		}
		t.Cleanup(func() { _ = session.Close() })
		resume := sync.OnceFunc(func() { close(session.resume) })
		t.Cleanup(resume)
		cfg := DefaultConfig
		cfg.Errors = func(error) {}
		return NewConnWithOpts(session, &cfg), session, resume
	}
	requireStopsWithoutActiveHandler := func(t *testing.T, cc *Conn) {
		t.Helper()
		var calledBeforeReturn bool
		cc.StopReceivedMessageProcessingAndThen(func() { calledBeforeReturn = true })
		require.True(t, calledBeforeReturn, "library work on the read path counted as an active handler")
	}

	t.Run("ping-reply", func(t *testing.T) {
		cc, session, resume := newConn(t)
		processed := make(chan error, 1)
		datagram := marshalForProcess(t, message.Confirmable, codes.Empty, 7)
		go func() { processed <- cc.Process(nil, datagram) }()
		select {
		case <-session.started: // the Reset answering the ping is being written
		case <-time.After(time.Second):
			t.Fatal("the ping was not answered")
		}
		requireStopsWithoutActiveHandler(t, cc)
		resume()
		require.NoError(t, <-processed)
	})

	t.Run("message-id-handler", func(t *testing.T) {
		cc, _, _ := newConn(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		releaseHandler := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseHandler)
		element := &midElement{
			// Stands for the library's own handlers, which hand the ACK to the
			// goroutine waiting for it.
			handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				close(entered)
				<-release
			},
			start:              time.Now(),
			acknowledgeTimeout: time.Hour,
		}
		element.private.msg = cc.AcquireMessage(context.Background())
		_, loaded := cc.midHandlerContainer.LoadOrStore(9, element)
		require.False(t, loaded)
		processed := make(chan error, 1)
		datagram := marshalForProcess(t, message.Acknowledgement, codes.Empty, 9)
		go func() { processed <- cc.Process(nil, datagram) }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("the ACK did not reach its message ID handler")
		}
		requireStopsWithoutActiveHandler(t, cc)
		releaseHandler()
		require.NoError(t, <-processed)
	})

	t.Run("no-request-monitor", func(t *testing.T) {
		// Without a request monitor nothing the read path runs for a received
		// ping counts as an active handler, so a ping received after processing
		// has stopped is still answered: a handler that would count is refused
		// by then, and the message is dropped.
		cc, session, resume := newConn(t)
		resume()
		cc.StopReceivedMessageProcessing()
		require.NoError(t, cc.Process(nil, marshalForProcess(t, message.Confirmable, codes.Empty, 11)))
		session.mu.Lock()
		written := len(session.written)
		session.mu.Unlock()
		require.Equal(t, 1, written, "the ping was not answered: something on the read path counted as an active handler")
	})
}

// A connection runs no request monitor unless one is set; nil, which the UDP
// server passes by default, means none as well.
func TestRequestMonitorIsOptional(t *testing.T) {
	for name, opts := range map[string][]Option{"unset": nil, "nil": {WithRequestMonitor(nil)}} {
		t.Run(name, func(t *testing.T) {
			handled := make(chan struct{}, 1)
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { handled <- struct{}{} }
			session := newRecordingSession()
			t.Cleanup(func() { _ = session.Close() })
			cc := NewConnWithOpts(session, &cfg, opts...)
			require.Nil(t, cc.requestMonitor)
			require.NoError(t, cc.Process(nil, marshalForProcess(t, message.NonConfirmable, codes.GET, 12)))
			select {
			case <-handled:
			case <-time.After(time.Second):
				require.FailNow(t, "the request was not handled")
			}
		})
	}
}

// The empty ACK that its message ID handler has handled is not queued for the
// reader loop, which would only drop it: dispatching it would count library
// work as an active handler, which would defer the OnClose callbacks of a
// connection with no handler running.
func TestMatchedEmptyAckIsNotDispatched(t *testing.T) {
	type dispatch struct {
		typ message.Type
		mid int32
	}
	dispatched := make(chan dispatch, 2)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		dispatched <- dispatch{typ: req.Type(), mid: req.MessageID()}
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cc := NewConnWithOpts(session, &cfg)
	var acknowledged bool
	element := &midElement{
		handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			acknowledged = true
		},
		start:              time.Now(),
		acknowledgeTimeout: time.Hour,
	}
	element.private.msg = cc.AcquireMessage(context.Background())
	_, loaded := cc.midHandlerContainer.LoadOrStore(9, element)
	require.False(t, loaded)
	require.NoError(t, cc.Process(nil, marshalForProcess(t, message.Acknowledgement, codes.Empty, 9)))
	require.True(t, acknowledged, "the ACK did not reach its message ID handler")
	// The reader loop dispatches in order, so the next message shows whether
	// the ACK was queued.
	require.NoError(t, cc.Process(nil, marshalForProcess(t, message.NonConfirmable, codes.GET, 10)))
	select {
	case d := <-dispatched:
		require.Equal(t, dispatch{typ: message.NonConfirmable, mid: 10}, d, "the matched empty ACK was dispatched")
	case <-time.After(time.Second):
		require.FailNow(t, "the request was not dispatched")
	}
}

// A request that is still queued when its connection closes is not handled: no
// response could be sent, so the peer would send the request again.
func TestQueuedRequestIsNotHandledAfterClose(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	handled := make(chan codes.Code, 2)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.Code()
		<-r.Context().Done()
	}
	cc := NewConnWithOpts(session, &cfg)
	require.NoError(t, cc.Process(nil, marshalForProcess(t, message.NonConfirmable, codes.GET, 1)))
	select {
	case code := <-handled:
		require.Equal(t, codes.GET, code)
	case <-time.After(time.Second):
		require.FailNow(t, "the first request was not handled")
	}
	require.NoError(t, cc.Process(nil, marshalForProcess(t, message.Confirmable, codes.POST, 2)))

	session.cancel() // the first step of Close
	require.Eventually(t, cc.Idle, time.Second, time.Millisecond)
	require.Empty(t, handled, "the queued request was handled on the closed connection")
}

// Once processing has stopped, a message is released without calling the
// handler, unless it was hijacked: then it belongs to its owner.
func TestProcessAfterStopKeepsHijackedMessage(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.MessagePool = pool.New(1, 0)
	cc := NewConnWithOpts(session, &cfg)
	cc.StopReceivedMessageProcessing()
	handler := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		t.Error("handler ran after processing stopped")
	}

	hijacked := cc.AcquireMessage(context.Background())
	hijacked.SetCode(codes.GET)
	hijacked.Hijack()
	cc.ProcessReceivedMessageWithHandler(hijacked, handler)
	require.Equal(t, codes.GET, hijacked.Code())

	req := cc.AcquireMessage(context.Background())
	req.SetCode(codes.GET)
	cc.ProcessReceivedMessageWithHandler(req, handler)
	require.Equal(t, codes.Empty, req.Code(), "the message was not released")
}
