package blockwise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testNameSZX16   = "SZX16"
	testNameSZX32   = "SZX32"
	testNameSZX64   = "SZX64"
	testNameSZX128  = "SZX128"
	testNameSZX256  = "SZX256"
	testNameSZX512  = "SZX512"
	testNameSZX1024 = "SZX1024"
	testNameSZXBERT = "SZXBERT"
)

type testmessage struct {
	code     codes.Code
	ctx      context.Context
	token    message.Token
	options  message.Options
	payload  io.ReadSeeker
	sequence uint64
}

func toPoolMessage(m *testmessage) *pool.Message {
	msg := pool.NewMessage(m.ctx)
	msg.SetCode(m.code)
	msg.SetToken(m.token)
	msg.ResetOptionsTo(m.options)
	msg.SetBody(m.payload)
	msg.SetSequence(m.sequence)
	return msg
}

func fromPoolMessage(m *pool.Message) *testmessage {
	opts := m.Options()
	if len(opts) == 0 {
		opts = nil
	}
	ctx := m.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(responseFailureKey{}) != nil {
		// The context Do gives the request while it waits for the response;
		// the requests of these tests have the background context.
		ctx = context.Background()
	}
	return &testmessage{
		code:     m.Code(),
		ctx:      ctx,
		token:    m.Token(),
		options:  opts,
		payload:  m.Body(),
		sequence: m.Sequence(),
	}
}

type testClient struct {
	p *pool.Pool
	// acquired holds the messages acquired and not released yet.
	acquired sync.Map
}

func newTestClient() *testClient {
	return &testClient{
		p: pool.New(100, 1024),
	}
}

func (c *testClient) AcquireMessage(ctx context.Context) *pool.Message {
	m := c.p.AcquireMessage(ctx)
	c.acquired.Store(m, struct{}{})
	return m
}

func (c *testClient) ReleaseMessage(m *pool.Message) {
	c.acquired.Delete(m)
	c.p.ReleaseMessage(m)
}

// acquiredMessages counts the messages acquired and not released yet.
func (c *testClient) acquiredMessages() int {
	n := 0
	c.acquired.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}

func makeDo[C Client](t *testing.T, sender, receiver *BlockWise[C], senderMaxSZX SZX, senderMaxMessageSize uint32, receiverMaxSZX SZX, receiverMaxMessageSize uint32, next func(*responsewriter.ResponseWriter[C], *pool.Message)) func(*pool.Message) (*pool.Message, error) {
	return func(req *pool.Message) (*pool.Message, error) {
		c := make(chan *pool.Message)
		var requestTag []byte
		go func() {
			var roReq *pool.Message
			roReq = req
			for {
				if roReq.HasOption(message.RequestTag) {
					tag, err := roReq.RequestTag()
					assert.NoError(t, err)
					if requestTag == nil {
						requestTag = append([]byte(nil), tag...)
					}
					assert.Equal(t, requestTag, tag)
				}
				var resp *pool.Message
				receiverResp := responsewriter.New(receiver.cc.AcquireMessage(roReq.Context()), receiver.cc)
				receiver.Handle(receiverResp, roReq, senderMaxSZX, senderMaxMessageSize, nil, next)
				t.Logf("receiver.Handle - receiverResp %v senderResp.Message: %v\n", receiverResp.Message(), roReq)
				senderResp := responsewriter.New(sender.cc.AcquireMessage(roReq.Context()), sender.cc)
				sender.Handle(senderResp, receiverResp.Message(), receiverMaxSZX, receiverMaxMessageSize, nil, func(_ *responsewriter.ResponseWriter[C], r *pool.Message) {
					resp = r
				})
				t.Logf("sender.Handle - senderResp %v receiverResp.Message: %v\n", senderResp.Message(), receiverResp.Message())
				if resp != nil {
					c <- resp
					return
				}
				roReq = senderResp.Message()
			}
		}()
		resp := <-c
		return resp, nil
	}
}

