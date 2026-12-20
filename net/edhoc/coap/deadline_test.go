package coap

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// TestResponderLateCallback: a GetConfig or PeerCredential that returns
// after HandshakeTimeout fails its message with 5.00, and the Responder keeps
// neither a pending handshake nor an OSCORE context for it.
func TestResponderLateCallback(t *testing.T) {
	t.Run("GetConfig", func(t *testing.T) {
		f := newFixture(t, ResponderConfig{HandshakeTimeout: 20 * time.Millisecond})
		cfg := f.responder.cfg.Config
		f.responder.cfg.Config.GetConfig = func(ctx context.Context, _ *edhoc.Message1Info) (*edhoc.Config, error) {
			<-ctx.Done()
			return cfg, nil
		}
		initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x01})
		require.NoError(t, err)
		msg1, err := initiator.WriteMessage1()
		require.NoError(t, err)
		code, payload := f.serve(append([]byte{cborTrue}, msg1...))
		require.Equal(t, codes.InternalServerError, code)
		require.True(t, isErrorMessage(payload))
		require.Empty(t, f.responder.pending)
	})
	t.Run("PeerCredential", func(t *testing.T) {
		var established atomic.Int32
		f := newFixture(t, ResponderConfig{
			HandshakeTimeout: 20 * time.Millisecond,
			Established:      func(context.Context, *edhoc.Session, *oscore.Context) { established.Add(1) },
		})
		var late atomic.Bool
		peerCredential := f.responder.cfg.Config.PeerCredential
		f.responder.cfg.Config.PeerCredential = func(ctx context.Context, p *edhoc.PeerInfo) (edhoc.Credential, error) {
			if late.Load() {
				<-ctx.Done()
			}
			return peerCredential(ctx, p)
		}
		req3 := f.start(0x01)
		late.Store(true)
		code, payload := f.serve(req3)
		require.Equal(t, codes.InternalServerError, code)
		require.True(t, isErrorMessage(payload))
		cR, _ := splitConnID(t, req3)
		id, err := cbor.NewDecoder(cR).ID()
		require.NoError(t, err)
		require.False(t, f.processor.HasRecipientID(id))
		require.Zero(t, established.Load())
	})
}
