package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/stretchr/testify/require"
)

// A response is matched to its request by the token bytes (RFC 7252 section
// 5.3.2): a response carrying a distinct token that shares the hash of the
// request token must not answer the request.
func TestResponseWithTokenSharingHashDoesNotAnswerRequest(t *testing.T) {
	token := message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	other := message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
	require.Equal(t, testutil.TokenHash(token), testutil.TokenHash(other), "the tokens must share a hash")

	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetToken(token)
	req.SetType(message.NonConfirmable)

	type result struct {
		token message.Token
		err   error
	}
	done := make(chan result, 1)
	go func() {
		resp, doErr := cc.Do(req)
		if doErr != nil {
			done <- result{err: doErr}
			return
		}
		defer cc.ReleaseMessage(resp)
		done <- result{token: append(message.Token(nil), resp.Token()...)}
	}()
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 5*time.Second, time.Millisecond)

	respond := func(tok message.Token, mid int32) {
		resp := cc.AcquireMessage(context.Background())
		resp.SetType(message.NonConfirmable)
		resp.SetCode(codes.Content)
		resp.SetMessageID(mid)
		resp.SetToken(tok)
		cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
	}
	respond(other, 0x1001)
	// go-coap drops an unmatched Non-confirmable response (RFC 7252 section
	// 4.3 allows a Reset or nothing), and the request keeps waiting.
	require.Equal(t, 1, session.writtenCount())
	require.Never(t, func() bool { return len(done) > 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"the request was answered by a response with another token")
	respond(token, 0x1002)

	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Equal(t, token, r.token, "the request was answered by a response with another token")
	case <-ctx.Done():
		require.Fail(t, "request not answered")
	}
}