func TestBlockWiseDo(t *testing.T) {
	sender := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	receiver := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	getETag := func(size int) []byte {
		etag, err := message.GetETag(bytes.NewReader(make([]byte, size)))
		require.NoError(t, err)
		return etag
	}
	type args struct {
		r              *testmessage
		szx            SZX
		maxMessageSize int64
		do             func(req *pool.Message) (*pool.Message, error)
	}
	tests := []struct {
		name    string
		args    args
		want    *testmessage
		wantErr bool
	}{
		{
			name: "SZX16-SZX16",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 128)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				do: makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size()), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 128)),
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Changed,
							payload: bytes.NewReader(make([]byte, 17)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{2},
				code:    codes.Changed,
				payload: memfile.New(make([]byte, 17)),
			},
		},
		{
			name: "SZX16-SZX1024",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 128)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				do: makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX1024, uint32(SZX1024.Size()), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 128)),
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Changed,
							payload: bytes.NewReader(make([]byte, 17)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{2},
				code:    codes.Changed,
				payload: memfile.New(make([]byte, 17)),
			},
		},
		{
			name: "SZXBERT-SZXBERT",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{'B', 'E', 'R', 'T'},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 11111)),
				},
				szx:            SZXBERT,
				maxMessageSize: SZXBERT.Size() * 2,
				do: makeDo(t, sender, receiver, SZXBERT, uint32(SZXBERT.Size()*2), SZXBERT, uint32(SZXBERT.Size()*2), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{'B', 'E', 'R', 'T'},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 11111)),
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Changed,
							payload: bytes.NewReader(make([]byte, 22222)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{'B', 'E', 'R', 'T'},
				code:    codes.Changed,
				payload: memfile.New(make([]byte, 22222)),
			},
		},

		{
			name: "PUT-SZX16-SZX16",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.PUT,
					payload: bytes.NewReader(make([]byte, 128)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				do: makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size()), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.PUT,
						payload: memfile.New(make([]byte, 128)),
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Created,
							payload: bytes.NewReader(make([]byte, 17)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{2},
				code:    codes.Created,
				payload: memfile.New(make([]byte, 17)),
			},
		},
		{
			name: "GET-SZX16-SZX16",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.GET,
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				do: makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size()), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.GET,
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Content,
							payload: bytes.NewReader(make([]byte, 399)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{2},
				options: message.Options{{ID: message.ETag, Value: getETag(399)}},
				code:    codes.Content,
				payload: memfile.New(make([]byte, 399)),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := toPoolMessage(tt.args.r)
			got, err := sender.Do(req, tt.args.szx, uint32(tt.args.maxMessageSize), nil, tt.args.do)
			require.False(t, req.HasOption(message.RequestTag),
				"generated Request-Tag must not leak into the caller's message")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			receivingMessagesCache := sender.receivingMessagesCache.LoadAndDeleteAll()
			require.Empty(t, receivingMessagesCache)
			sendingMessagesCache := sender.sendingMessagesCache.LoadAndDeleteAll()
			require.Empty(t, sendingMessagesCache)
			require.NoError(t, err)
			assert.Equal(t, tt.want, fromPoolMessage(got))
		})
	}
}

// Only the first Block2 block of a notification is a notification (RFC 7959
// §2.6), also when the server repeats Observe in the later blocks.
func TestBlockWiseFetchObserveDoKeepsObservationToken(t *testing.T) {
	for _, observeInEveryBlock := range []bool{false, true} {
		t.Run(fmt.Sprintf("observeInEveryBlock=%t", observeInEveryBlock), func(t *testing.T) {
			sender := New(newTestClient(), time.Hour, func(err error) { t.Error(err) }, nil)
			receiver := New(newTestClient(), time.Hour, func(err error) { t.Error(err) }, nil)
			token := message.Token{0x42}
			responseBody := bytes.Repeat([]byte("fetch-observe"), 32)
			handlerCalls := 0
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.FETCH)
			req.SetToken(token)
			require.NoError(t, req.SetPath("/resource"))
			req.SetContentFormat(message.AppJSON)
			req.SetObserve(0)
			req.SetBody(bytes.NewReader([]byte("query")))

			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			do := func(req *pool.Message) (*pool.Message, error) {
				for {
					receiverResponse := responsewriter.New(receiver.cc.AcquireMessage(req.Context()), receiver.cc)
					receiver.Handle(receiverResponse, req, SZX128, 1024, remote,
						func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
							handlerCalls++
							require.Equal(t, codes.FETCH, r.Code())
							body, readErr := r.ReadBody()
							require.NoError(t, readErr)
							require.Equal(t, []byte("query"), body)
							require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)))
							w.Message().SetToken(r.Token())
							w.Message().SetObserve(1)
						})
					if observeInEveryBlock {
						// Some servers repeat Observe in every Block2 response.
						receiverResponse.Message().SetObserve(1)
					}
					clientResponse := responsewriter.New(sender.cc.AcquireMessage(req.Context()), sender.cc)
					var response *pool.Message
					sender.Handle(clientResponse, receiverResponse.Message(), SZX128, 1024, remote,
						func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
							response = r
						})
					if response != nil {
						return response, nil
					}
					req = clientResponse.Message()
					// RFC 7252 §5.3.1: the observation token stays in use, so continuations need their own.
					require.NotEqual(t, token, req.Token(), "Block2 continuation must not reuse the observation token")
				}
			}

			got, err := sender.Do(req, SZX128, 1024, remote, do)
			require.NoError(t, err)
			defer sender.cc.ReleaseMessage(got)
			require.Equal(t, token, got.Token(), "reassembled FETCH Observe notification must carry the observation token")
			require.Equal(t, codes.Content, got.Code())
			body, err := got.ReadBody()
			require.NoError(t, err)
			require.Equal(t, responseBody, body)
			require.Equal(t, 1, handlerCalls, "Block2 continuations must use the cached FETCH response")
		})
	}
}

