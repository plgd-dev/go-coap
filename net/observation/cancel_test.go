package observation

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// registeringClient answers a registration with a notification.
type registeringClient struct {
	ownershipClient
	handler *Handler[*registeringClient]
	sent    chan message.Options
}

func (c *registeringClient) WriteMessage(req *pool.Message) error {
	opts, err := req.Options().Clone()
	if err != nil {
		return err
	}
	c.sent <- opts
	token := req.Token()
	go func() {
		resp := pool.NewMessage(c.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		resp.SetObserve(2)
		c.handler.HandleNotification(resp)
	}()
	return nil
}

// TestCancelRepeatsRegistrationWithoutPreparedOptions checks that Cancel
// repeats the registration as the caller made it, without the options that
// prepare added to the request as sent, while notifications keep the request
// as sent, with its payload.
func TestCancelRepeatsRegistrationWithoutPreparedOptions(t *testing.T) {
	payload := []byte(`{"filter":"temperature"}`)
	type deregistration struct {
		code    codes.Code
		options message.Options
		payload []byte
	}
	deregistered := make(chan deregistration, 1)
	cc := &registeringClient{sent: make(chan message.Options, 1)}
	cc.handler = NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		opts, err := req.Options().Clone()
		if err != nil {
			return nil, err
		}
		body, err := req.ReadBody()
		if err != nil {
			return nil, err
		}
		deregistered <- deregistration{code: req.Code(), options: opts, payload: bytes.Clone(body)}
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		return resp, nil
	})

	req := pool.NewMessage(t.Context())
	req.SetCode(codes.FETCH)
	req.SetToken([]byte("token"))
	require.NoError(t, req.SetPath("/observe"))
	req.SetObserve(0)
	req.SetBody(bytes.NewReader(payload))
	observation, err := cc.handler.NewObservationWithPrepare(req, func(req *pool.Message) error {
		req.SetOptionUint32(message.QBlock2, 0x0e)
		return req.SetRequestTag([]byte("gen-tag"))
	}, func(*pool.Message) {})
	require.NoError(t, err)
	sent := <-cc.sent
	require.True(t, sent.HasOption(message.QBlock2))
	require.True(t, sent.HasOption(message.RequestTag))

	continued, ok := cc.handler.GetObservationRequest(req.Token())
	require.True(t, ok)
	require.True(t, continued.HasOption(message.QBlock2))
	require.True(t, continued.HasOption(message.RequestTag))
	require.Nil(t, continued.Body(), "a request for further blocks carries no payload")
	cc.ReleaseMessage(continued)

	require.NoError(t, observation.Cancel(t.Context()))
	got := <-deregistered
	require.Equal(t, codes.FETCH, got.code)
	require.Equal(t, payload, got.payload)
	observe, err := got.options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
	path, err := got.options.Path()
	require.NoError(t, err)
	require.Equal(t, "/observe", path)
	require.False(t, got.options.HasOption(message.QBlock2))
	require.False(t, got.options.HasOption(message.RequestTag))
}

// TestRegistrationKeepsBodyOffset checks that copying the registration for
// Cancel leaves the body of the request where it was.
func TestRegistrationKeepsBodyOffset(t *testing.T) {
	req := pool.NewMessage(t.Context())
	req.SetCode(codes.FETCH)
	req.SetBody(bytes.NewReader([]byte("query")))
	_, err := req.Body().Seek(2, io.SeekStart)
	require.NoError(t, err)
	reg, err := registration(req)
	require.NoError(t, err)
	require.Equal(t, []byte("query"), reg.Payload)
	offset, err := req.Body().Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(2), offset)
}

// failingReadSeeker fails each read after the first one.
type failingReadSeeker struct {
	*bytes.Reader
	reads int
}

func (f *failingReadSeeker) Read(p []byte) (int, error) {
	f.reads++
	if f.reads > 1 {
		return 0, errors.New("read failed")
	}
	return f.Reader.Read(p[:1])
}

// TestRegistrationKeepsBodyOffsetOnReadError checks that a registration whose
// payload cannot be read leaves the body of the request where it was.
func TestRegistrationKeepsBodyOffsetOnReadError(t *testing.T) {
	body := &failingReadSeeker{Reader: bytes.NewReader([]byte("query"))}
	req := pool.NewMessage(t.Context())
	req.SetCode(codes.FETCH)
	req.SetBody(body)
	_, err := body.Seek(2, io.SeekStart)
	require.NoError(t, err)
	_, err = registration(req)
	require.Error(t, err)
	offset, err := body.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(2), offset)
}
