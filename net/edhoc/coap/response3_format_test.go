package coap

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/stretchr/testify/require"
)

// formatClient passes every request to f. It answers the one to message_3
// with a 2.04 whose body has the Content-Format text/plain, or with the
// Responder's answer without Content-Format if noFormat is set.
type formatClient struct {
	f        *fixture
	noFormat bool
	// errBody, if set, is sent in a 4.00 without Content-Format.
	errBody []byte
	// emptyCode, if set, is sent without a payload.
	emptyCode codes.Code
	requests  [][]byte
}

func (c *formatClient) Post(ctx context.Context, _ string, _ message.MediaType, payload io.ReadSeeker, _ ...message.Option) (*pool.Message, error) {
	body, err := io.ReadAll(payload)
	if err != nil {
		return nil, err
	}
	c.requests = append(c.requests, body)
	code, resp := c.f.serve(body)
	m := pool.NewMessage(ctx)
	m.SetCode(code)
	if len(c.requests) == 2 && c.emptyCode != 0 {
		m.SetCode(c.emptyCode)
		return m, nil
	}
	if len(c.requests) == 2 && c.errBody != nil {
		m.SetCode(codes.BadRequest)
		m.SetBody(bytes.NewReader(c.errBody))
		return m, nil
	}
	if len(c.requests) == 2 && c.noFormat {
		m.SetBody(bytes.NewReader(resp))
		return m, nil
	}
	if len(c.requests) == 2 {
		m.SetCode(codes.Changed)
		m.SetContentFormat(message.TextPlain)
		m.SetBody(bytes.NewReader([]byte("ok")))
		return m, nil
	}
	if len(resp) > 0 {
		m.SetContentFormat(message.AppEDHOCCBORSeq)
		m.SetBody(bytes.NewReader(resp))
	}
	return m, nil
}

// TestInitiateNonEDHOCResponse3: a 2.04 to message_3 with a body that is not
// EDHOC is neither the empty response nor message_4, so Initiate fails, adds
// no context and reports the failure to the server.
func TestInitiateNonEDHOCResponse3(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	client := &formatClient{f: f}
	processor := newInitiatorProcessor(t)
	cI := []byte{0x2a}
	_, err := Initiate(t.Context(), client, InitiatorConfig{
		Config: f.initiator, Processor: processor,
		ConnID: func() ([]byte, error) { return cI, nil },
	})
	require.Error(t, err)
	require.Len(t, client.requests, 3)
	_, rest := splitConnID(t, client.requests[2])
	code, err := cbor.NewDecoder(rest).Int()
	require.NoError(t, err)
	require.Equal(t, int64(1), code)
	require.False(t, processor.HasRecipientID(cI))
}

// TestInitiateMessage4WithoutContentFormat: a 2.04 that carries message_4
// without Content-Format, as some Responders send it, completes the
// handshake.
func TestInitiateMessage4WithoutContentFormat(t *testing.T) {
	f := newFixture(t, ResponderConfig{Message4: true})
	client := &formatClient{f: f, noFormat: true}
	_, err := Initiate(t.Context(), client, InitiatorConfig{Config: f.initiator, Processor: newInitiatorProcessor(t), Message4: true})
	require.NoError(t, err)
	require.Len(t, client.requests, 2)
}

// TestInitiateErrorMessageWithoutContentFormat: an error message in answer
// to message_3 without Content-Format fails the handshake and is not
// answered with an error message (RFC 9528, Section 6).
func TestInitiateErrorMessageWithoutContentFormat(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	client := &formatClient{f: f, errBody: edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified})}
	_, err := Initiate(t.Context(), client, InitiatorConfig{Config: f.initiator, Processor: newInitiatorProcessor(t)})
	require.Error(t, err)
	require.Len(t, client.requests, 2)
}

// TestInitiateEmptyErrorResponse3: without message_4, an error response to
// message_3 without EDHOC data, such as the 5.00 of a server that processed
// message_3 but could not add its OSCORE context, fails the handshake and adds
// no context, but is not answered with an error message: the session is
// complete for the Initiator once it has sent message_3 (RFC 9528, Section
// 5.1). With message_4 it is, see TestInitiateErrorMessageRules.
func TestInitiateEmptyErrorResponse3(t *testing.T) {
	f := newFixture(t, ResponderConfig{})
	client := &formatClient{f: f, emptyCode: codes.InternalServerError}
	processor := newInitiatorProcessor(t)
	cI := []byte{0x2b}
	_, err := Initiate(t.Context(), client, InitiatorConfig{
		Config: f.initiator, Processor: processor,
		ConnID: func() ([]byte, error) { return cI, nil },
	})
	require.Error(t, err)
	require.Len(t, client.requests, 2)
	require.False(t, processor.HasRecipientID(cI))
}