// Regression test for the nil-body continuation panic reported by Copperfault LLC.
func TestCreateSendingMessageWithoutBody(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	sendingMessage := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(sendingMessage)
	sendingMessage.SetCode(codes.GET)
	sendingMessage.SetToken(message.Token{0x01, 0x02, 0x03})

	if size, err := sendingMessage.BodySize(); err != nil || size != 0 {
		t.Fatalf("expected BodySize()==(0, nil), got (%d, %v)", size, err)
	}
	require.Nil(t, sendingMessage.Body())
	block, err := EncodeBlockOption(SZX16, 0, false)
	require.NoError(t, err)

	sendMessage, more, err := bw.createSendingMessage(sendingMessage, SZX128, 1024, block)
	require.ErrorContains(t, err, "body is nil")
	require.Nil(t, sendMessage)
	require.False(t, more)
}

func TestBlockWiseRFC8132BodyMethods(t *testing.T) {
	for _, code := range []codes.Code{codes.FETCH, codes.PATCH, codes.IPATCH} {
		t.Run(code.String(), func(t *testing.T) {
			sender := New(newTestClient(), time.Hour, func(error) {}, nil)
			receiver := New(newTestClient(), time.Hour, func(error) {}, nil)
			payload := bytes.Repeat([]byte{0x42}, 64)
			do := makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size()),
				func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, code, r.Code())
					require.True(t, r.HasOption(message.ContentFormat))
					got, err := r.ReadBody()
					require.NoError(t, err)
					require.Equal(t, payload, got)
					w.SetMessage(toPoolMessage(&testmessage{
						ctx:   context.Background(),
						token: r.Token(),
						code:  codes.Changed,
					}))
				})

			req := pool.NewMessage(context.Background())
			req.SetCode(code)
			req.SetToken(message.Token{byte(code)})
			req.MustSetPath("/resource")
			req.SetContentFormat(message.AppOctets)
			req.SetBody(bytes.NewReader(payload))
			resp, err := sender.Do(req, SZX16, uint32(SZX16.Size()), nil, do)
			require.NoError(t, err)
			require.Equal(t, codes.Changed, resp.Code())
		})
	}
}

/*
func TestBlockWiseParallel(t *testing.T) {
	sender := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	receiver := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	type args struct {
		r              *testmessage
		szx            SZX
		maxMessageSize int64
		do             func(req *pool.Message) (*pool.Message, error)
	}
	tests := []struct {
		name    string
		args    args
		want    *testmessage
		wantErr bool
	}{
		{
			name: "SZX16-SZX1024",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 20000)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				do: makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX1024, uint32(SZX1024.Size()), func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 20000)),
					}, fromPoolMessage(r))
					w.SetMessage(
						toPoolMessage(&testmessage{
							ctx:     context.Background(),
							token:   r.Token(),
							code:    codes.Changed,
							payload: bytes.NewReader(make([]byte, 30000)),
						}),
					)
				}),
			},
			want: &testmessage{
				ctx:     context.Background(),
				token:   []byte{2},
				code:    codes.Changed,
				payload: memfile.New(make([]byte, 30000)),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wg sync.WaitGroup
			defer wg.Wait()
			r := toPoolMessage(tt.args.r)
			bodysize, err := r.BodySize()
			require.NoError(t, err)
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req := &testmessage{
						ctx:     r.Context(),
						token:   r.Token(),
						options: r.Options(),
						code:    r.Code(),
						payload: bytes.NewReader(make([]byte, bodysize)),
					}
					got, err := sender.Do(toPoolMessage(req), tt.args.szx, uint32(tt.args.maxMessageSize), nil, tt.args.do)
					if tt.wantErr {
						require.Error(t, err)
						return
					}
					require.NoError(t, err)
					assert.Equal(t, tt.want, fromPoolMessage(got))
				}()
			}
		})
	}
}
*/

