package qblock

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlock2HandlerReceivesRequestMetadata(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetToken([]byte("metadata"))
	request.SetMessageID(42)
	request.SetSequence(123)
	controlMessage := &coapNet.ControlMessage{IfIndex: 7}
	request.SetControlMessage(controlMessage)
	request.SetBody(bytes.NewReader([]byte("request body")))
	require.NoError(t, request.SetPath("/resource"))
	require.NoError(t, request.SetRequestTag([]byte("metadata")))
	value, err := EncodeQBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)

	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	handlerCalled := false
	err = b.handleQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], handlerRequest *pool.Message) {
			handlerCalled = true
			require.Equal(t, int32(42), handlerRequest.MessageID())
			require.Equal(t, uint64(123), handlerRequest.Sequence())
			require.Same(t, controlMessage, handlerRequest.ControlMessage())
			require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader([]byte("response"))))
		})
	require.NoError(t, err)
	require.True(t, handlerCalled)
}

type trackedQTestTransport struct {
	*qTestTransport
	mu       sync.Mutex
	acquired map[qTestMessageAcquisition]int
	released map[qTestMessageAcquisition]int
}

type qTestMessageAcquisition struct {
	message    *pool.Message
	generation uint64
}

const q2TestIdentity = "identity"

func newTrackedQTestTransport() *trackedQTestTransport {
	return &trackedQTestTransport{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
		acquired:       make(map[qTestMessageAcquisition]int),
		released:       make(map[qTestMessageAcquisition]int),
	}
}

func (c *trackedQTestTransport) AcquireMessage(ctx context.Context) *pool.Message {
	msg := c.testClient.AcquireMessage(ctx)
	key := qTestMessageAcquisition{message: msg, generation: msg.Generation()}
	c.mu.Lock()
	c.acquired[key]++
	c.mu.Unlock()
	return msg
}

func (c *trackedQTestTransport) ReleaseMessage(msg *pool.Message) {
	key := qTestMessageAcquisition{message: msg, generation: msg.Generation()}
	c.mu.Lock()
	if c.acquired[key] > 0 {
		c.released[key]++
	}
	c.mu.Unlock()
	c.testClient.ReleaseMessage(msg)
}

func (c *trackedQTestTransport) ReleaseMessageIfNotHijacked(msg *pool.Message, generation uint64) {
	if msg.IsHijacked() {
		return
	}
	key := qTestMessageAcquisition{message: msg, generation: generation}
	c.mu.Lock()
	tracked := c.acquired[key] > 0
	alreadyReleased := c.released[key] > 0
	if !tracked || alreadyReleased {
		c.mu.Unlock()
		if tracked {
			return
		}
		c.p.ReleaseMessageIfNotHijacked(msg, generation)
		return
	}
	c.released[key]++
	c.mu.Unlock()
	c.p.ReleaseMessageIfNotHijacked(msg, generation)
}

func (c *trackedQTestTransport) requireBalancedMessages(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for acquisition, count := range c.acquired {
		require.Equal(t, count, c.released[acquisition],
			"message %p generation %d must be released once per acquisition",
			acquisition.message, acquisition.generation)
	}
}

// TestQBlock2RecoveryKeepsOSCOREIdentity checks that a cached Q-Block2 response
// is only recovered by requests authenticated under the same OSCORE identity.
func TestQBlock2RecoveryKeepsOSCOREIdentity(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}

	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	clientAContextA := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true,
	}
	clientAContextB := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true,
	}
	clientAContextAbsent := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	clientAContextEmpty := oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true}

	for _, tt := range []struct {
		name      string
		firstInfo *oscore.RequestInfo
		info      *oscore.RequestInfo
		token     string
		recovers  bool
	}{
		{name: "same identity same token", info: &clientA, token: q2TestTokenAlpha, recovers: true},
		{name: "same identity changed token", info: &clientA, token: q2TestTokenBeta, recovers: true},
		{name: "other identity same token", info: &clientB, token: q2TestTokenAlpha},
		{name: "other identity new token", info: &clientB, token: q2TestTokenBeta},
		{name: "plaintext same token", token: q2TestTokenAlpha},
		{name: "plaintext new token", token: q2TestTokenBeta},
		{
			name: "same recipient different ID Context", firstInfo: &clientAContextA,
			info: &clientAContextB, token: q2TestTokenAlpha,
		},
		{
			name: "absent versus empty ID Context", firstInfo: &clientAContextAbsent,
			info: &clientAContextEmpty, token: q2TestTokenAlpha,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			var served []oscore.RequestInfo
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				info, _ := oscore.RequestInfoFromContext(r.Context())
				served = append(served, info)
				body := bytes.Repeat([]byte{byte(len(served))}, 64)
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
			}
			invoke := func(token string, num int64, more bool, info *oscore.RequestInfo) (*pool.Message, error) {
				req := qTestRequest(t, token, control{num, more})
				if info != nil {
					req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
				}
				w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
				err := b.handleQBlock2(w, req, SZX16, nil, handler)
				cc.ReleaseMessage(req)
				return w.Message(), err
			}

			firstInfo := tt.firstInfo
			if firstInfo == nil {
				firstInfo = &clientA
			}
			first, err := invoke(q2TestTokenAlpha, 0, true, firstInfo)
			require.NoError(t, err)
			cc.ReleaseMessage(first)
			require.Len(t, served, 1)

			second, err := invoke(tt.token, 1, false, tt.info)
			defer cc.ReleaseMessage(second)
			if tt.recovers {
				require.NoError(t, err)
				require.Len(t, served, 1)
				body, readErr := io.ReadAll(second.Body())
				require.NoError(t, readErr)
				require.Equal(t, bytes.Repeat([]byte{1}, 16), body)
				return
			}
			require.ErrorIs(t, err, ErrQBlockInvalidNUM,
				"recovery read the cached response of another identity")
			require.Len(t, served, 1)
		})
	}
}

