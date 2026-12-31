package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// An application can supply its own Session, and the context of that session
// may descend from a message as well: what it says about that message is not
// handed to the messages of the connection.
func TestConnContextHidesMessageValuesOfSession(t *testing.T) {
	other := pool.NewMessage(context.Background())
	observation.SetAuthenticatedSequenceNumber(other, 1)
	ctx := oscore.ContextWithRequestInfo(other.Context(), oscore.RequestInfo{Protected: true})
	ctx = oscore.ContextWithUnprotectedProcessingError(oscore.ContextWithUnprotectedProxyError(ctx))
	ctx = context.WithValue(ctx, udpOSCORERequestContextKey{}, udpOSCORERequestContext{})
	ctx = context.WithValue(ctx, oscoreResponseAlreadyProcessedContextKey{}, true)
	ctx = context.WithValue(ctx, oscoreOuterBlockwiseContextKey{}, true)
	session := newRecordingSession()
	session.ctx = ctx
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)

	msg := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(msg)
	_, ok := oscore.RequestInfoFromContext(msg.Context())
	require.False(t, ok)
	_, ok = observation.AuthenticatedSequenceNumber(msg.Context())
	require.False(t, ok)
	require.False(t, oscore.IsUnprotectedError(msg.Context()))
	require.False(t, hasOSCORERequestContext(msg))
	require.False(t, isOSCOREResponseAlreadyProcessed(msg))
	require.False(t, cc.isOuterBlockwiseContinuation(msg))
}