func TestEncodeBlockOption(t *testing.T) {
	type args struct {
		szx                 SZX
		blockNumber         int64
		moreBlocksFollowing bool
	}
	tests := []struct {
		name    string
		args    args
		want    uint32
		wantErr bool
	}{
		{name: testNameSZX16, args: args{szx: SZX16, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(0)},
		{name: testNameSZX16, args: args{szx: SZX16, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(8)},
		{name: testNameSZX32, args: args{szx: SZX32, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(1)},
		{name: testNameSZX32, args: args{szx: SZX32, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(9)},
		{name: testNameSZX64, args: args{szx: SZX64, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(2)},
		{name: testNameSZX64, args: args{szx: SZX64, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(10)},
		{name: testNameSZX128, args: args{szx: SZX128, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(3)},
		{name: testNameSZX128, args: args{szx: SZX128, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(11)},
		{name: testNameSZX256, args: args{szx: SZX256, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(4)},
		{name: testNameSZX256, args: args{szx: SZX256, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(12)},
		{name: testNameSZX512, args: args{szx: SZX512, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(5)},
		{name: testNameSZX512, args: args{szx: SZX512, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(13)},
		{name: testNameSZX1024, args: args{szx: SZX1024, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(6)},
		{name: testNameSZX1024, args: args{szx: SZX1024, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(14)},
		{name: testNameSZXBERT, args: args{szx: SZXBERT, blockNumber: 0, moreBlocksFollowing: false}, want: uint32(7)},
		{name: testNameSZXBERT, args: args{szx: SZXBERT, blockNumber: 0, moreBlocksFollowing: true}, want: uint32(15)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EncodeBlockOption(tt.args.szx, tt.args.blockNumber, tt.args.moreBlocksFollowing)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDecodeBlockOption(t *testing.T) {
	type args struct {
		blockVal uint32
	}
	tests := []struct {
		name                    string
		args                    args
		wantSzx                 SZX
		wantBlockNumber         int64
		wantMoreBlocksFollowing bool
		wantErr                 bool
	}{
		{name: testNameSZX16, args: args{blockVal: uint32(0)}, wantSzx: SZX16, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX16, args: args{blockVal: uint32(8)}, wantSzx: SZX16, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX32, args: args{blockVal: uint32(1)}, wantSzx: SZX32, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX32, args: args{blockVal: uint32(9)}, wantSzx: SZX32, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX64, args: args{blockVal: uint32(2)}, wantSzx: SZX64, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX64, args: args{blockVal: uint32(10)}, wantSzx: SZX64, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX128, args: args{blockVal: uint32(3)}, wantSzx: SZX128, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX128, args: args{blockVal: uint32(11)}, wantSzx: SZX128, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX256, args: args{blockVal: uint32(4)}, wantSzx: SZX256, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX256, args: args{blockVal: uint32(12)}, wantSzx: SZX256, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX512, args: args{blockVal: uint32(5)}, wantSzx: SZX512, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX512, args: args{blockVal: uint32(13)}, wantSzx: SZX512, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZX1024, args: args{blockVal: uint32(6)}, wantSzx: SZX1024, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZX1024, args: args{blockVal: uint32(14)}, wantSzx: SZX1024, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: testNameSZXBERT, args: args{blockVal: uint32(7)}, wantSzx: SZXBERT, wantBlockNumber: 0, wantMoreBlocksFollowing: false},
		{name: testNameSZXBERT, args: args{blockVal: uint32(15)}, wantSzx: SZXBERT, wantBlockNumber: 0, wantMoreBlocksFollowing: true},
		{name: "error", args: args{blockVal: 0x1000000}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSzx, gotBlockNumber, gotMoreBlocksFollowing, err := DecodeBlockOption(tt.args.blockVal)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantSzx, gotSzx)
			assert.Equal(t, tt.wantBlockNumber, gotBlockNumber)
			assert.Equal(t, tt.wantMoreBlocksFollowing, gotMoreBlocksFollowing)
		})
	}
}

// writeReqLimits holds the block size and message size limits of both peers used by makeWriteReq.
type writeReqLimits struct {
	senderMaxSZX           SZX
	senderMaxMessageSize   uint32
	receiverMaxSZX         SZX
	receiverMaxMessageSize uint32
}

func makeWriteReq[C Client](t *testing.T, sender, receiver *BlockWise[C], limits writeReqLimits, next func(*responsewriter.ResponseWriter[C], *pool.Message)) func(*pool.Message) error {
	senderMaxSZX, senderMaxMessageSize := limits.senderMaxSZX, limits.senderMaxMessageSize
	receiverMaxSZX, receiverMaxMessageSize := limits.receiverMaxSZX, limits.receiverMaxMessageSize
	return func(req *pool.Message) error {
		c := make(chan bool, 1)
		// done is closed when the goroutine returns, so it does not log
		// through t after the test ended.
		done := make(chan struct{})
		var requestTag []byte
		go func() {
			defer close(done)
			var roReq *pool.Message
			roReq = req
			for {
				if roReq.HasOption(message.RequestTag) {
					tag, err := roReq.RequestTag()
					assert.NoError(t, err)
					if requestTag == nil {
						requestTag = append([]byte(nil), tag...)
					}
					assert.Equal(t, requestTag, tag)
				}
				receiverResp := responsewriter.New(receiver.cc.AcquireMessage(roReq.Context()), receiver.cc)
				receiver.Handle(receiverResp, roReq, senderMaxSZX, senderMaxMessageSize, nil, func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
					defer close(c)
					next(w, r)
				})
				senderResp := responsewriter.New(sender.cc.AcquireMessage(roReq.Context()), sender.cc)
				orig := senderResp.Message()
				sender.Handle(senderResp, receiverResp.Message(), receiverMaxSZX, receiverMaxMessageSize, nil, func(*responsewriter.ResponseWriter[C], *pool.Message) {
				})
				if orig == senderResp.Message() {
					select {
					case <-c:
						return
					default:
						close(c)
					}
				}
				select {
				case <-c:
					return
				default:
				}
				roReq = senderResp.Message()
				if roReq.HasOption(message.Block1) {
					// The next block of the upload is marked as the
					// continuation of the response it answers. The peer does
					// not receive that context.
					// Not assert.Equal, which would print the contexts, huge.
					assert.True(t, assert.ObjectsAreEqual(
						continuationContext(pool.NewMessage(context.Background()), receiverResp.Message()), roReq.Context(),
					), "unexpected context of the next block")
					roReq.SetContext(context.Background())
				}
			}
		}()
		<-c
		<-done
		return nil
	}
}

func TestBlockWiseWriteTestMessage(t *testing.T) {
	sender := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	receiver := New(newTestClient(), time.Second*3600, func(err error) { t.Log(err) }, nil)
	type args struct {
		r                *testmessage
		szx              SZX
		maxMessageSize   int64
		writetestmessage func(req *pool.Message) error
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "SZX16-SZX16",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{1},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.Content,
					payload: bytes.NewReader(make([]byte, 128)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				writetestmessage: makeWriteReq(t, sender, receiver, writeReqLimits{SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size())}, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Failf(t, "Unexpected msg", "Received unexpected message: %+v", r)
				}),
			},
		},
		{
			name: "SZX16-SZX1024",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{2},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 128)),
				},
				szx:            SZX16,
				maxMessageSize: SZX16.Size(),
				writetestmessage: makeWriteReq(t, sender, receiver, writeReqLimits{SZX16, uint32(SZX16.Size()), SZX1024, uint32(SZX1024.Size())}, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{2},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 128)),
					}, fromPoolMessage(r))
				}),
			},
		},
		{
			name: "SZXBERT-SZXBERT",
			args: args{
				r: &testmessage{
					ctx:     context.Background(),
					token:   []byte{'B', 'E', 'R', 'T'},
					options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
					code:    codes.POST,
					payload: bytes.NewReader(make([]byte, 11111)),
				},
				szx:            SZXBERT,
				maxMessageSize: SZXBERT.Size() * 2,
				writetestmessage: makeWriteReq(t, sender, receiver, writeReqLimits{SZXBERT, uint32(SZXBERT.Size() * 2), SZXBERT, uint32(SZXBERT.Size() * 5)}, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					require.Equal(t, &testmessage{
						ctx:     context.Background(),
						token:   []byte{'B', 'E', 'R', 'T'},
						options: message.Options{message.Option{ID: message.URIPath, Value: []byte("abc")}},
						code:    codes.POST,
						payload: memfile.New(make([]byte, 11111)),
					}, fromPoolMessage(r))
				}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := toPoolMessage(tt.args.r)
			err := sender.WriteMessage(req, tt.args.szx, uint32(tt.args.maxMessageSize), nil, tt.args.writetestmessage)
			require.False(t, req.HasOption(message.RequestTag),
				"generated Request-Tag must not leak into the caller's message")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestProcessReceivedMessageReturnsEntityIncompleteForMissingPreviousFinalBlock(t *testing.T) {
	bw := New(newTestClient(), time.Second*3600, func(error) {}, nil)
	ctx := context.Background()
	token := message.Token{0xAA}

	block0, err := EncodeBlockOption(SZX16, 0, true)
	require.NoError(t, err)
	first := bw.cc.AcquireMessage(ctx)
	first.SetCode(codes.POST)
	first.SetToken(token)
	first.SetOptionUint32(message.Block1, block0)
	first.SetBody(bytes.NewReader(make([]byte, int(SZX16.Size()))))
	w1 := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	bw.Handle(w1, first, SZX16, uint32(SZX16.Size()), nil, func(_ *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.Fail(t, "next must not be called while more blocks follow")
	})
	require.Equal(t, codes.Continue, w1.Message().Code())

	block2Final, err := EncodeBlockOption(SZX16, 2, false)
	require.NoError(t, err)
	second := bw.cc.AcquireMessage(ctx)
	second.SetCode(codes.POST)
	second.SetToken(token)
	second.SetOptionUint32(message.Block1, block2Final)
	second.SetBody(bytes.NewReader(make([]byte, int(SZX16.Size()))))
	w2 := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	bw.Handle(w2, second, SZX16, uint32(SZX16.Size()), nil, func(_ *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.Fail(t, "next must not be called for incomplete transfer")
	})
	require.Equal(t, codes.RequestEntityIncomplete, w2.Message().Code())
	require.Empty(t, bw.receivingMessagesCache.LoadAndDeleteAll())
}

func TestProcessReceivedMessageReturnsEntityIncompleteForSingleFinalNonZeroBlock(t *testing.T) {
	bw := New(newTestClient(), time.Second*3600, func(error) {}, nil)
	ctx := context.Background()
	block2Final, err := EncodeBlockOption(SZX16, 2, false)
	require.NoError(t, err)

	req := bw.cc.AcquireMessage(ctx)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{0xAB})
	req.SetOptionUint32(message.Block1, block2Final)
	req.SetBody(bytes.NewReader(make([]byte, int(SZX16.Size()))))

	w := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	bw.Handle(w, req, SZX16, uint32(SZX16.Size()), nil, func(_ *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.Fail(t, "next must not be called for incomplete transfer")
	})
	require.Equal(t, codes.RequestEntityIncomplete, w.Message().Code())
}

func TestReceivingMessagesCacheIsBounded(t *testing.T) {
	var gotErr error
	bw := New(newTestClient(), time.Second*3600, func(err error) { gotErr = err }, nil)
	bw.SetReceivingMessagesCacheMaxEntries(1)
	ctx := context.Background()

	block0, err := EncodeBlockOption(SZX16, 0, true)
	require.NoError(t, err)

	first := bw.cc.AcquireMessage(ctx)
	first.SetCode(codes.POST)
	first.SetToken(message.Token{0x01})
	first.SetOptionUint32(message.Block1, block0)
	first.SetBody(bytes.NewReader(make([]byte, int(SZX16.Size()))))
	w1 := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	bw.Handle(w1, first, SZX16, uint32(SZX16.Size()), nil, func(_ *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.Fail(t, "next must not be called while more blocks follow")
	})
	require.Equal(t, codes.Continue, w1.Message().Code())

	second := bw.cc.AcquireMessage(ctx)
	second.SetCode(codes.POST)
	second.SetToken(message.Token{0x02})
	second.SetOptionUint32(message.Block1, block0)
	second.SetBody(bytes.NewReader(make([]byte, int(SZX16.Size()))))
	w2 := responsewriter.New(bw.cc.AcquireMessage(ctx), bw.cc)
	bw.Handle(w2, second, SZX16, uint32(SZX16.Size()), nil, func(_ *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.Fail(t, "next must not be called when cache is full")
	})
	require.Equal(t, codes.ServiceUnavailable, w2.Message().Code())
	require.Error(t, gotErr)
	require.ErrorContains(t, gotErr, "receiving messages cache is full")
	require.Len(t, bw.receivingMessagesCache.LoadAndDeleteAll(), 1)
}

func TestReceivingMessagesCacheConcurrentLimit(t *testing.T) {
	for _, limit := range []int{0, 1, 8} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			testReceivingMessagesCacheConcurrentLimit(t, limit)
		})
	}
}

func testReceivingMessagesCacheConcurrentLimit(t *testing.T, limit int) {
	t.Helper()
	const requests = 128
	bw := New(newTestClient(), time.Hour, func(error) {}, nil)
	bw.SetReceivingMessagesCacheMaxEntries(limit)
	start := make(chan struct{})
	results := make(chan error, requests)
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := bw.cc.AcquireMessage(context.Background())
			defer bw.cc.ReleaseMessage(req)
			req.SetToken(message.Token{byte(i)})
			<-start
			_, closeFn, err := bw.getCachedReceivedMessage(nil, req, receivedBlock{exchangeKey: tokenExchangeKey(req.Token())}, time.Now().Add(time.Hour))
			if err == nil {
				closeFn()
			}
			results <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else {
			require.ErrorIs(t, err, errReceivingMessagesCacheFull)
		}
	}
	expected := limit
	if limit == 0 {
		expected = requests
	}
	require.Equal(t, expected, accepted)
	require.Equal(t, expected, bw.receivingMessagesCache.Length())
}

func TestReceivingMessagesCacheReusesExistingAndExpiredEntries(t *testing.T) {
	bw := New(newTestClient(), time.Hour, func(error) {}, nil)
	bw.SetReceivingMessagesCacheMaxEntries(1)
	req := bw.cc.AcquireMessage(context.Background())
	defer bw.cc.ReleaseMessage(req)
	req.SetToken(message.Token{1})
	key := tokenExchangeKey(req.Token())
	msg, closeFn, err := bw.getCachedReceivedMessage(nil, req, receivedBlock{exchangeKey: key}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	closeFn()

	cached, closeFn, err := bw.getCachedReceivedMessage(nil, req, receivedBlock{exchangeKey: key}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Same(t, msg, cached)
	closeFn()

	bw.receivingMessagesCache.Load(key).ValidUntil.Store(time.Now().Add(-time.Second))
	req.SetToken(message.Token{2})
	_, closeFn, err = bw.getCachedReceivedMessage(nil, req, receivedBlock{exchangeKey: tokenExchangeKey(req.Token())}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	closeFn()
	require.Equal(t, 1, bw.receivingMessagesCache.Length())
}

func TestDoKeepsPartialBlock2UntilReturn(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Millisecond, func(error) {}, nil)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	require.NoError(t, req.SetPath("/resource"))
	block := receivedBlock{exchangeKey: tokenExchangeKey(req.Token()), blockType: message.Block2}

	_, err := bw.Do(req, SZX16, uint32(SZX16.Size()), nil, func(r *pool.Message) (*pool.Message, error) {
		validUntil := bw.getValidUntil(block, r)
		require.True(t, validUntil.IsZero())
		_, closeFn, err := bw.getCachedReceivedMessage(nil, r, block, validUntil)
		require.NoError(t, err)
		closeFn()

		bw.CheckExpirations(time.Now().Add(time.Hour))
		require.NotNil(t, bw.sendingMessagesCache.Load(block.exchangeKey))
		require.NotNil(t, bw.receivingMessagesCache.Load(block.exchangeKey))
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.receivingMessagesCache.Length())

	_, _, err = bw.getCachedReceivedMessage(nil, req, block, time.Time{})
	require.ErrorIs(t, err, errNoPairedRequest)
	require.Zero(t, bw.receivingMessagesCache.Length())
}

func TestBlock1MissingBlocksAndRetransmission(t *testing.T) {
	tests := []struct {
		name  string
		nums  []int64
		more  []bool
		codes []codes.Code
	}{
		{
			name: "missing first non-final block", nums: []int64{1}, more: []bool{true},
			codes: []codes.Code{codes.RequestEntityIncomplete},
		},
		{
			name: "missing intermediate non-final block", nums: []int64{0, 2}, more: []bool{true, true},
			codes: []codes.Code{codes.Continue, codes.RequestEntityIncomplete},
		},
		{
			name: "missing intermediate final block", nums: []int64{0, 2}, more: []bool{true, false},
			codes: []codes.Code{codes.Continue, codes.RequestEntityIncomplete},
		},
		{
			name: "duplicate non-final block", nums: []int64{0, 0, 1}, more: []bool{true, true, false},
			codes: []codes.Code{codes.Continue, codes.Continue, codes.Changed},
		},
		{
			name: "contiguous blocks", nums: []int64{0, 1, 2}, more: []bool{true, true, false},
			codes: []codes.Code{codes.Continue, codes.Continue, codes.Changed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bw := New(newTestClient(), time.Hour, func(error) {}, nil)
			for i, num := range tt.nums {
				block, err := EncodeBlockOption(SZX128, num, tt.more[i])
				require.NoError(t, err)
				req := bw.cc.AcquireMessage(context.Background())
				req.SetCode(codes.PUT)
				req.SetToken(message.Token{0xDD})
				req.SetOptionUint32(message.Block1, block)
				req.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, int(SZX128.Size()))))
				w := responsewriter.New(bw.cc.AcquireMessage(req.Context()), bw.cc)
				called := false
				bw.Handle(w, req, SZX128, uint32(SZX128.Size()), nil, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
					called = true
					body, err := io.ReadAll(r.Body())
					require.NoError(t, err)
					var expected []byte
					for n := int64(0); n <= num; n++ {
						expected = append(expected, bytes.Repeat([]byte{byte(n)}, int(SZX128.Size()))...)
					}
					require.Equal(t, expected, body)
					require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				})
				require.Equal(t, tt.codes[i], w.Message().Code())
				require.Equal(t, tt.codes[i] == codes.Changed, called)
				bw.cc.ReleaseMessage(req)
				bw.cc.ReleaseMessage(w.Message())
			}
			require.Zero(t, bw.receivingMessagesCache.Length())
		})
	}
}

