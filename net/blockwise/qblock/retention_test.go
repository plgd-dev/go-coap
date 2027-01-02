package qblock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlockTransferKeySizeIsIndependentOfRequestOptions(t *testing.T) {
	newRequest := func(optionCount int) *pool.Message {
		request := pool.NewMessage(context.Background())
		options := make(message.Options, optionCount)
		for i := range options {
			options[i] = message.Option{ID: 300, Value: []byte{byte(i)}}
		}
		request.SetMessage(message.Message{Code: codes.GET, Options: options})
		request.SetToken([]byte("token"))
		return request
	}

	small := newRequest(1)
	large := newRequest(5000)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	otherRemote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}

	smallQ1Key := qTransferKey(small, remote, []byte("tag"), false)
	largeQ1Key := qTransferKey(large, remote, []byte("tag"), false)
	require.Len(t, smallQ1Key, sha256.Size)
	require.Len(t, largeQ1Key, len(smallQ1Key))
	require.NotEqual(t, smallQ1Key, largeQ1Key, "distinct requests must have distinct identities")
	require.NotEqual(t, smallQ1Key, qTransferKey(small, remote, []byte("other-tag"), false))
	require.NotEqual(t, smallQ1Key, qTransferKey(small, otherRemote, []byte("tag"), false))

	smallQ2Key := q2TransferKey(small, remote)
	largeQ2Key := q2TransferKey(large, remote)
	require.Len(t, largeQ2Key, len(smallQ2Key))
	require.NotEqual(t, smallQ2Key, largeQ2Key, "distinct requests must have distinct identities")
	require.NotEqual(t, smallQ2Key, q2TransferKey(small, otherRemote))
}

func TestQBlockTransferKeySizeIsIndependentOfOSCOREOptions(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	longIDContext, err := (oscore.OptionValue{
		IDContext: bytes.Repeat([]byte{1}, 250), IDContextSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	repeated := make(message.Options, 1000)
	for i := range repeated {
		repeated[i].ID = message.OSCORE
	}
	keys := make(map[string]struct{})
	tests := map[string]message.Options{
		"none":            nil,
		"long ID Context": {{ID: message.OSCORE, Value: longIDContext}},
		"oversized":       {{ID: message.OSCORE, Value: bytes.Repeat([]byte{0xff}, 60000)}},
		"repeated":        repeated,
	}
	for name, options := range tests {
		request := pool.NewMessage(context.Background())
		request.SetMessage(message.Message{Code: codes.PUT, Options: options})
		key := qTransferKey(request, remote, []byte("tag"), false)
		require.Len(t, key, sha256.Size, name)
		require.Len(t, qTransferKey(request, remote, nil, true), sha256.Size, name)
		keys[key] = struct{}{}
	}
	require.Len(t, keys, len(tests), "distinct OSCORE options must have distinct identities")
}

func TestQBlockObserveRegistrationStoresConstantSizeIdentity(t *testing.T) {
	cc := newTestClient()
	engine := New(cc, nil)
	defer engine.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetMessage(message.Message{
		Code:    codes.GET,
		Options: make(message.Options, 5000),
	})
	for i := range request.Options() {
		request.Options()[i] = message.Option{ID: 300, Value: []byte{byte(i)}}
	}
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}

	require.NoError(t, engine.registerQObservation(request, remote, SZX16, nil))
	observation := engine.qObservations[qObservationKey(request.Token(), remote)]
	require.NotNil(t, observation)
	require.Len(t, observation.identity, sha256.Size)
	require.Equal(t, qTransferKey(request, remote, nil, true), observation.identity)
}

func TestQBlockServerRetentionCoversReceiveWindow(t *testing.T) {
	for _, age := range []uint32{0, 1, 10, 1000} {
		t.Run(fmt.Sprint(age), func(t *testing.T) {
			cc := newTestClient()
			engine := New(cc, func(err error) { t.Error(err) })
			defer engine.CloseQBlockTransfers()
			config := DefaultConfig()
			config.NonReceiveTimeout = 7 * time.Second
			require.NoError(t, engine.SetConfig(config))
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetOptionUint32(message.MaxAge, age)
			response.SetBody(bytes.NewReader(make([]byte, 32)))
			before := time.Now()
			require.NoError(t, engine.cacheQBlock2Response(context.Background(), "body", "identity",
				response, message.NonConfirmable, SZX16))
			want := min(config.NonPartialTimeout(), max(config.NonReceiveTimeout, time.Duration(age)*time.Second))
			require.WithinDuration(t, before.Add(want), engine.q2Senders["body"].expires, time.Second)
			part, _, err := engine.buildQBlock2Response(context.Background(), "body", []byte("token"), SZX16, 1)
			require.NoError(t, err)
			defer cc.ReleaseMessage(part)
			gotAge, err := part.GetOptionUint32(message.MaxAge)
			require.NoError(t, err)
			require.Equal(t, age, gotAge, "retention must not increase cache freshness")
		})
	}
}

func TestQBlock2SingleBlockResponsesDoNotRetainTransfer(t *testing.T) {
	tests := []struct {
		name           string
		code           codes.Code
		body           []byte
		requestObserve bool
	}{
		{name: "not found", code: codes.NotFound},
		{name: "not found with Observe request", code: codes.NotFound, requestObserve: true},
		{name: "small content", code: codes.Content, body: []byte("tiny")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()

			type control = struct {
				num  int64
				more bool
			}
			for i := range qEngineMaxTransfers + 1 {
				request := qTestRequest(t, fmt.Sprintf("token-%d", i), control{num: 0, more: true})
				if test.requestObserve {
					request.SetObserve(0)
				}
				writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
				err := engine.handleQBlock2(writer, request, SZX16, nil,
					func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
						var body io.ReadSeeker
						if test.body != nil {
							body = bytes.NewReader(test.body)
						}
						require.NoError(t, w.SetResponse(test.code, message.AppOctets, body))
					})
				require.NoError(t, err)

				response := writer.Message()
				require.Equal(t, test.code, response.Code())
				value, err := response.GetOptionUint32(message.QBlock2)
				require.NoError(t, err)
				_, num, more, err := DecodeQBlockOption(value)
				require.NoError(t, err)
				require.Zero(t, num)
				require.False(t, more)
				size, err := response.GetOptionUint32(message.Size2)
				require.NoError(t, err)
				require.Equal(t, uint32(len(test.body)), size)
				etag, err := response.GetOptionBytes(message.ETag)
				require.NoError(t, err, "unretained responses carry an ETag as retained ones do")
				require.NotEmpty(t, etag)
				body, err := response.ReadBody()
				require.NoError(t, err)
				require.Equal(t, test.body, body)
				require.Empty(t, engine.q2Senders)
				require.Zero(t, engine.qRetainedTransfers.Load())

				cc.ReleaseMessage(response)
				cc.ReleaseMessage(request)
			}
		})
	}
}

