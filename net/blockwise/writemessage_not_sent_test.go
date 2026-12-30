package blockwise

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A response whose first block was certainly not sent, e.g. as OSCORE
// refused it, leaves no transfer that a continuation could read. One whose
// write failed may have reached the peer, so its transfer stays.
func TestWriteMessageWithdrawsTransferOfResponseNotSent(t *testing.T) {
	for _, test := range []struct {
		name      string
		writeErr  error
		withdrawn bool
	}{
		{name: "sent"},
		{name: "not sent", writeErr: &requestnotsent.Error{Err: errors.New("refused")}, withdrawn: true},
		{name: "write failed", writeErr: errors.New("write failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x7e}
			response := r.cc.AcquireMessage(t.Context())
			defer r.cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetContentFormat(message.AppOcfCbor)
			response.SetBody(bytes.NewReader(bytes.Repeat([]byte{5}, 2*testBlock1Size+100)))
			err := r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
				r.cc.ReleaseMessage(msg)
				return test.writeErr
			})
			require.ErrorIs(t, err, test.writeErr)
			_, _, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
			if test.withdrawn {
				require.Zero(t, r.bw.sendingMessagesCache.Length())
				require.Equal(t, 1, handlerCalls, "the continuation is not served from the withdrawn transfer")
				return
			}
			require.Equal(t, 0, handlerCalls, "the continuation is served from the stored transfer")
		})
	}
}

// A FETCH notification whose first block was certainly not sent leaves no
// transfer that a Block2 continuation of its observation could read.
func TestWriteMessageWithdrawsFetchNotificationNotSent(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
	notification := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
	defer s.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader(fetchObserveRepresentation('Y')))
	notSent := &requestnotsent.Error{Err: errors.New("refused")}
	require.ErrorIs(t, s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
		s.cc.ReleaseMessage(msg)
		return notSent
	}), notSent)
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumed := s.fetch(token, &block1, clientA)
	require.NotEqual(t, fetchObserveRepresentation('Y')[testBlock1Size:2*testBlock1Size], resumed.payload,
		"a continuation must not get a block of a notification that was not sent")
}

// Withdrawing the transfer of a response that was not sent removes only that
// transfer: a newer transfer stored under its key meanwhile stays, so that its
// continuations are still served.
func TestWriteMessageWithdrawKeepsNewerTransfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x7f}
	newResponse := func(fill byte) *pool.Message {
		response := r.cc.AcquireMessage(t.Context())
		response.SetCode(codes.Content)
		response.SetToken(token)
		response.SetContentFormat(message.AppOcfCbor)
		response.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 2*testBlock1Size+100)))
		return response
	}
	first, newer := newResponse(5), newResponse(6)
	defer r.cc.ReleaseMessage(first)
	defer r.cc.ReleaseMessage(newer)
	notSent := &requestnotsent.Error{Err: errors.New("refused")}
	err := r.bw.WriteMessage(first, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
		r.cc.ReleaseMessage(msg)
		// Meanwhile the transfer is replaced by that of a newer response.
		var stored int
		r.bw.sendingMessagesCache.Range(func(key blockwiseKey, el *cache.Element[*sendingMessage]) bool {
			stored++
			r.bw.deleteSendingMessageIfCurrent(key, el)
			return true
		})
		require.Equal(t, 1, stored)
		require.NoError(t, r.bw.WriteMessage(newer, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
			r.cc.ReleaseMessage(msg)
			return nil
		}))
		return notSent
	})
	require.ErrorIs(t, err, notSent)
	require.Equal(t, 1, r.bw.sendingMessagesCache.Length(), "the newer transfer stays")
	_, payload, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
	require.Equal(t, 0, handlerCalls, "the continuation is served from the newer transfer")
	require.Equal(t, bytes.Repeat([]byte{6}, testBlock1Size), payload)
}

