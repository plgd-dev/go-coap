package client

import (
	"context"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/stretchr/testify/require"
)

func newTokenlessObserveRequest(t *testing.T, cc *Conn, observe uint32) *pool.Message {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a"))
	req.SetObserve(observe)
	return req
}

func TestWriteMessageRejectsTokenlessObserveRegistration(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	req := newTokenlessObserveRequest(t, cc, 0)
	require.ErrorIs(t, cc.WriteMessage(req), limitparallelrequests.ErrTokenlessObserve)
	require.Zero(t, session.writtenCount())

	_, err := cc.Do(req)
	require.ErrorIs(t, err, limitparallelrequests.ErrTokenlessObserve)
	require.Zero(t, session.writtenCount())

	address := &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: 5683}
	require.ErrorIs(t, cc.WriteMulticastMessage(req, address), limitparallelrequests.ErrTokenlessObserve)
	req.SetToken([]byte{1})
	require.NoError(t, cc.WriteMulticastMessage(req, address))
}

func TestWriteMessageSendsTokenlessObserveDeregistration(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	require.NoError(t, cc.WriteMessage(newTokenlessObserveRequest(t, cc, 1)))
	require.Equal(t, 1, session.writtenCount())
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