func TestQBlock2CacheIdentitySurvivesHandlerRequestReuse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		r.SetToken([]byte(q2TestTokenBeta))
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), clientB))
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
	}
	firstRequest := qTestRequest(t, q2TestTokenAlpha, struct {
		num  int64
		more bool
	}{0, true})
	firstRequest.SetContext(oscore.ContextWithRequestInfo(firstRequest.Context(), clientA))
	firstWriter := responsewriter.New(cc.AcquireMessage(firstRequest.Context()), cc)
	require.NoError(t, b.handleQBlock2(firstWriter, firstRequest, SZX16, nil, handler))
	require.Equal(t, message.Token(q2TestTokenAlpha), firstWriter.Message().Token(),
		"response construction must use the original token even if the handler mutates its request")
	cc.ReleaseMessage(firstRequest)
	cc.ReleaseMessage(firstWriter.Message())

	resumeTransfer := func(info oscore.RequestInfo) error {
		request := qTestRequest(t, q2TestTokenBeta, struct {
			num  int64
			more bool
		}{1, false})
		defer cc.ReleaseMessage(request)
		request.SetContext(oscore.ContextWithRequestInfo(request.Context(), info))
		writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
		defer cc.ReleaseMessage(writer.Message())
		err := b.handleQBlock2(writer, request, SZX16, nil, handler)
		if err == nil {
			body, readErr := io.ReadAll(writer.Message().Body())
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
		}
		return err
	}

	require.ErrorIs(t, resumeTransfer(clientB), ErrQBlockInvalidNUM,
		"identity B must not recover A's cached body after the handler changes the context")
	require.NoError(t, resumeTransfer(clientA),
		"identity A must recover with a changed token after the handler context mutation")
}

func TestQBlock2BodyRequestHandlerCanMutateAndReleaseRequest(t *testing.T) {
	for _, code := range []codes.Code{codes.POST, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
			clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

			request := qTestRequest(t, q2TestTokenAlpha, struct {
				num  int64
				more bool
			}{0, true})
			request.SetCode(code)
			request.SetBody(bytes.NewReader([]byte("body payload")))
			request.SetContext(oscore.ContextWithRequestInfo(request.Context(), clientA))
			defer cc.ReleaseMessage(request)
			writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
			defer cc.ReleaseMessage(writer.Message())
			handlerCalls := 0
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				handlerCalls++
				require.Equal(t, []byte("body payload"), func() []byte {
					body, readErr := io.ReadAll(r.Body())
					require.NoError(t, readErr)
					return body
				}())
				r.SetToken([]byte(q2TestTokenBeta))
				r.SetContext(oscore.ContextWithRequestInfo(r.Context(), clientB))
				r.SetBody(bytes.NewReader([]byte("mutated body")))
				cc.ReleaseMessage(r)

				// Reuse the handler-owned message before loadQ2Response resumes.
				reused := cc.AcquireMessage(t.Context())
				reused.SetToken([]byte("reused-token"))
				reused.SetContext(oscore.ContextWithRequestInfo(reused.Context(), clientB))
				reused.SetBody(bytes.NewReader([]byte("reused body")))
				cc.ReleaseMessage(reused)

				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
					bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
			}

			err := b.handleQBlock2(writer, request, SZX16, nil, handler)
			require.NoError(t, err)

			require.Equal(t, 1, handlerCalls)
			require.Equal(t, message.Token(q2TestTokenAlpha), writer.Message().Token(),
				"response must use the immutable request snapshot, not the handler-owned message")
			body, readErr := io.ReadAll(writer.Message().Body())
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)

			keyRequest := qTestRequest(t, q2TestTokenAlpha)
			keyRequest.SetCode(code)
			keyRequest.SetContext(oscore.ContextWithRequestInfo(keyRequest.Context(), clientA))
			key := q2TransferKey(keyRequest, nil)
			cc.ReleaseMessage(keyRequest)
			transfer := b.q2Senders[key]
			require.NotNil(t, transfer, "cached response must retain the original request key")
			require.Equal(t, q2TransferKey(request, nil), key)
			require.Len(t, b.q2Senders, 1, "handler mutation must not create another cached transfer")
		})
	}
}

