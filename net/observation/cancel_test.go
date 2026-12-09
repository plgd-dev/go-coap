package observation

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// TestCancelRepeatsRegistrationNotSentRequest checks that Cancel repeats the
// registration as the caller made it, without the options the transport
// added to the request it sent, while notifications keep the request as sent.
func TestCancelRepeatsRegistrationNotSentRequest(t *testing.T) {
	token := message.Token("token")
	registration := message.Message{
		Token: token,
		Code:  codes.GET,
		Options: message.Options{
			{ID: message.Observe, Value: []byte{}},
			{ID: message.URIPath, Value: []byte("observe")},
		},
	}
	sent := message.Message{
		Token: token,
		Code:  codes.GET,
		Options: message.Options{
			{ID: message.Observe, Value: []byte{}},
			{ID: message.URIPath, Value: []byte("observe")},
			{ID: message.QBlock2, Value: []byte{0x0e}},
			{ID: message.RequestTag, Value: []byte("generated")},
		},
	}
	var deregistration message.Options
	cc := new(ownershipClient)
	handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		var err error
		deregistration, err = req.Options().Clone()
		if err != nil {
			return nil, err
		}
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		return resp, nil
	})
	observation := newObservation(sent, handler, func(*pool.Message) {}, make(chan respObservationMessage, 1))
	observation.registration = registration
	_, loaded := handler.observations.LoadOrStore(token.Hash(), observation)
	require.False(t, loaded)

	req, ok := handler.GetObservationRequest(token)
	require.True(t, ok)
	require.True(t, req.HasOption(message.QBlock2))
	require.True(t, req.HasOption(message.RequestTag))
	cc.ReleaseMessage(req)

	require.NoError(t, observation.Cancel(t.Context()))
	observe, err := deregistration.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
	path, err := deregistration.Path()
	require.NoError(t, err)
	require.Equal(t, "/observe", path)
	require.False(t, deregistration.HasOption(message.QBlock2))
	require.False(t, deregistration.HasOption(message.RequestTag))
}