// A continuation reads the transfer of a response written with WriteMessage
// only once the transport admitted its first block: before, the transport
// may still refuse the response, and the peer must get no part of it.
func TestWriteMessageTransferAwaitsAdmission(t *testing.T) {
	for _, test := range []struct {
		name string
		// admit tells whether the transport admits the first block.
		admit    bool
		writeErr error
		// servedAfter tells whether a continuation after WriteMessage
		// returned is served from the transfer.
		servedAfter bool
	}{
		{name: "admitted", admit: true, servedAfter: true},
		{name: "refused", writeErr: &requestnotsent.Error{Err: errors.New("refused")}},
		{name: "sent without admission", servedAfter: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x7d}
			response := r.cc.AcquireMessage(t.Context())
			defer r.cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetContentFormat(message.AppOcfCbor)
			response.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 2*testBlock1Size+100)))
			defer responseadmission.Announce(response, nil)()
			var transfer *sendingMessage
			err := r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
				defer r.cc.ReleaseMessage(msg)
				r.bw.sendingMessagesCache.Range(func(_ blockwiseKey, el *cache.Element[*sendingMessage]) bool {
					transfer = el.Data()
					return false
				})
				require.NotNil(t, transfer)
				code, payload, _ := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
				require.Equal(t, codes.RequestEntityIncomplete, code, "a continuation before the admission is not served from the transfer")
				require.Empty(t, payload)
				if !test.admit {
					return test.writeErr
				}
				_ = responseadmission.Admit(msg.Context())
				_, payload, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
				require.Equal(t, 0, handlerCalls, "a continuation after the admission is served from the transfer")
				require.Equal(t, bytes.Repeat([]byte{7}, testBlock1Size), payload)
				return test.writeErr
			})
			if test.writeErr != nil {
				require.ErrorIs(t, err, test.writeErr)
			} else {
				require.NoError(t, err)
			}
			_, _, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
			if test.servedAfter {
				require.Equal(t, 0, handlerCalls, "the continuation is served from the transfer")
				return
			}
			require.Equal(t, 1, handlerCalls, "the continuation is not served from a refused transfer")
			transfer.mutex.Lock()
			defer transfer.mutex.Unlock()
			require.True(t, transfer.awaitingAdmission, "a refused transfer is never admitted")
		})
	}
}

// A continuation that comes once the transport admitted the first block is a
// request of its own: it may be served although that block is then not sent.
// The transfer is withdrawn all the same, and the response written again
// serves the continuations that follow.
func TestWriteMessageNotSentAfterContinuationServed(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x7c}
	write := func(fill byte, writeMessage func(*pool.Message) error) error {
		response := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(response)
		response.SetCode(codes.Content)
		response.SetToken(token)
		response.SetContentFormat(message.AppOcfCbor)
		response.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 2*testBlock1Size+100)))
		return r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
			defer r.cc.ReleaseMessage(msg)
			return writeMessage(msg)
		})
	}
	continued := func(fill byte) {
		_, payload, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
		require.Equal(t, 0, handlerCalls)
		require.Equal(t, bytes.Repeat([]byte{fill}, testBlock1Size), payload)
	}
	notSent := &requestnotsent.Error{Err: errors.New("canceled")}
	require.ErrorIs(t, write(8, func(msg *pool.Message) error {
		_ = responseadmission.Admit(msg.Context())
		continued(8)
		return notSent
	}), notSent)
	require.Zero(t, r.bw.sendingMessagesCache.Length(), "the transfer is withdrawn")
	require.NoError(t, write(9, func(*pool.Message) error { return nil }))
	continued(9)
}