type singleBlockExchange struct {
	request  *pool.Message
	response *pool.Message
	calls    int
}

func runSingleBlockExchange(t *testing.T, cc *qTestTransport, engine *Engine[*qTestTransport], request *pool.Message,
	respond func(*responsewriter.ResponseWriter[*qTestTransport]),
) singleBlockExchange {
	t.Helper()
	exchange := singleBlockExchange{request: request}
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	err := engine.handleQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			exchange.calls++
			respond(w)
		})
	require.NoError(t, err)
	exchange.response = writer.Message()
	return exchange
}

func (e singleBlockExchange) release(cc *qTestTransport) {
	cc.ReleaseMessage(e.response)
	cc.ReleaseMessage(e.request)
}

func TestQBlock2SingleBlockResponseBoundary(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	for _, test := range []struct {
		size     int
		retained int
	}{
		{size: int(SZX16.Size()), retained: 0},
		{size: int(SZX16.Size()) + 1, retained: 1},
	} {
		t.Run(fmt.Sprintf("%d bytes", test.size), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()
			body := bytes.Repeat([]byte("b"), test.size)
			exchange := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token", control{num: 0, more: true}),
				func(w *responsewriter.ResponseWriter[*qTestTransport]) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
				})
			defer exchange.release(cc)
			require.Len(t, engine.q2Senders, test.retained)
			size, err := exchange.response.GetOptionUint32(message.Size2)
			require.NoError(t, err)
			require.Equal(t, uint32(test.size), size)
		})
	}
}

