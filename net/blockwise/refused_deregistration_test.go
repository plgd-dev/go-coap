package blockwise

import (
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// The blocks of a notification can be retrieved after a deregistration only if
// the handler refused it, and until the handler has answered it. With outer
// block-wise, the transport unprotects the request after block-wise. The peer may
// use the empty token.
func TestFetchObservationAfterAnswerToDeregistration(t *testing.T) {
	info := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	rawOption, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: info.RecipientID, SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumesLastNotification := func(s *fetchObserveScope) bool {
		return s.fetch(message.Token("continuation"), &block1, info).code == codes.Content
	}
	resumesNotification := func(s *fetchObserveScope, token message.Token) bool {
		s.notify(token, info, 'X')
		return resumesLastNotification(s)
	}
	for _, test := range []struct {
		token message.Token
		code  codes.Code
		keeps bool
	}{
		{token: message.Token{0x01}, code: codes.ServiceUnavailable, keeps: true},
		{token: message.Token{0x01}, code: codes.TooManyRequests, keeps: true},
		{token: message.Token{0x01}, code: codes.Content},
		{token: message.Token{0x01}, code: codes.NotFound},
		{code: codes.ServiceUnavailable, keeps: true},
		{code: codes.Content},
	} {
		for _, outer := range []bool{false, true} {
			for _, suppressed := range []bool{false, true} {
				t.Run(fmt.Sprintf("token=%v %v outer=%t suppressed=%t", test.token, test.code, outer, suppressed), func(t *testing.T) {
					s := newFetchObserveScope(t)
					require.Equal(t, codes.Content, s.fetch(test.token, nil, info).code)
					s.notify(test.token, info, 'W')
					received := info
					var options []message.Option
					if outer {
						received = oscore.RequestInfo{}
						options = append(options, message.Option{ID: message.OSCORE, Value: rawOption})
					}
					s.answerDeregistration(test.token, received, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
						if suppressed {
							w.SetRequestOptions(message.Option{ID: message.NoResponse, Value: []byte{26}})
						}
						answered := func(codes.Code) {}
						if outer {
							r.Remove(message.OSCORE)
							r.SetContext(oscore.ContextWithRequestInfo(r.Context(), info))
							answered = s.bw.RequestAccepted(r, s.remote)
						}
						require.True(t, resumesLastNotification(s), "a notification sent before the deregistration")
						require.True(t, resumesNotification(s, test.token), "the deregistration is not answered yet")
						err := w.SetResponse(test.code, message.TextPlain, nil)
						if suppressed {
							require.ErrorIs(t, err, noresponse.ErrMessageNotInterested)
							answered(test.code)
							return
						}
						require.NoError(t, err)
						answered(test.code)
						if outer {
							// The code of a protected response.
							require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
						}
					}, options...)
					require.Equal(t, test.keeps, resumesLastNotification(s))
					require.Equal(t, test.keeps, resumesNotification(s, test.token))
				})
			}
		}
	}
}

// The answer to a deregistration ends what the peer observed before with the
// token, but not a registration that it made since then.
func TestAnswerToDeregistrationEndsOlderFetchObservations(t *testing.T) {
	info := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	register := func(s *fetchObserveScope) {
		require.Equal(s.t, codes.Content, s.fetch(token, nil, info).code)
		s.notify(token, info, 'X')
	}
	// The registration is no longer remembered, its transfer still is.
	end := func(s *fetchObserveScope) { s.final(token, info, 'Y') }
	nothing := func(*fetchObserveScope) { /* Nothing happens. */ }
	for _, test := range []struct {
		name          string
		before, since func(s *fetchObserveScope)
		want          codes.Code
	}{
		{name: "older registration", before: register, since: nothing, want: codes.RequestEntityIncomplete},
		{name: "older final response", before: func(s *fetchObserveScope) { register(s); end(s) }, since: nothing, want: codes.RequestEntityIncomplete},
		{name: "older registration ended since", before: register, since: end, want: codes.RequestEntityIncomplete},
		{name: "newer registration", before: nothing, since: register, want: codes.Content},
		{name: "newer registration replaces an older one", before: register, since: register, want: codes.Content},
		{name: "newer registration ended", before: nothing, since: func(s *fetchObserveScope) { register(s); end(s) }, want: codes.Content},
		{name: "newer registration ended after an older one", before: register, since: func(s *fetchObserveScope) { register(s); end(s) }, want: codes.Content},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			test.before(s)
			r := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
			defer s.cc.ReleaseMessage(r)
			r.SetCode(codes.FETCH)
			r.SetToken(token)
			r.SetObserve(1)
			answered := s.bw.RequestAccepted(r, s.remote)
			test.since(s)
			answered(codes.Content)
			require.Equal(t, test.want, s.fetch(message.Token("continuation"), &block1, info).code)
		})
	}
}