// failingSeeker is a body whose size cannot be determined.
type failingSeeker struct{}

var errFailingSeek = errors.New("seek failed")

func (failingSeeker) Read([]byte) (int, error) { return 0, io.EOF }

func (failingSeeker) Seek(int64, int) (int64, error) { return 0, errFailingSeek }

func TestAddBlock1RequestTagIfRequired(t *testing.T) {
	newReq := func(code codes.Code, payloadSize int64) *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(code)
		if payloadSize > 0 {
			req.SetBody(bytes.NewReader(make([]byte, payloadSize)))
		}
		return req
	}
	tests := []struct {
		name    string
		req     *pool.Message
		wantTag bool
	}{
		{name: "GET", req: newReq(codes.GET, 2*SZX16.Size())},
		{name: "response code", req: newReq(codes.Content, 2*SZX16.Size())},
		{name: "single block PUT", req: newReq(codes.PUT, SZX16.Size())},
		{name: "multi block PUT", req: newReq(codes.PUT, SZX16.Size()+1), wantTag: true},
		{name: "multi block POST", req: newReq(codes.POST, 2*SZX16.Size()), wantTag: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup, err := addBlock1RequestTagIfRequired(tt.req, SZX16, uint32(SZX1024.Size()))
			require.NoError(t, err)
			require.Equal(t, tt.wantTag, tt.req.HasOption(message.RequestTag))
			if tt.wantTag {
				tag, err := tt.req.RequestTag()
				require.NoError(t, err)
				require.NotEmpty(t, tag)
			}
			cleanup()
			require.False(t, tt.req.HasOption(message.RequestTag))
		})
	}

	t.Run("one BERT block", func(t *testing.T) {
		for _, tt := range []struct {
			size    int64
			wantTag bool
		}{{size: 1500}, {size: 3000, wantTag: true}} {
			req := newReq(codes.PUT, tt.size)
			cleanup, err := addBlock1RequestTagIfRequired(req, SZXBERT, 2048)
			require.NoError(t, err)
			require.Equal(t, tt.wantTag, req.HasOption(message.RequestTag))
			cleanup()
		}
	})

	t.Run("existing tag is kept", func(t *testing.T) {
		req := newReq(codes.PUT, 2*SZX16.Size())
		require.NoError(t, req.SetRequestTag([]byte("app")))
		cleanup, err := addBlock1RequestTagIfRequired(req, SZX16, uint32(SZX1024.Size()))
		require.NoError(t, err)
		cleanup()
		tag, err := req.RequestTag()
		require.NoError(t, err)
		require.Equal(t, []byte("app"), tag)
	})

	t.Run("body size error", func(t *testing.T) {
		req := newReq(codes.PUT, 0)
		req.SetBody(failingSeeker{})
		cleanup, err := addBlock1RequestTagIfRequired(req, SZX16, uint32(SZX1024.Size()))
		require.ErrorIs(t, err, errFailingSeek)
		require.Nil(t, cleanup)
		require.False(t, req.HasOption(message.RequestTag))
	})
}

