package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/stretchr/testify/require"
)

func newTokenlessObserveTestConn(t *testing.T) (*Conn, *tcpClientWriteRecorder) {
	t.Helper()
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	transport.writes = nil
	return cc, transport
}

func newTokenlessObserveRequest(t *testing.T, cc *Conn, observe uint32) *pool.Message {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a"))
	req.SetObserve(observe)
	return req
}

func TestWriteMessageRejectsTokenlessObserveRegistration(t *testing.T) {
	cc, transport := newTokenlessObserveTestConn(t)

	req := newTokenlessObserveRequest(t, cc, 0)
	require.ErrorIs(t, cc.WriteMessage(req), limitparallelrequests.ErrTokenlessObserve)
	_, err := cc.Do(req)
	require.ErrorIs(t, err, limitparallelrequests.ErrTokenlessObserve)
	require.Empty(t, transport.writes)
}

func TestWriteMessageSendsTokenlessObserveDeregistrationAndNotification(t *testing.T) {
	cc, transport := newTokenlessObserveTestConn(t)

	require.NoError(t, cc.WriteMessage(newTokenlessObserveRequest(t, cc, 1)))
	require.Len(t, transport.writes, 1)

	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetObserve(2)
	require.NoError(t, cc.WriteMessage(resp))
	require.Len(t, transport.writes, 2)
}