// A transport that does not announce that it admits the first block of a
// response, e.g. one outside this module, serves its continuations at once:
// it may wait in writeMessage for the peer. The transfer is withdrawn when the
// response was not sent.
func TestWriteMessageTransferWithoutAdmission(t *testing.T) {
	for _, writeErr := range []error{nil, &requestnotsent.Error{Err: errors.New("canceled")}} {
		t.Run(fmt.Sprintf("error %v", writeErr), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x7b}
			response := r.cc.AcquireMessage(t.Context())
			defer r.cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetContentFormat(message.AppOcfCbor)
			response.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 2*testBlock1Size+100)))
			err := r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote, func(msg *pool.Message) error {
				defer r.cc.ReleaseMessage(msg)
				_, payload, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, token, r.remote, nil)
				require.Equal(t, 0, handlerCalls)
				require.Equal(t, bytes.Repeat([]byte{7}, testBlock1Size), payload)
				return writeErr
			})
			require.ErrorIs(t, err, writeErr)
			if writeErr != nil {
				require.Zero(t, r.bw.sendingMessagesCache.Length(), "the transfer is withdrawn")
			}
		})
	}
}

// A final notification of a FETCH observation that was certainly not sent
// leaves the observation as it was: the blocks of the next notification can be
// retrieved. A request with the token that ended or replaced the observation
// meanwhile stays in effect, and the observation stays ended when the
// connection refuses its later notifications.
func TestWriteMessageFinalFetchNotificationNotSent(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	big, small := fetchObserveRepresentation('Y'), []byte("gone")
	notSent := &requestnotsent.Error{Err: errors.New("canceled")}
	ended := &requestnotsent.Error{Err: fmt.Errorf("%w: canceled", oscore.ErrOSCORERequired)}
	for _, test := range []struct {
		name string
		body []byte
		err  error
		// admitted tells whether the transport admitted the response before
		// it was found not sent.
		admitted bool
		// meanwhile runs while the response is written.
		meanwhile func(s *fetchObserveScope, observation fetchObservation)
		// full stores as many other registrations as are remembered.
		full bool
		// registered tells whether a registration is remembered afterwards.
		registered bool
		// resumed tells that it is the one of before.
		resumed bool
	}{
		{name: "refused", body: big, err: notSent, registered: true, resumed: true},
		{name: "not sent after its admission", body: big, err: notSent, admitted: true, registered: true, resumed: true},
		{name: "not sent, in one message", body: small, err: notSent, admitted: true, registered: true, resumed: true},
		{name: "not sent, many observations", body: big, err: notSent, full: true, registered: true, resumed: true},
		{name: "sent, many observations", body: big, full: true},
		{name: "sent", body: big},
		{name: "sent, in one message", body: small},
		{name: "write failed", body: big, err: errors.New("write failed")},
		{name: "not sent, OSCORE exchange ended", body: big, err: ended},
		{name: "not sent, in one message, OSCORE exchange ended", body: small, err: ended},
		{
			name: "not sent, ended by a request meanwhile", body: big, err: notSent,
			meanwhile: func(s *fetchObserveScope, observation fetchObservation) { s.bw.endFetchObservation(observation) },
		},
		{
			name: "not sent, in one message, ended by a request meanwhile", body: small, err: notSent,
			meanwhile: func(s *fetchObserveScope, observation fetchObservation) { s.bw.endFetchObservation(observation) },
		},
		{
			name: "not sent, registered again meanwhile", body: big, err: notSent, registered: true,
			meanwhile: func(s *fetchObserveScope, _ fetchObservation) {
				require.Equal(s.t, codes.Content, s.fetch(token, nil, clientA).code)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
			observation := newFetchObservation(s.remote.String(), token, blockProtectionIdentityFromRequestInfo(clientA))
			before, ok := s.bw.fetchObservationMatch(observation)
			require.True(t, ok)
			final := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
			defer s.cc.ReleaseMessage(final)
			final.SetCode(codes.NotFound)
			final.SetToken(token)
			final.SetBody(bytes.NewReader(test.body))
			defer responseadmission.Announce(final, nil)()
			err := s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
				defer s.cc.ReleaseMessage(msg)
				if test.admitted {
					_ = responseadmission.Admit(msg.Context())
				}
				if test.meanwhile != nil {
					test.meanwhile(s, observation)
				}
				for i := range maxFetchObservations {
					if test.full {
						s.bw.rememberFetchObservation(newFetchObservation("other", message.Token{byte(i), byte(i >> 8)}, blockProtectionIdentity{}), sendingMatch{})
					}
				}
				return test.err
			})
			require.ErrorIs(t, err, test.err)
			require.Empty(t, s.bw.endingFetchObservations)
			if test.full {
				remembered := maxFetchObservations
				if test.registered {
					remembered++
				}
				require.Len(t, s.bw.fetchObservations, remembered, "it is put back without evicting another one")
			}
			after, registered := s.bw.fetchObservationMatch(observation)
			require.Equal(t, test.registered, registered)
			if !registered {
				return
			}
			require.Equal(t, test.resumed, after.generation == before.generation)
			handlerCalls := s.handlerCalls
			s.notify(token, clientA, 'N')
			block1, err := EncodeBlockOption(SZX1024, 1, false)
			require.NoError(t, err)
			for _, continuation := range []message.Token{token, {0x02}} {
				resumed := s.fetch(continuation, &block1, clientA)
				require.Equal(t, codes.Content, resumed.code)
				require.Equal(t, fetchObserveRepresentation('N')[testBlock1Size:2*testBlock1Size], resumed.payload)
			}
			require.Equal(t, handlerCalls, s.handlerCalls)
		})
	}
}

