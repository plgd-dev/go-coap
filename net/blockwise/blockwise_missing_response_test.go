package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

func TestBlock2BodyMethodContinuationRequiresStoredResponse(t *testing.T) {
	const (
		missing = iota
		expired
		ambiguous
		matched
		changedToken
		nilRemote
	)
	methods := []codes.Code{codes.FETCH, codes.POST, codes.PUT, codes.PATCH, codes.IPATCH}
	for _, method := range methods {
		t.Run(method.String(), func(t *testing.T) {
			for _, scenario := range []struct {
				name string
				kind int
			}{
				{"missing", missing},
				{"expired", expired},
				{"ambiguous", ambiguous},
				{"matched", matched},
				{"new token", changedToken},
				{"nil remote", nilRemote},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					r := newBlock1Receiver(t, time.Minute)
					remote := r.remote
					if scenario.kind == nilRemote {
						remote = nil
					}
					body := bytes.Repeat([]byte{0x42}, 2*testBlock1Size+100)
					calls := 0
					handler := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
						calls++
						requestBody, err := req.ReadBody()
						require.NoError(t, err)
						require.Equal(t, []byte("query"), requestBody)
						require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
					}
					send := func(token message.Token, continuation bool) (codes.Code, []byte) {
						req := r.cc.AcquireMessage(t.Context())
						defer r.cc.ReleaseMessage(req)
						req.SetCode(method)
						req.SetToken(token)
						require.NoError(t, req.SetPath("/resource"))
						if continuation {
							block, err := EncodeBlockOption(SZX1024, 1, false)
							require.NoError(t, err)
							req.SetOptionUint32(message.Block2, block)
						} else {
							req.SetBody(bytes.NewReader([]byte("query")))
						}
						w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
						defer func() { r.cc.ReleaseMessage(w.Message()) }()
						w.Message().SetToken(token)
						r.bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
						var payload []byte
						if w.Message().Body() != nil {
							var err error
							payload, err = w.Message().ReadBody()
							require.NoError(t, err)
						}
						return w.Message().Code(), payload
					}

					initialToken := message.Token{1}
					if scenario.kind == expired || scenario.kind == ambiguous || scenario.kind == matched || scenario.kind == changedToken {
						code, payload := send(initialToken, false)
						require.Equal(t, codes.Content, code)
						require.Equal(t, body[:testBlock1Size], payload)
					}
					if scenario.kind == expired {
						r.bw.sendingMessagesCache.Range(func(_ blockwiseKey, el *cache.Element[*sendingMessage]) bool {
							el.ValidUntil.Store(time.Now().Add(-time.Second))
							return true
						})
					}
					if scenario.kind == ambiguous {
						code, _ := send(message.Token{2}, false)
						require.Equal(t, codes.Content, code)
					}
					token := message.Token{3}
					if scenario.kind == matched || scenario.kind == expired {
						token = initialToken
					}
					code, payload := send(token, true)
					if scenario.kind == matched || scenario.kind == changedToken {
						require.Equal(t, codes.Content, code)
						require.Equal(t, body[testBlock1Size:2*testBlock1Size], payload)
						require.Equal(t, 1, calls)
						return
					}
					require.Equal(t, codes.RequestEntityIncomplete, code)
					switch scenario.kind {
					case ambiguous:
						require.Equal(t, 2, calls)
					case expired:
						require.Equal(t, 1, calls)
					default:
						require.Zero(t, calls)
					}
				})
			}
		})
	}
}

// A request sent with Do whose stored response has expired gets 4.08 for its
// next continuation, and not a block of the response to another request that
// differs from it only in the payload.
func TestExpiredBlock2ContinuationDoesNotReadAnotherResponse(t *testing.T) {
	for _, method := range []codes.Code{codes.FETCH, codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		t.Run(method.String(), func(t *testing.T) {
			server := newBlock1Receiver(t, time.Minute)
			client := New(newTestClient(), time.Minute, func(error) {}, nil)
			serve := func(req *pool.Message) *pool.Message {
				w := responsewriter.New(pool.NewMessage(t.Context()), server.cc)
				w.Message().SetToken(req.Token())
				server.bw.Handle(w, req, SZX1024, 64*1024, server.remote, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					user, err := r.ReadBody()
					require.NoError(t, err)
					require.NoError(t, w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(bytes.Repeat(user, 3*testBlock1Size))))
				})
				return w.Message()
			}
			do := func(token byte, user string, exchange func(*pool.Message) (*pool.Message, error)) *pool.Message {
				req := pool.NewMessage(t.Context())
				req.SetCode(method)
				req.SetToken(message.Token{token})
				req.MustSetPath("/statement")
				req.SetBody(bytes.NewReader([]byte(user)))
				resp, err := client.Do(req, SZX1024, 64*1024, server.remote, exchange)
				require.NoError(t, err)
				require.False(t, req.HasOption(message.RequestTag))
				return resp
			}
			continueAfter := func(block *pool.Message) *pool.Message {
				continuation := responsewriter.New(pool.NewMessage(t.Context()), client.cc)
				client.Handle(continuation, block, SZX1024, 64*1024, server.remote, nil)
				return serve(continuation.Message())
			}

			resp := do(1, "b", func(req *pool.Message) (*pool.Message, error) {
				block0 := serve(req)
				// While the response is stored, the continuation reads its own
				// next block.
				block1 := continueAfter(block0)
				body, err := block1.ReadBody()
				require.NoError(t, err)
				require.Equal(t, bytes.Repeat([]byte("b"), testBlock1Size), body)

				server.bw.sendingMessagesCache.Range(func(_ blockwiseKey, el *cache.Element[*sendingMessage]) bool {
					el.ValidUntil.Store(time.Now().Add(-time.Second))
					return true
				})
				// The other request stops after block 0, which leaves its
				// response stored on the server.
				do(2, "a", func(req *pool.Message) (*pool.Message, error) { return serve(req), nil })
				return continueAfter(block1), nil
			})
			require.Equal(t, codes.RequestEntityIncomplete, resp.Code())
		})
	}
}
