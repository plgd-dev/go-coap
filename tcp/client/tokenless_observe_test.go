package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/stretchr/testify/require"
)

func TestWriteMessageRejectsTokenlessObserveRegistration(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	transport.writes = nil

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a"))
	req.SetObserve(0)
	require.ErrorIs(t, cc.WriteMessage(req), limitparallelrequests.ErrTokenlessObserve)
	require.Empty(t, transport.writes)

	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetObserve(2)
	require.NoError(t, cc.WriteMessage(resp))
	require.Len(t, transport.writes, 1)
}