func TestAddBlock2RequestTagIfRequired(t *testing.T) {
	block2 := func(num int64) message.Option {
		block, err := EncodeBlockOption(SZX16, num, false)
		require.NoError(t, err)
		return message.Option{ID: message.Block2, Value: []byte{byte(block)}}
	}
	tests := []struct {
		name    string
		code    codes.Code
		options message.Options
		wantTag bool
	}{
		{name: "GET request", code: codes.GET},
		{name: "DELETE", code: codes.DELETE},
		{name: "response code", code: codes.Changed},
		{name: "body method", code: codes.POST, wantTag: true},
		{name: "body method FETCH", code: codes.FETCH, wantTag: true},
		{name: "Block2 size negotiation", code: codes.POST, options: message.Options{block2(0)}, wantTag: true},
		{name: "Block2 continuation", code: codes.POST, options: message.Options{block2(1)}},
		{name: "OSCORE envelope", code: codes.POST, options: message.Options{{ID: message.OSCORE, Value: []byte{0x09, 0x01, 0x01}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			req.SetCode(tt.code)
			req.ResetOptionsTo(tt.options)
			cleanup, err := AddBlock2RequestTagIfRequired(req)
			require.NoError(t, err)
			require.Equal(t, tt.wantTag, req.HasOption(message.RequestTag))
			cleanup()
			require.False(t, req.HasOption(message.RequestTag))
		})
	}

	t.Run("existing tag is kept", func(t *testing.T) {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.POST)
		require.NoError(t, req.SetRequestTag([]byte("app")))
		cleanup, err := AddBlock2RequestTagIfRequired(req)
		require.NoError(t, err)
		cleanup()
		tag, err := req.RequestTag()
		require.NoError(t, err)
		require.Equal(t, []byte("app"), tag)
	})
}