func TestQBlock2SingleBlockResponseKeepsTheExchange(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	for _, mode := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(mode.String(), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()
			request := qTestRequest(t, "token", control{num: 0, more: true})
			request.SetType(mode)
			exchange := runSingleBlockExchange(t, cc, engine, request,
				func(w *responsewriter.ResponseWriter[*qTestTransport]) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("tiny"))))
					w.Message().SetOptionBytes(message.ETag, []byte("handler"))
				})
			defer exchange.release(cc)
			require.Equal(t, mode, exchange.response.Type())
			require.Equal(t, message.Token("token"), exchange.response.Token())
			etag, err := exchange.response.GetOptionBytes(message.ETag)
			require.NoError(t, err)
			require.Equal(t, []byte("handler"), etag, "the ETag of the handler must be kept")
			require.Empty(t, engine.q2Senders)
		})
	}
}

func TestQBlock2SmallObserveResponseIsRetained(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()
	request := qTestRequest(t, "token", control{num: 0, more: true})
	request.SetObserve(0)
	exchange := runSingleBlockExchange(t, cc, engine, request,
		func(w *responsewriter.ResponseWriter[*qTestTransport]) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("tiny"))))
			w.Message().SetObserve(7)
		})
	defer exchange.release(cc)
	require.Len(t, engine.q2Senders, 1, "an Observe response keeps the retained path")
	require.Len(t, engine.qObservations, 1, "the observation is registered")
}

func TestQBlock2SingleBlockResponseSupersedesRetainedTransfer(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()
	body := bytes.Repeat([]byte("o"), 40)
	respond := func(w *responsewriter.ResponseWriter[*qTestTransport]) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
	}

	large := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token-a", control{num: 0, more: true}), respond)
	defer large.release(cc)
	require.Len(t, engine.q2Senders, 1)

	body = []byte("new")
	small := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token-b", control{num: 0, more: true}), respond)
	defer small.release(cc)

	// A request without a token of its own transfer looks one up by the
	// resource: it must not get the older, larger representation.
	later := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token-c", control{num: 0, more: false}), respond)
	defer later.release(cc)
	require.Equal(t, 1, later.calls, "the handler must answer instead of the superseded transfer")
	got, err := later.response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("new"), got)

	// The superseded transfer is still served to a request with its own token.
	own := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token-a", control{num: 1, more: false}), respond)
	defer own.release(cc)
	require.Zero(t, own.calls)
	got, err = own.response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("o"), 16), got)
}

// shortSizeBody reports a smaller size than it reads.
type shortSizeBody struct {
	*bytes.Reader
	size int64
}

func (b shortSizeBody) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return b.size, nil
	}
	return b.Reader.Seek(offset, whence)
}

type failingSeekBody struct{ io.Reader }

func (failingSeekBody) Seek(int64, int) (int64, error) { return 0, errors.New("seek failed") }

func TestQBlock2SingleBlockResponseRejectsAnInvalidResponse(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*pool.Message)
		err     error
	}{
		{name: "body size fails", prepare: func(m *pool.Message) {
			m.SetBody(failingSeekBody{Reader: bytes.NewReader([]byte("tiny"))})
		}},
		{name: "body longer than its size", err: ErrQBlockInvalidSize, prepare: func(m *pool.Message) {
			m.SetBody(shortSizeBody{Reader: bytes.NewReader([]byte("longer than four")), size: 4})
		}},
		{name: "invalid handler ETag", err: ErrQBlockInvalidSize, prepare: func(m *pool.Message) {
			m.SetBody(bytes.NewReader([]byte("tiny")))
			m.SetOptionBytes(message.ETag, bytes.Repeat([]byte{1}, 9))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTrackedQTestTransport()
			defer cc.requireBalancedMessages(t)
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()
			request := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(request)
			request.SetToken([]byte("token"))
			response := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			test.prepare(response)

			single, ok, err := engine.singleQBlock2Response(request, response, SZX16)
			require.Error(t, err)
			if test.err != nil {
				require.ErrorIs(t, err, test.err)
			}
			require.False(t, ok)
			require.Nil(t, single)
		})
	}
}