// unreadableBody is a body whose size is known but that cannot be read.
type unreadableBody struct {
	io.ReadSeeker
	err error
}

func (b unreadableBody) Read([]byte) (int, error) { return 0, b.err }

// A final notification of a FETCH observation whose blocks cannot be prepared
// is not sent, so the observation goes on, as after one that the transport did
// not send: the application may write it again.
func TestWriteMessageFinalFetchNotificationNotPrepared(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
	observation := newFetchObservation(s.remote.String(), token, blockProtectionIdentityFromRequestInfo(clientA))
	before, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok)
	writes := 0
	write := func(body io.ReadSeeker) error {
		final := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
		defer s.cc.ReleaseMessage(final)
		final.SetCode(codes.NotFound)
		final.SetToken(token)
		final.SetBody(body)
		return s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
			writes++
			s.cc.ReleaseMessage(msg)
			return nil
		})
	}
	big := fetchObserveRepresentation('Y')
	unreadable := errors.New("cannot read")
	require.ErrorIs(t, write(unreadableBody{ReadSeeker: bytes.NewReader(big), err: unreadable}), unreadable)
	require.Zero(t, writes)
	require.Empty(t, s.bw.endingFetchObservations)
	after, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok, "the observation goes on")
	require.Equal(t, before.generation, after.generation)
	require.NoError(t, write(bytes.NewReader(big)))
	require.Equal(t, 1, writes)
	_, ok = s.bw.fetchObservationMatch(observation)
	require.False(t, ok, "the final notification written again ends it")
}

// A registration that a final response being written ended does not take the
// place of another one, and is put back when that response is not sent: the
// limit is exceeded, until the next registration, by no more than the responses
// that were being written.
func TestFetchObservationsEndingEvictNoOther(t *testing.T) {
	const writing = 3
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	observation := func(n int) fetchObservation {
		return fetchObservation{endpoint: "peer", token: strconv.Itoa(n)}
	}
	remember := func(n int) { bw.rememberFetchObservation(observation(n), sendingMatch{key: testKey(uint64(n) + 1)}) }
	for n := range maxFetchObservations {
		remember(n)
	}
	matches := make([]sendingMatch, 0, writing)
	for n := range writing {
		// The ones used last end.
		bw.fetchNotificationsMutex.Lock()
		match, ok := bw.endFetchObservationLocked(observation(maxFetchObservations - 1 - n))
		bw.fetchNotificationsMutex.Unlock()
		require.True(t, ok)
		matches = append(matches, match)
	}
	for n := range writing {
		remember(maxFetchObservations + n)
	}
	require.Len(t, bw.fetchObservations, maxFetchObservations)
	require.Contains(t, bw.fetchObservations, observation(0), "no active registration is evicted")
	for _, match := range matches {
		bw.settleEndingFetchObservation(match, true)
	}
	require.Empty(t, bw.endingFetchObservations)
	require.Len(t, bw.fetchObservations, maxFetchObservations+writing)
	remember(maxFetchObservations + writing)
	require.Len(t, bw.fetchObservations, maxFetchObservations, "the limit holds again")
}

