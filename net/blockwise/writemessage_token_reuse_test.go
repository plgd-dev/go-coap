package blockwise

import (
	"bytes"
	"cmp"
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// tokenReuseScope has a FETCH observation whose final response is being
// written: the peer may have it already, and reuse its token.
type tokenReuseScope struct {
	*fetchObserveScope
	info        oscore.RequestInfo
	token       message.Token
	observation fetchObservation
	// end ends the write of the final response with an error.
	end func(error)
}

func newTokenReuseScope(t *testing.T) *tokenReuseScope {
	s := &tokenReuseScope{
		fetchObserveScope: newFetchObserveScope(t),
		info:              oscore.RequestInfo{Protected: true, RecipientID: []byte("a")},
		token:             message.Token{0x01},
	}
	require.Equal(t, codes.Content, s.fetch(s.token, nil, s.info).code)
	s.observation = newFetchObservation(s.remote.String(), s.token, blockProtectionIdentityFromRequestInfo(s.info))
	started, result, done := make(chan struct{}), make(chan error), make(chan error, 1)
	go func() {
		done <- s.write(-1, 'F', 3*testBlock1Size, func() error { close(started); return <-result })
	}()
	<-started
	s.end = func(err error) {
		result <- err
		require.ErrorIs(t, <-done, err)
		require.Empty(t, s.bw.endingFetchObservations)
	}
	return s
}

func (s *tokenReuseScope) write(observe int, letter byte, size int, send func() error) error {
	resp := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(s.t.Context(), s.info))
	defer s.cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetToken(s.token)
	if observe >= 0 {
		resp.SetObserve(uint32(observe))
	}
	resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{letter}, size)))
	return s.bw.WriteMessage(resp, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
		s.cc.ReleaseMessage(msg)
		return send()
	})
}

// requireAnswered writes answers of every kind to the request with the token.
func (s *tokenReuseScope) requireAnswered() {
	s.t.Helper()
	for _, observe := range []int{-1, 2} {
		for _, size := range []int{10, 3 * testBlock1Size} {
			require.NoError(s.t, s.write(observe, 'N', size, func() error { return nil }), "observe %d, size %d", observe, size)
		}
	}
}

// requireRefused writes another final response, and a notification in blocks.
func (s *tokenReuseScope) requireRefused() {
	s.t.Helper()
	for _, answer := range []struct{ observe, size int }{{-1, 10}, {-1, 3 * testBlock1Size}, {2, 3 * testBlock1Size}} {
		require.ErrorIs(s.t, s.write(answer.observe, 'N', answer.size, func() error { return nil }), errFetchObservationEnding, "%+v", answer)
	}
}

// handle handles a request with the token; handler may be nil. It returns the
// code of the response and whether the handler ran.
func (s *tokenReuseScope) handle(code codes.Code, set func(*pool.Message), handler func(*responsewriter.ResponseWriter[*testClient])) (codes.Code, bool) {
	req := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(s.t.Context(), s.info))
	defer s.cc.ReleaseMessage(req)
	req.SetCode(code)
	req.SetType(message.Confirmable)
	req.SetToken(s.token)
	require.NoError(s.t, req.SetPath("/other"))
	if set != nil {
		set(req)
	}
	resp := s.cc.AcquireMessage(s.t.Context())
	resp.SetToken(s.token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	handled := false
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handled = true
		if handler != nil {
			handler(w)
		}
	})
	return w.Message().Code(), handled
}

func withBlock(t *testing.T, option message.OptionID, num int64, more bool, size int) func(*pool.Message) {
	return func(req *pool.Message) {
		block, err := EncodeBlockOption(SZX1024, num, more)
		require.NoError(t, err)
		req.SetOptionUint32(option, block)
		if size > 0 {
			req.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, size)))
		}
	}
}

