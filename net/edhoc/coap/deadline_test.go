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
// after HandshakeTimeout, with a result, the error of its context or an
// error with its own ERR_CODE, fails its message with 5.00 and ERR_CODE 1,
// and the Responder keeps neither a pending handshake nor an OSCORE context
// for it.
func TestResponderLateCallback(t *testing.T) {
	// errUnknownCredential is an error with its own ERR_CODE, which the
	// error message after HandshakeTimeout must not carry.
	errUnknownCredential := &edhoc.Error{Code: edhoc.ErrCodeUnknownCredential}
	for _, late := range []struct {
		name string
		err  error
	}{
		{"result", nil},
		{"context error", context.DeadlineExceeded},
		{"unknown credential", errUnknownCredential},
	} {
		name, lateErr, returnErr := late.name, late.err, late.err != nil
		t.Run("GetConfig "+name, func(t *testing.T) {
			f := newFixture(t, ResponderConfig{HandshakeTimeout: 200 * time.Millisecond})
			cfg := f.responder.cfg.Config
			f.responder.cfg.Config.GetConfig = func(ctx context.Context, _ *edhoc.Message1Info) (*edhoc.Config, error) {
				<-ctx.Done()
				if returnErr {
					return nil, lateErr
				}
				return cfg, nil
			}
			initiator, err := edhoc.NewInitiator(f.initiator, []byte{0x01})
			require.NoError(t, err)
			msg1, err := initiator.WriteMessage1()
			require.NoError(t, err)
			code, payload := f.serve(append([]byte{cborTrue}, msg1...))
			require.Equal(t, codes.InternalServerError, code)
			requireErrCodeUnspecified(t, payload)
			require.Empty(t, f.responder.pending)
		})
		t.Run("PeerCredential "+name, func(t *testing.T) {
			var established atomic.Int32
			f := newFixture(t, ResponderConfig{
				HandshakeTimeout: 200 * time.Millisecond,
				Established:      func(context.Context, *edhoc.Session, *oscore.Context) { established.Add(1) },
			})
			var late atomic.Bool
			peerCredential := f.responder.cfg.Config.PeerCredential
			f.responder.cfg.Config.PeerCredential = func(ctx context.Context, p *edhoc.PeerInfo) (edhoc.Credential, error) {
				if late.Load() {
					<-ctx.Done()
					if returnErr {
						return edhoc.Credential{}, lateErr
					}
				}
				return peerCredential(ctx, p)
			}
			req3 := f.start(0x01)
			late.Store(true)
			code, payload := f.serve(req3)
			require.Equal(t, codes.InternalServerError, code)
			requireErrCodeUnspecified(t, payload)
			cR, _ := splitConnID(t, req3)
			id, err := cbor.NewDecoder(cR).ID()
			require.NoError(t, err)
			require.False(t, f.processor.HasRecipientID(id))
			require.Zero(t, established.Load())
		})
	}
}

// requireErrCodeUnspecified fails unless payload is an EDHOC error message
// with ERR_CODE 1 (RFC 9528, Section 6.2).
func requireErrCodeUnspecified(t *testing.T, payload []byte) {
	t.Helper()
	peerErr, err := edhoc.ParseErrorMessage(payload)
	require.NoError(t, err)
	require.Equal(t, edhoc.ErrCodeUnspecified, peerErr.Code)
}
