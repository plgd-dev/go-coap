package coap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// releasingClient answers every Post with a pooled response and records the
// responses returned to it.
type releasingClient struct {
	sent     []*pool.Message
	released []*pool.Message
}

func (c *releasingClient) Post(ctx context.Context, _ string, _ message.MediaType, _ io.ReadSeeker, _ ...message.Option) (*pool.Message, error) {
	resp := pool.NewMessage(ctx)
	resp.SetCode(codes.Changed)
	resp.SetContentFormat(message.AppEDHOCCBORSeq)
	resp.SetBody(bytes.NewReader([]byte{0x01, 0x02}))
	c.sent = append(c.sent, resp)
	return resp, nil
}

// ReleaseMessage records m and resets it, as a pool would before reusing
// it, so that a payload read after the release is lost.
func (c *releasingClient) ReleaseMessage(m *pool.Message) {
	c.released = append(c.released, m)
	m.Reset()
}

// TestInitiatorReleasesResponses: the responses the Initiator gets are
// returned to the pool of a client that has one, after their payload was
// copied.
func TestInitiatorReleasesResponses(t *testing.T) {
	client := &releasingClient{}
	code, body, edhocData, err := post(t.Context(), client, []byte{0xf5})
	require.NoError(t, err)
	require.Equal(t, codes.Changed, code)
	require.Equal(t, []byte{0x01, 0x02}, body)
	require.True(t, edhocData)
	require.Equal(t, client.sent, client.released)

	sendErrorMessage(t.Context(), client, []byte{0x07}, errors.New("failed"), nil)
	require.Len(t, client.sent, 2)
	require.Equal(t, client.sent, client.released)
}