// A notification in blocks written while the final response of its FETCH
// observation is being written is refused, as its blocks could not be
// retrieved: the transport may take the observation as going on again before
// its registration is put back. It may be written once the final response was
// found not sent.
func TestWriteMessageNotificationWhileFinalIsWritten(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	big := fetchObserveRepresentation('N')
	for _, test := range []struct {
		name string
		body []byte
		// prepared starts the notification before the final response: that
		// is written while the body of the notification is read.
		prepared bool
		// settled puts the registration back while the notification looks
		// it up, and made ends a registration made since it was looked up.
		settled, made bool
		refused       bool
	}{
		{name: "in blocks, registration put back meanwhile", body: big, settled: true, refused: true},
		{name: "in blocks, registered meanwhile", body: big, made: true, refused: true},
		{name: "in blocks", body: big, refused: true},
		{name: "in blocks, prepared before", body: big, prepared: true, refused: true},
		{name: "in one message", body: []byte("small")},
		{name: "in one block, prepared before", body: big[:testBlock1Size], prepared: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			if !test.made {
				require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
			}
			write := func(body io.ReadSeeker, observe bool, send func() error) error {
				msg := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
				defer s.cc.ReleaseMessage(msg)
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				if observe {
					msg.SetObserve(3)
				}
				msg.SetBody(body)
				return s.bw.WriteMessage(msg, SZX1024, 64*1024, s.remote, func(first *pool.Message) error {
					s.cc.ReleaseMessage(first)
					return send()
				})
			}
			sent := 0
			notify := func(body io.ReadSeeker) error {
				return write(body, true, func() error { sent++; return nil })
			}
			notSent := &requestnotsent.Error{Err: errors.New("canceled")}
			final := func(meanwhile func()) {
				require.ErrorIs(t, write(bytes.NewReader(fetchObserveRepresentation('F')), false, func() error {
					meanwhile()
					return notSent
				}), notSent)
			}
			var errNotify error
			// The final response is being written from startFinal to
			// endFinal.
			writing, end, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
			startFinal := func() {
				go func() {
					defer close(ended)
					final(func() { close(writing); <-end })
				}()
				<-writing
			}
			endFinal := func() { close(end); <-ended }
			t.Cleanup(func() { afterFetchObservationMiss = nil })
			switch {
			case test.prepared:
				errNotify = notify(&readHookBody{ReadSeeker: bytes.NewReader(test.body), hook: startFinal})
				resumed := s.fetch(message.Token{0x02}, &block1, clientA)
				require.Equal(t, codes.Content, resumed.code)
				require.Equal(t, fetchObserveRepresentation('F')[testBlock1Size:2*testBlock1Size], resumed.payload,
					"the client retrieves the rest of the final response")
				endFinal()
			case test.settled:
				startFinal()
				afterFetchObservationMiss = func() { afterFetchObservationMiss = nil; endFinal() }
				errNotify = notify(bytes.NewReader(test.body))
			case test.made:
				afterFetchObservationMiss = func() {
					afterFetchObservationMiss = nil
					require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
					startFinal()
				}
				errNotify = notify(bytes.NewReader(test.body))
				endFinal()
			default:
				final(func() { errNotify = notify(bytes.NewReader(test.body)) })
			}
			if !test.refused {
				require.NoError(t, errNotify)
				require.Equal(t, 1, sent)
				return
			}
			var refused *requestnotsent.Error
			require.ErrorAs(t, errNotify, &refused)
			require.Zero(t, sent)
			require.NoError(t, notify(bytes.NewReader(test.body)))
			resumed := s.fetch(message.Token{0x02}, &block1, clientA)
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, big[testBlock1Size:2*testBlock1Size], resumed.payload)
		})
	}
}