func TestBlockWiseRequestTagBodySizeError(t *testing.T) {
	bw := New(newTestClient(), time.Hour, func(err error) { t.Log(err) }, nil)
	newReq := func() *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.PUT)
		req.SetToken(message.Token{1})
		req.SetBody(failingSeeker{})
		return req
	}

	_, err := bw.Do(newReq(), SZX16, uint32(SZX16.Size()), nil, func(*pool.Message) (*pool.Message, error) {
		require.Fail(t, "request must not be sent")
		return nil, nil //nolint:nilnil
	})
	require.ErrorIs(t, err, errFailingSeek)

	err = bw.WriteMessage(newReq(), SZX16, uint32(SZX16.Size()), nil, func(*pool.Message) error {
		require.Fail(t, "request must not be sent")
		return nil
	})
	require.ErrorIs(t, err, errFailingSeek)
}

func TestBlockWiseDoTagsMultiBlockBody(t *testing.T) {
	sender := New(newTestClient(), time.Hour, func(err error) { t.Log(err) }, nil)
	receiver := New(newTestClient(), time.Hour, func(err error) { t.Log(err) }, nil)
	inner := makeDo(t, sender, receiver, SZX16, uint32(SZX16.Size()), SZX16, uint32(SZX16.Size()),
		func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			w.SetMessage(toPoolMessage(&testmessage{ctx: context.Background(), token: r.Token(), code: codes.Changed}))
		})
	var tag []byte
	do := func(req *pool.Message) (*pool.Message, error) {
		tag, _ = req.RequestTag()
		tag = append([]byte(nil), tag...)
		return inner(req)
	}

	req := pool.NewMessage(context.Background())
	req.SetCode(codes.PUT)
	req.SetToken(message.Token{0x01})
	req.MustSetPath("/resource")
	req.SetBody(bytes.NewReader(make([]byte, 3*SZX16.Size())))
	resp, err := sender.Do(req, SZX16, uint32(SZX16.Size()), nil, do)
	require.NoError(t, err)
	require.Equal(t, codes.Changed, resp.Code())
	require.NotEmpty(t, tag, "a multi-block body must carry a Request-Tag (RFC 9175 section 3.5.1)")
	require.False(t, req.HasOption(message.RequestTag), "the generated tag must be removed from the caller's message")
}
