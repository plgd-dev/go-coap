package blockwise

import (
	"bytes"
	"strconv"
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

// A request that uploads a body in Block1 blocks starts a new exchange, so it
// cannot ask for a later block of a response either.
func TestBlock2BodyMethodContinuationWithBlock1RequiresStoredResponse(t *testing.T) {
	const noBlock1 = -1
	type block struct {
		block1, block2 int64
		code           codes.Code
	}
	for _, method := range []codes.Code{codes.FETCH, codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		for _, test := range []struct {
			name      string
			blocks    []block
			delivered bool
		}{
			{"single Block1", []block{{0x06, 0x16, codes.RequestEntityIncomplete}}, false},
			{"first Block1", []block{{0x0e, 0x16, codes.RequestEntityIncomplete}}, false},
			{"last Block1", []block{{0x0e, 0x06, codes.Continue}, {0x16, 0x16, codes.RequestEntityIncomplete}}, false},
			{"number over the limit", []block{{noBlock1, 0xfffff0, codes.RequestEntityIncomplete}}, false},
			{"number over the limit with Block1", []block{{0x06, 0xfffff0, codes.RequestEntityIncomplete}}, false},
			{"first block", []block{{0x0e, 0x06, codes.Continue}, {0x16, 0x06, codes.Changed}}, true},
		} {
			t.Run(method.String()+"/"+test.name, func(t *testing.T) {
				r := newBlock1Receiver(t, time.Minute)
				delivered := false
				for _, b := range test.blocks {
					req := r.cc.AcquireMessage(t.Context())
					req.SetCode(method)
					req.SetToken(r.token)
					req.SetOptionUint32(message.Block2, uint32(b.block2))
					if b.block1 != noBlock1 {
						req.SetOptionUint32(message.Block1, uint32(b.block1))
						req.SetBody(bytes.NewReader(make([]byte, testBlock1Size)))
					}
					w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
					w.Message().SetToken(r.token)
					r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
						delivered = true
						require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
					})
					require.Equal(t, b.code, w.Message().Code())
					r.cc.ReleaseMessage(w.Message())
					r.cc.ReleaseMessage(req)
				}
				require.Equal(t, test.delivered, delivered)
			})
		}
	}
}

// The handler of a GET regenerates the representation for a later block. One
// that has become shorter than a block is the new representation, and is sent
// whole, without Block2.
func TestShortResponseToLaterBlock(t *testing.T) {
	for _, size := range []int{0, 10} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			req := r.cc.AcquireMessage(t.Context())
			defer r.cc.ReleaseMessage(req)
			req.SetCode(codes.GET)
			req.SetToken(r.token)
			req.SetOptionUint32(message.Block2, 0x16)
			w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
			defer func() { r.cc.ReleaseMessage(w.Message()) }()
			w.Message().SetToken(r.token)
			r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, size))))
			})
			require.Equal(t, codes.Content, w.Message().Code())
			require.False(t, w.Message().HasOption(message.Block2))
			got, err := w.Message().BodySize()
			require.NoError(t, err)
			require.Equal(t, int64(size), got)
		})
	}
}

func TestResponseBlock1OfHandlerIsReplaced(t *testing.T) {
	for _, test := range []struct {
		code  codes.Code
		block uint32
	}{
		{codes.ResponseClassMin, 0x16},
		{codes.Changed, 0x16},
		{codes.BadRequest, 0x16},
		{codes.RequestEntityTooLarge, 0x0e},
	} {
		t.Run(test.code.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			for num, value := range []uint32{0x0e, 0x16} {
				req := r.cc.AcquireMessage(t.Context())
				req.SetCode(codes.PUT)
				req.SetToken(r.token)
				req.SetOptionUint32(message.Block1, value)
				req.SetBody(bytes.NewReader(make([]byte, testBlock1Size)))
				w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
				w.Message().SetToken(r.token)
				r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
					require.NoError(t, w.SetResponse(test.code, message.TextPlain, nil, message.Option{ID: message.Block1, Value: []byte{0x0e}}))
				})
				if num == 0 {
					require.Equal(t, codes.Continue, w.Message().Code())
					continue
				}
				require.Equal(t, test.code, w.Message().Code())
				block, err := w.Message().GetOptionUint32(message.Block1)
				require.NoError(t, err)
				require.Equal(t, test.block, block)
			}
		})
	}
}