// readHookBody runs hook once, when it is read.
type readHookBody struct {
	io.ReadSeeker
	hook func()
}

func (b *readHookBody) Read(p []byte) (int, error) {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	return b.ReadSeeker.Read(p)
}

// A final response of a FETCH observation written while another one is being
// written is refused and changes nothing: the client retrieves the rest of the
// first one. When that is not sent, the observation goes on, and the other one
// may be written again. A registration made meanwhile stays.
func TestWriteMessageConcurrentFinalFetchNotifications(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	notSent := &requestnotsent.Error{Err: errors.New("canceled")}
	big, small := fetchObserveRepresentation, func(letter byte) []byte { return []byte{letter} }
	// A step starts the write of a response, or ends it as sent or not,
	// tries to write one that is refused, or registers the observation again.
	type step struct {
		start, refused, sent, notSent string
		register                      bool
	}
	for _, test := range []struct {
		name  string
		steps []step
		// second returns the body of the refused responses.
		second     func(letter byte) []byte
		registered bool
		// newer tells that the registration left is the newer one.
		newer bool
		// rest is the response whose rest the client retrieves at the end.
		rest string
	}{
		{name: "first sent", steps: []step{{start: "a"}, {refused: "b"}, {sent: "a"}}, second: big, rest: "a"},
		{name: "first sent, second in one message", steps: []step{{start: "a"}, {refused: "b"}, {sent: "a"}}, second: small, rest: "a"},
		{name: "first not sent", steps: []step{{start: "a"}, {refused: "b"}, {notSent: "a"}}, second: big, registered: true},
		{
			name:  "second written again after the first was not sent",
			steps: []step{{start: "a"}, {refused: "b"}, {notSent: "a"}, {start: "b"}, {sent: "b"}}, second: big, rest: "b",
		},
		{
			name:  "second not sent either",
			steps: []step{{start: "a"}, {refused: "b"}, {notSent: "a"}, {start: "b"}, {notSent: "b"}}, second: big, registered: true,
		},
		{
			name:  "registered again before the first was sent",
			steps: []step{{start: "a"}, {register: true}, {sent: "a"}}, registered: true, newer: true,
		},
		{
			name:  "registered again before the first was not sent",
			steps: []step{{start: "a"}, {register: true}, {notSent: "a"}}, registered: true, newer: true,
		},
		{
			name:  "registered again and ended before the first was not sent",
			steps: []step{{start: "a"}, {register: true}, {start: "b"}, {notSent: "a"}, {refused: "c"}, {sent: "b"}}, second: big, rest: "b",
		},
		{
			name:  "registered again and ended, none sent",
			steps: []step{{start: "a"}, {register: true}, {start: "b"}, {notSent: "a"}, {notSent: "b"}}, registered: true, newer: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
			observation := newFetchObservation(s.remote.String(), token, blockProtectionIdentityFromRequestInfo(clientA))
			before, ok := s.bw.fetchObservationMatch(observation)
			require.True(t, ok)
			write := func(body []byte, send func() error) error {
				final := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
				defer s.cc.ReleaseMessage(final)
				final.SetCode(codes.Content)
				final.SetToken(token)
				final.SetBody(bytes.NewReader(body))
				return s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
					defer s.cc.ReleaseMessage(msg)
					return send()
				})
			}
			requireRest := func(name string) {
				t.Helper()
				resumed := s.fetch(message.Token{0x02}, &block1, clientA)
				require.Equal(t, codes.Content, resumed.code)
				require.Equal(t, big(name[0])[testBlock1Size:2*testBlock1Size], resumed.payload)
			}
			ends := make(map[string]func(error))
			writing := ""
			for _, step := range test.steps {
				switch {
				case step.start != "":
					started, result, done := make(chan struct{}), make(chan error), make(chan error, 1)
					go func() {
						done <- write(big(step.start[0]), func() error { close(started); return <-result })
					}()
					<-started
					writing = step.start
					ends[step.start] = func(err error) {
						result <- err
						require.ErrorIs(t, <-done, err)
					}
				case step.refused != "":
					var refused *requestnotsent.Error
					require.ErrorAs(t, write(test.second(step.refused[0]), func() error { return nil }), &refused)
					requireRest(writing)
				case step.sent != "":
					ends[step.sent](nil)
				case step.notSent != "":
					ends[step.notSent](notSent)
				case step.register:
					require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
				}
			}
			if test.rest != "" {
				requireRest(test.rest)
			}
			after, registered := s.bw.fetchObservationMatch(observation)
			require.Equal(t, test.registered, registered)
			if registered {
				require.Equal(t, test.newer, after.generation != before.generation)
			}
			require.Empty(t, s.bw.endingFetchObservations)
		})
	}
}