// The answer to a request that reuses the token of a FETCH observation whose
// final response the peer got, but whose write has not returned, e.g. as its
// ACK was lost, is sent, inside its handler and after it. The registration is
// not put back when the final response turns out not to be sent.
func TestWriteMessageAnswersRequestWhileFinalFetchNotificationIsWritten(t *testing.T) {
	observe := func(value uint32) func(*pool.Message) {
		return func(req *pool.Message) { req.SetObserve(value) }
	}
	for _, test := range []struct {
		// name is that of code when it is not set.
		name string
		code codes.Code
		set  func(*pool.Message)
		// registered tells that the request registers an observation.
		registered bool
	}{
		{code: codes.GET},
		{name: "GET registration", code: codes.GET, set: observe(0)},
		{code: codes.POST},
		{code: codes.PUT},
		{code: codes.DELETE},
		{code: codes.FETCH},
		{name: "FETCH registration", code: codes.FETCH, set: observe(0), registered: true},
		{name: "FETCH deregistration", code: codes.FETCH, set: observe(1)},
		{code: codes.PATCH},
		{name: "POST in a Block1 block", code: codes.POST, set: withBlock(t, message.Block1, 0, false, 10)},
		{name: "PUT in a Q-Block1 payload", code: codes.PUT, set: func(req *pool.Message) {
			option, err := EncodeQBlockOption(SZX1024, 0, false)
			require.NoError(t, err)
			req.SetOptionUint32(message.QBlock1, option)
			require.NoError(t, req.SetRequestTag([]byte{1}))
			req.SetOptionUint32(message.Size1, 1)
			req.SetBody(bytes.NewReader([]byte{1}))
		}},
	} {
		for _, inside := range []bool{false, true} {
			for _, errEnd := range []error{nil, &requestnotsent.Error{Err: errors.New("canceled")}} {
				name := cmp.Or(test.name, test.code.String())
				if inside {
					name += ", answered in its handler"
				}
				if errEnd != nil {
					name += ", final response not sent"
				}
				t.Run(name, func(t *testing.T) {
					s := newTokenReuseScope(t)
					before := s.bw.fetchObservationsClock
					_, handled := s.handle(test.code, test.set, func(*responsewriter.ResponseWriter[*testClient]) {
						if inside {
							s.requireAnswered()
						}
					})
					require.True(t, handled)
					if !inside {
						if test.registered {
							// The notifications go on until the final one.
							require.NoError(t, s.write(2, 'N', 3*testBlock1Size, func() error { return nil }))
							require.NoError(t, s.write(-1, 'N', 3*testBlock1Size, func() error { return nil }))
						} else {
							s.requireAnswered()
						}
					}
					s.end(errEnd)
					after, registered := s.bw.fetchObservationMatch(s.observation)
					require.Equal(t, test.registered && inside, registered)
					if registered {
						require.Greater(t, after.generation, before, "it is that of the request")
					}
				})
			}
		}
	}
}

// Only a request that its handler gets takes the token: until then another
// final response and a notification in blocks stay refused, and the
// observation goes on when the final response was not sent.
func TestWriteMessageFinalFetchNotificationKeepsTokenOfRefusedRequest(t *testing.T) {
	for _, test := range []struct {
		name string
		code codes.Code
		set  func(*pool.Message)
		// prepare runs before the request.
		prepare func(s *tokenReuseScope)
		want    codes.Code
		handled bool
	}{
		{name: "continuation of the final response", code: codes.FETCH, set: func(req *pool.Message) {
			require.NoError(t, req.SetPath("/fetch"))
			req.SetContentFormat(message.AppJSON)
			withBlock(t, message.Block2, 1, false, 0)(req)
		}, want: codes.Content},
		{name: "continuation of no transfer", code: codes.FETCH, set: withBlock(t, message.Block2, 1, false, 0), want: codes.RequestEntityIncomplete},
		{name: "first block of an upload", code: codes.POST, set: withBlock(t, message.Block1, 0, true, testBlock1Size), want: codes.Continue},
		{name: "last block of no upload", code: codes.POST, set: withBlock(t, message.Block1, 3, false, 10), want: codes.RequestEntityIncomplete},
		{name: "no entry for its response", code: codes.POST, prepare: func(s *tokenReuseScope) {
			s.bw.SetSendingMessagesCacheMaxEntries(1)
		}, want: codes.ServiceUnavailable},
		{name: "response with the token", code: codes.Content, handled: true},
		{name: "another peer", code: codes.POST, set: func(req *pool.Message) {
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}))
		}, handled: true},
		{name: "not unprotected yet", code: codes.POST, set: func(req *pool.Message) {
			req.SetContext(t.Context())
			value, err := oscore.OptionValue{PartialIV: []byte{1}, SenderID: []byte("a"), SenderIDSet: true}.MarshalBinary()
			require.NoError(t, err)
			req.SetOptionBytes(message.OSCORE, value)
		}, handled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTokenReuseScope(t)
			if test.prepare != nil {
				test.prepare(s)
			}
			before, ok := s.bw.endingFetchObservations[s.observation]
			require.True(t, ok)
			code, handled := s.handle(test.code, test.set, nil)
			require.Equal(t, test.want, code)
			require.Equal(t, test.handled, handled)
			s.requireRefused()
			s.end(&requestnotsent.Error{Err: errors.New("canceled")})
			after, registered := s.bw.fetchObservationMatch(s.observation)
			require.True(t, registered)
			require.Equal(t, before.entry.match.generation, after.generation)
		})
	}
}
