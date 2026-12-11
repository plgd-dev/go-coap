package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/stretchr/testify/require"
)

func TestWriteMessageRejectsTokenlessObserveRegistration(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a"))
	req.SetObserve(0)
	require.ErrorIs(t, cc.WriteMessage(req), limitparallelrequests.ErrTokenlessObserve)
	require.Zero(t, session.writtenCount())

	_, err := cc.Do(req)
	require.ErrorIs(t, err, limitparallelrequests.ErrTokenlessObserve)
	require.Zero(t, session.writtenCount())
}

func TestWriteMessageSendsTokenlessNotification(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetType(message.NonConfirmable)
	resp.SetCode(codes.Content)
	resp.SetObserve(2)
	require.NoError(t, cc.WriteMessage(resp))
	require.Equal(t, 1, session.writtenCount())
}
