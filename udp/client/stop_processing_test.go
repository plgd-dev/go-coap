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

func marshalForProcess(t *testing.T, typ message.Type, mid int32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(codes.Empty)
	m.SetMessageID(mid)
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// Work the library itself does on the read path, which UDP server connections
// share, is not an active handler, so it cannot hold up stopping received
// message processing (and Server.Stop): only user callbacks count.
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
		datagram := marshalForProcess(t, message.Confirmable, 7)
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
		datagram := marshalForProcess(t, message.Acknowledgement, 9)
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
}
