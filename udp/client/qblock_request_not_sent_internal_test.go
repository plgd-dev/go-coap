package client

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingPayloadSession does not send the Q-Block1 payload with number failed,
// as when its context ends before the write.
type failingPayloadSession struct {
	*recordingSession
	failed int64
}

func (s *failingPayloadSession) WriteMessage(req *pool.Message) error {
	if value, err := req.GetOptionUint32(message.QBlock1); err == nil {
		if _, num, _, err := blockwise.DecodeQBlockOption(value); err == nil && num == s.failed {
			return &client.RequestNotSentError{Err: context.DeadlineExceeded}
		}
	}
	return s.recordingSession.WriteMessage(req)
}

func newQRequestNotSentConn(t *testing.T, session Session) *Conn {
	t.Helper()
	cfg := DefaultConfig
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cfg.QBlockwiseConfig = qblock.DefaultConfig()
	cfg.QBlockwiseConfig.NonTimeout = time.Millisecond
	cfg.QBlockwiseConfig.NonReceiveTimeout = time.Second + 2*time.Millisecond
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc
}

func newQRequestNotSentRequest(ctx context.Context, cc *Conn, code codes.Code, body []byte) *pool.Message {
	req := cc.AcquireMessage(ctx)
	req.SetCode(code)
	req.SetType(message.NonConfirmable)
	req.SetToken(message.Token("request"))
	if body != nil {
		req.SetBody(bytes.NewReader(body))
	}
	return req
}

// receiveQFirstPayload gives cc the first of two payloads that answer sent.
func receiveQFirstPayload(t *testing.T, cc *Conn, sent *pool.Message) {
	t.Helper()
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetType(message.NonConfirmable)
	response.SetMessageID(1)
	response.SetToken(sent.Token())
	require.NoError(t, response.SetETag([]byte("etag")))
	value, err := blockwise.EncodeQBlockOption(blockwise.SZX1024, 0, true)
	require.NoError(t, err)
	response.SetOptionUint32(message.QBlock2, value)
	response.SetOptionUint32(message.Size2, 1500)
	response.SetBody(bytes.NewReader(make([]byte, 1024)))
	datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, datagram))
}

func requireMaybeSentAtDeadline(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var notSent *client.RequestNotSentError
	require.NotErrorAs(t, err, &notSent)
}

// The context of a request ends while a later request for its response waits
// for the probing rate: the first request was sent, so the error does not tell
// that the request was not sent.
func TestQBlockRecoveryNotSentAfterRequest(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			session := newRecordingSession()
			cc := newQRequestNotSentConn(t, session)
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			var body []byte
			if code == codes.FETCH {
				body = []byte("query")
				session.writeHook = func(sent *pool.Message) {
					// The requests for blocks have used up the rate since
					// the payload below, which counts as progress of the
					// peer twice: when received and when routed.
					cc.qRateMu.Lock()
					cc.qControlProgress = cc.qPeerProgress + 2
					cc.qControlNotBefore = time.Now().Add(time.Hour)
					cc.qRateMu.Unlock()
					receiveQFirstPayload(t, cc, sent)
				}
			}
			req := newQRequestNotSentRequest(ctx, cc, code, body)
			defer cc.ReleaseMessage(req)
			_, err := cc.Do(req)
			requireMaybeSentAtDeadline(t, err)
			require.Equal(t, 1, session.writtenCount())
		})
	}
}

// The first request for a response was not sent, so neither was the request.
func TestQBlockFirstRequestNotSent(t *testing.T) {
	session := newRecordingSession()
	cc := newQRequestNotSentConn(t, session)
	session.setWriteError(&client.RequestNotSentError{Err: context.DeadlineExceeded})
	req := newQRequestNotSentRequest(context.Background(), cc, codes.GET, nil)
	defer cc.ReleaseMessage(req)
	_, err := cc.Do(req)
	var notSent *client.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
}

// Only the first payload of a request body that was not sent tells that the
// request was not sent.
func TestQBlock1PayloadNotSent(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			do := func(failed int64) error {
				session := &failingPayloadSession{recordingSession: newRecordingSession(), failed: failed}
				cc := newQRequestNotSentConn(t, session)
				session.writeHook = acknowledgeWrites(t, cc)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				req := newQRequestNotSentRequest(ctx, cc, codes.PUT, make([]byte, 1500))
				defer cc.ReleaseMessage(req)
				req.SetType(typ)
				_, err := cc.Do(req)
				require.Equal(t, int(failed), session.writtenCount())
				return err
			}
			requireMaybeSentAtDeadline(t, do(1))
			err := do(0)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, err, &notSent)
		})
	}
}

// acknowledgeWrites returns a write hook that acknowledges confirmable messages.
func acknowledgeWrites(t *testing.T, cc *Conn) func(*pool.Message) {
	return func(sent *pool.Message) {
		if sent.Type() != message.Confirmable {
			return
		}
		ack := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(ack)
		ack.SetCode(codes.Empty)
		ack.SetType(message.Acknowledgement)
		ack.SetMessageID(sent.MessageID())
		datagram, err := ack.MarshalWithEncoder(coder.DefaultCoder)
		assert.NoError(t, err)
		assert.NoError(t, cc.Process(nil, datagram))
	}
}

// A registration whose first payload was sent is ended at the server when a
// later payload was not sent, and one that was not sent at all is not.
func TestQBlock1RegistrationPayloadNotSent(t *testing.T) {
	for _, tt := range []struct {
		name         string
		failed       int64
		deregistered bool
	}{
		{name: "first payload", failed: 0},
		{name: "later payload", failed: 1, deregistered: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := &failingPayloadSession{recordingSession: newRecordingSession(), failed: tt.failed}
			cc := newQRequestNotSentConn(t, session)
			var deregistered atomic.Bool
			session.writeHook = func(sent *pool.Message) {
				if observe, err := sent.Observe(); err == nil && observe == 1 {
					deregistered.Store(true)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req := newQRequestNotSentRequest(ctx, cc, codes.FETCH, make([]byte, 1500))
			defer cc.ReleaseMessage(req)
			req.SetObserve(0)
			_, err := cc.DoObserve(req, func(*pool.Message) {})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			if tt.deregistered {
				require.Eventually(t, deregistered.Load, 5*time.Second, time.Millisecond)
				return
			}
			require.Never(t, deregistered.Load, 50*time.Millisecond, time.Millisecond)
		})
	}
}

// A confirmable message whose retransmission was not sent was sent before.
func TestRetransmissionNotSentAfterFirstTransmission(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	req := newQRequestNotSentRequest(context.Background(), cc, codes.GET, nil)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	result := make(chan error, 1)
	go func() { result <- cc.WriteMessage(req) }()
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 5*time.Second, time.Millisecond)
	session.setWriteError(&client.RequestNotSentError{Err: context.DeadlineExceeded})
	require.Eventually(t, func() bool {
		cc.CheckExpirations(time.Now().Add(time.Minute))
		return len(result) == 1
	}, 5*time.Second, time.Millisecond)
	requireMaybeSentAtDeadline(t, <-result)
}