// Only the error of a response tells that it was not sent when its first block
// cannot be prepared.
func TestErrStartWriting(t *testing.T) {
	unreadable := errors.New("cannot read")
	for code, response := range map[codes.Code]bool{codes.Content: true, codes.PUT: false} {
		msg := pool.NewMessage(t.Context())
		msg.SetCode(code)
		err := errStartWriting(msg, unreadable)
		require.ErrorIs(t, err, unreadable)
		var notSent *requestnotsent.Error
		require.Equal(t, response, errors.As(err, &notSent))
	}
}

// A response that the connection refuses once its registration is found was not
// sent.
func TestWriteMessageRefusedBeforeMatch(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{Port: 1}
	bw.rememberFetchObservation(newFetchObservation(remote.String(), message.Token("t"), blockProtectionIdentity{}), sendingMatch{key: testKey(1)})
	refused := errors.New("refused")
	for _, observe := range []bool{false, true} {
		response := cc.AcquireMessage(t.Context())
		response.SetCode(codes.Content)
		response.SetToken(message.Token("t"))
		if observe {
			response.SetObserve(2)
		}
		response.SetBody(bytes.NewReader(make([]byte, 3000)))
		defer responseadmission.Announce(response, func() error { return refused })()
		err := bw.WriteMessage(response, SZX1024, 64*1024, remote, func(*pool.Message) error {
			t.Error("it is written")
			return nil
		})
		require.ErrorIs(t, err, refused)
		var notSent *requestnotsent.Error
		require.ErrorAs(t, err, &notSent)
	}
}

// An error that comes before a response is handed to the transport tells that it
// was not sent; that of a request is returned as it is.
func TestWriteMessageInvalidNotSent(t *testing.T) {
	for _, test := range []struct {
		name   string
		szx    SZX
		token  message.Token
		remote net.Addr
	}{
		{name: "block size", szx: SZXBERT + 1, token: message.Token{1}},
		{name: "neither token nor peer", szx: SZX1024},
	} {
		for _, code := range []codes.Code{codes.Content, codes.GET} {
			t.Run(fmt.Sprintf("%s %v", test.name, code), func(t *testing.T) {
				r := newBlock1Receiver(t, time.Minute)
				msg := r.cc.AcquireMessage(t.Context())
				defer r.cc.ReleaseMessage(msg)
				msg.SetCode(code)
				msg.SetToken(test.token)
				err := r.bw.WriteMessage(msg, test.szx, 64*1024, test.remote, func(*pool.Message) error {
					t.Error("written")
					return nil
				})
				require.Error(t, err)
				var notSent *requestnotsent.Error
				require.Equal(t, code == codes.Content, errors.As(err, &notSent))
			})
		}
	}
}