// TestQBlock2SingleBlockResponseIgnoresBlocksBeyondBody checks that a
// request that also asks for a block a one-block body does not have is
// answered with the block the body has, and that this newer representation,
// being sent, supersedes the retained one.
func TestQBlock2SingleBlockResponseIgnoresBlocksBeyondBody(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()
	body := bytes.Repeat([]byte("o"), 40)
	respond := func(w *responsewriter.ResponseWriter[*qTestTransport]) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
	}
	large := runSingleBlockExchange(t, cc, engine, qTestRequest(t, "token-a", control{num: 0, more: true}), respond)
	defer large.release(cc)

	body = []byte("new")
	single := runSingleBlockExchange(t, cc, engine,
		qTestRequest(t, "token-b", control{num: 0, more: true}, control{num: 1, more: false}), respond)
	defer single.release(cc)
	require.Equal(t, 1, single.calls)
	got, err := single.response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, body, got)

	request := qTestRequest(t, "token-c", control{num: 1, more: false})
	defer cc.ReleaseMessage(request)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	err = engine.handleQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) { respond(w) })
	require.ErrorIs(t, err, ErrQBlockInvalidNUM, "a superseded representation answers only its own token")
}

// A response of a handler whose first set is deferred is answered with its first
// payload, not with the whole body.
func TestQBlock2FreshResponseIsSplitWithinRecoveryWindow(t *testing.T) {
	for _, upload := range []bool{false, true} {
		t.Run(fmt.Sprintf("upload=%t", upload), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(err error) { t.Error(err) })
			defer b.CloseQBlockTransfers()
			recoveryUntil := time.Now().Add(time.Hour)
			scheduled := 0
			cc.scheduleHook = func(string) { scheduled++ }
			// Stands in for the missing-block request; q2SendMu is held here.
			cc.delayQBlockHook = func(string) {
				for _, transfer := range b.q2Senders {
					transfer.recoveryUntil = recoveryUntil
				}
			}
			// exchange sends the request once more and returns what answers it.
			exchange := func() *pool.Message {
				request := qTestRequest(t, q2TestTokenAlpha, q2Control{num: 0, more: true})
				if upload {
					request.SetCode(codes.FETCH)
					require.NoError(t, request.SetRequestTag([]byte("tag")))
					request.SetOptionUint32(message.QBlock1, 0)
					request.SetOptionUint32(message.Size1, 3)
					request.SetBody(bytes.NewReader([]byte("all")))
				}
				w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
				require.True(t, b.Handle(w, request, SZX16, nil,
					func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
						require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 128))))
					}))
				return w.Message()
			}
			requireFirstPayload := func(response *pool.Message) {
				defer cc.ReleaseMessage(response)
				require.True(t, response.IsModified())
				require.Zero(t, q2BlockNum(t, response))
				size, err := response.BodySize()
				require.NoError(t, err)
				require.Equal(t, SZX16.Size(), size)
			}
			requireFirstPayload(exchange())
			require.Equal(t, 1, scheduled, "only the payloads after the first are scheduled")
			if upload {
				// The response stored for a repeated payload of the body.
				requireFirstPayload(exchange())
			}

			require.Len(t, cc.jobs, 1)
			for key, job := range cc.jobs {
				delete(cc.jobs, key)
				require.NoError(t, job.run())
				require.Equal(t, recoveryUntil, cc.jobs[key].deadline, "the open recovery window must hold back the rest of the set")
			}
			require.Empty(t, cc.sent)
			q2OnlyTransfer(t, b).recoveryUntil = time.Time{}
			require.Equal(t, q2Range(1, 7), runQ2Jobs(t, cc))
		})
	}
}

// So is one whose transfer was replaced by one of the other message type.
func TestQBlock2FreshResponseIsSplitAfterReplacementOfOtherType(t *testing.T) {
	for _, wholeBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("wholeBody=%t", wholeBody), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(err error) { t.Error(err) })
			defer b.CloseQBlockTransfers()
			request := qTestRequest(t, q2TestTokenAlpha, q2Control{num: 0, more: wholeBody})
			w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()

			load := q2ResponseLoadContext{key: "key", szx: SZX16, claim: &qObservationClaim{}}
			response, built, single, err := b.loadQ2Response(w, request, load,
				func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 128))))
				})
			require.NoError(t, err)
			newer := pool.NewMessage(context.Background())
			newer.SetCode(codes.Content)
			newer.SetBody(bytes.NewReader(bytes.Repeat([]byte{2}, 128)))
			require.NoError(t, b.cacheQBlock2Response(context.Background(), load.key, "", newer, message.Confirmable, SZX16))
			require.NoError(t, b.respondQBlock2(w, request, load, response, built, single))

			payload, err := w.Message().ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{1}, int(SZX16.Size())), payload)
			require.Empty(t, cc.jobs, "the CON body must not send any payload for a NON request")
			require.EqualValues(t, -1, q2OnlyTransfer(t, b).sentPrefix)
		})
	}
}
