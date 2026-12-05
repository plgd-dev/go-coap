package qblock

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type asyncTestTransport struct {
	*qTestTransport
	done        func(error)
	sendContext context.Context
}

func (c *asyncTestTransport) SendQBlockAsync(msg *pool.Message, done func(error)) error {
	if err := c.SendQBlock(msg); err != nil {
		return err
	}
	c.sendContext = msg.Context()
	c.done = done
	return nil
}

func TestQBlockConfirmableSchedulerWaitsOutsideWorker(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "ack", true: "failure"}[failed], func(t *testing.T) {
			cc := &asyncTestTransport{qTestTransport: &qTestTransport{
				testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
			}}
			var reported error
			engine := New(cc, func(err error) { reported = err })
			defer engine.CloseQBlockTransfers()
			req := qTestRequest(t, "body", struct {
				num  int64
				more bool
			}{0, true})
			req.SetType(message.Confirmable)
			ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
			req.SetContext(ctx)
			writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
			defer cc.ReleaseMessage(writer.Message())
			require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
				func(w *responsewriter.ResponseWriter[*asyncTestTransport], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
				}))
			require.Empty(t, cc.jobs, "follow-up waits until the initial response is written")
			afterWrite()
			require.Len(t, cc.jobs, 1)
			for key, job := range cc.jobs {
				delete(cc.jobs, key)
				require.NoError(t, job.run())
			}
			require.Len(t, cc.sent, 1, "only one CON may await its ACK for this body")
			require.NotNil(t, cc.done)
			require.Empty(t, cc.jobs, "the shared worker is free while the ACK is pending")
			if failed {
				sendErr := errors.New("ACK timeout")
				cc.done(sendErr)
				require.ErrorIs(t, reported, sendErr)
				require.Empty(t, cc.jobs)
			} else {
				cc.done(nil)
				require.NoError(t, reported)
				require.Len(t, cc.jobs, 1)
				for _, job := range cc.jobs {
					require.WithinDuration(t, time.Now(), job.deadline, time.Second)
				}
			}
		})
	}
}

func TestQBlockConfirmableRecoveryDoesNotDuplicatePendingSend(t *testing.T) {
	cc := &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()
	req := qTestRequest(t, "body", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
	req.SetContext(ctx)
	writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*asyncTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	afterWrite()

	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 1)
	require.NotNil(t, cc.done)

	var transferKey string
	var transfer *q2SendTransfer
	for transferKey, transfer = range engine.q2Senders {
		break
	}
	require.NotNil(t, transfer)
	recovery := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: transferKey, token: req.Token(), szx: SZX16,
		mode: message.Confirmable, nums: []int64{1}, recovery: true,
		generation: transfer,
	}
	require.NoError(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()))
	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 1, "recovery must not start another send while awaiting the first ACK")

	sendContext := cc.sendContext
	require.NotNil(t, sendContext)
	cc.done(nil)
	require.Len(t, cc.jobs, 1)
	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 2, "the next block may start after the previous send completes")

	engine.CheckExpirations(transfer.expires.Add(time.Second))
	require.ErrorIs(t, sendContext.Err(), context.Canceled)
	cc.done(nil)
	require.Empty(t, cc.jobs, "a completed send for an expired transfer must not schedule follow-up work")
}

func TestQBlockScheduledResponseRetainsToken(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()

	req := qTestRequest(t, "original-token", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	require.Len(t, cc.jobs, 1)

	req.SetToken([]byte("overwritten"))
	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 3)
	for _, response := range cc.sent {
		require.Equal(t, message.Token("original-token"), response.Token())
	}
}

func TestQBlockScheduledResponseWithNilRequestContext(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()

	req := qTestRequest(t, "body", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	req.SetContext(nil) //nolint:staticcheck // Exercise handling of a nil request context.
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	require.Len(t, cc.jobs, 1)
	for _, job := range cc.jobs {
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 3)
}