func TestLoadQ2ResponseReleasesHandlerRequestWhenBodyCopyFails(t *testing.T) {
	cc := newTrackedQTestTransport()
	defer cc.requireBalancedMessages(t)
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	copyErr := errors.New("request body copy failed")
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	request.SetBody(&copyRequestBodySeeker{
		reader: bytes.NewReader([]byte("body payload")), failSeekCall: 1, seekErr: copyErr,
	})
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	handlerCalls := 0
	response, _, _, err := b.loadQ2Response(writer, request, q2ResponseLoadContext{
		key: "copy-failure", identity: q2TestIdentity, szx: SZX16, num: 0,
	}, func(*responsewriter.ResponseWriter[*trackedQTestTransport], *pool.Message) {
		handlerCalls++
	})
	require.ErrorIs(t, err, copyErr)
	require.Nil(t, response)
	require.Zero(t, handlerCalls, "the handler must not run when its request body cannot be copied")
}

func TestHandleQBlock2BorrowedBodyPreservesOriginal(t *testing.T) {
	cc := newTrackedQTestTransport()
	defer cc.requireBalancedMessages(t)
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	body := bytes.NewReader([]byte("query body"))
	request.SetBody(body)
	_, err := body.Seek(2, io.SeekStart)
	require.NoError(t, err)
	value, err := EncodeQBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()

	handlerCalled := false
	err = b.handleQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*trackedQTestTransport], handlerRequest *pool.Message) {
			handlerCalled = true
			handlerBody, readErr := handlerRequest.ReadBody()
			require.NoError(t, readErr)
			require.Equal(t, []byte("query body"), handlerBody)
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
				bytes.NewReader(bytes.Repeat([]byte("A"), 32))))
		})
	require.NoError(t, err)
	require.True(t, handlerCalled)

	position, err := body.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.EqualValues(t, 2, position, "copying the handler body must restore the borrowed seeker position")
	remaining, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, []byte("ery body"), remaining,
		"releasing the Q-Block2 metadata clone must not invalidate the caller's body")
}

func TestHandleOversizedQBlock2PreservesBodyPosition(t *testing.T) {
	cc := newTrackedQTestTransport()
	defer cc.requireBalancedMessages(t)
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.FETCH)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	body := bytes.NewReader([]byte("query body"))
	request.SetBody(body)
	_, err := body.Seek(2, io.SeekStart)
	require.NoError(t, err)
	value, err := EncodeQBlockOption(SZX32, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()

	handlerCalled := false
	err = b.handleQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*trackedQTestTransport], handlerRequest *pool.Message) {
			handlerCalled = true
			handlerBody, readErr := handlerRequest.ReadBody()
			require.NoError(t, readErr)
			require.Equal(t, []byte("query body"), handlerBody,
				"negotiating down from an oversized SZX must deliver the complete request body")
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
				bytes.NewReader(bytes.Repeat([]byte("A"), 32))))
		})
	require.NoError(t, err)
	require.True(t, handlerCalled)
	position, err := body.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.EqualValues(t, 2, position,
		"the recursive oversized-SZX path must restore the shared body's original position")
}

func TestLoadQ2ResponseDoesNotReleaseHijackedHandlerRequest(t *testing.T) {
	cc := newTrackedQTestTransport()
	defer cc.requireBalancedMessages(t)
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.FETCH)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	request.SetBody(bytes.NewReader([]byte("query body")))
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	var hijacked *pool.Message
	response, _, _, err := b.loadQ2Response(writer, request, q2ResponseLoadContext{
		key: "hijacked-handler-request", identity: q2TestIdentity, szx: SZX16, num: 0,
	}, func(w *responsewriter.ResponseWriter[*trackedQTestTransport], r *pool.Message) {
		hijacked = r
		r.Hijack()
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 32))))
	})
	require.NoError(t, err)
	require.NotNil(t, hijacked)
	require.True(t, hijacked.IsHijacked())
	cc.ReleaseMessage(hijacked)
	cc.ReleaseMessage(response)
}

func TestLoadQ2ResponseReleasesResetHandlerRequest(t *testing.T) {
	cc := newTrackedQTestTransport()
	defer cc.requireBalancedMessages(t)
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	request.SetBody(bytes.NewReader([]byte("body payload")))
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	response, _, _, err := b.loadQ2Response(writer, request, q2ResponseLoadContext{
		key: "reset-handler-request", identity: q2TestIdentity, szx: SZX16, num: 0,
	}, func(w *responsewriter.ResponseWriter[*trackedQTestTransport], r *pool.Message) {
		r.Reset()
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 32))))
	})
	require.NoError(t, err)
	cc.ReleaseMessage(response)
}
