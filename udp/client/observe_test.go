package client_test

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testObservePath = "/tmp"

func TestDoObserveFetchWithBlock2Response(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer listener.Close()

	responseBody := bytes.Repeat([]byte("fetch-observe"), 128)
	var handlerCalls atomic.Int32
	server := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		require.Equal(t, codes.FETCH, r.Code())
		handlerCalls.Add(1)
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)))
		w.Message().SetObserve(1)
	}))
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- server.Serve(listener)
	}()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverResult)
	}()

	cc, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetToken(message.Token{0x42})
	require.NoError(t, req.SetPath(testObservePath))
	req.SetContentFormat(message.AppOctets)
	req.SetObserve(0)
	req.SetBody(bytes.NewReader([]byte("query")))

	type result struct {
		body []byte
		err  error
	}
	received := make(chan result, 1)
	_, err = cc.DoObserve(req, func(r *pool.Message) {
		body, readErr := r.ReadBody()
		received <- result{body: body, err: readErr}
	})
	require.NoError(t, err)

	select {
	case got := <-received:
		require.NoError(t, got.err)
		require.Equal(t, responseBody, got.body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, int32(1), handlerCalls.Load(), "Block2 continuations must use the cached FETCH response")
}

// The server repeats Observe in every Block2 response; only the first block is a
// notification (RFC 7959 §2.6), so the client must still reassemble the representation.
func TestObserveWithObserveOptionInEveryBlock2Response(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer listener.Close()

	responseBody := bytes.Repeat([]byte("get-observe"), 128)
	server := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)))
		w.Message().SetObserve(1)
	}))
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- server.Serve(listener)
	}()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverResult)
	}()

	cc, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	type result struct {
		body []byte
		err  error
	}
	received := make(chan result, 1)
	obs, err := cc.Observe(ctx, testObservePath, func(r *pool.Message) {
		body, readErr := r.ReadBody()
		select {
		case received <- result{body: body, err: readErr}:
		default:
		}
	})
	require.NoError(t, err)
	defer func() {
		_ = obs.Cancel(ctx)
	}()

	select {
	case got := <-received:
		require.NoError(t, got.err)
		require.Equal(t, responseBody, got.body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConnObserve(t *testing.T) {
	type args struct {
		path      string
		payload   []byte
		numEvents uint32
		goFunc    func(f func())
		etag      []byte
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "10bytes",
			args: args{
				path:      testObservePath,
				numEvents: 1,
				payload:   make([]byte, 10),
			},
		},
		{
			name: "5000bytes",
			args: args{
				path:      testObservePath,
				numEvents: 20,
				payload:   make([]byte, 5000),
			},
		},
		{
			name: "5000bytes - in go routine",
			args: args{
				path:      testObservePath,
				numEvents: 20,
				payload:   make([]byte, 5000),
				goFunc:    func(f func()) { go f() },
			},
		},
		{
			name: "5000bytes with ETag",
			args: args{
				path:      testObservePath,
				numEvents: 20,
				payload:   make([]byte, 5000),
				etag:      []byte("1337"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := coapNet.NewListenUDP("udp", "")
			require.NoError(t, err)
			defer func() {
				errC := l.Close()
				require.NoError(t, errC)
			}()
			var wg sync.WaitGroup
			defer wg.Wait()
			notificationReceived := make(chan struct{}, tt.args.numEvents)

			s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				switch r.Code() {
				case codes.PUT, codes.POST, codes.DELETE:
					errS := w.SetResponse(codes.NotFound, message.TextPlain, nil)
					require.NoError(t, errS)
				case codes.GET:
				default:
					return
				}
				obs, errO := r.Observe()
				if errO != nil {
					errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(tt.args.payload))
					require.NoError(t, errS)
					return
				}
				require.NoError(t, errO)
				require.NotNil(t, w.Conn())
				token := r.Token()
				switch obs {
				case 0:
					cc := w.Conn()
					f := func() {
						for i := uint32(0); i < tt.args.numEvents; i++ {
							tmpPay := make([]byte, len(tt.args.payload))
							copy(tmpPay, tt.args.payload)
							if len(tmpPay) > 0 {
								if i == tt.args.numEvents-1 {
									tmpPay[0] = 0
								} else {
									tmpPay[0] = byte(i) + 1
								}
							}
							p := bytes.NewReader(tt.args.payload)
							var etag []byte
							var errE error
							if tt.args.etag != nil {
								etag = tt.args.etag
							} else {
								etag, errE = message.GetETag(p)
								require.NoError(t, errE)
							}
							req := cc.AcquireMessage(cc.Context())
							defer cc.ReleaseMessage(req)
							req.SetCode(codes.Content)
							req.SetContentFormat(message.TextPlain)
							req.SetObserve(i + 2)
							req.SetBody(p)
							errE = req.SetETag(etag)
							require.NoError(t, errE)
							req.SetToken(token)
							errW := cc.WriteMessage(req)
							require.NoError(t, errW)
							select {
							case <-notificationReceived:
							case <-cc.Context().Done():
								return
							case <-time.After(5 * time.Second):
								t.Errorf("timed out waiting for Block2 Observe notification")
								return
							}
						}
					}
					if tt.args.goFunc != nil {
						tt.args.goFunc(f)
						return
					}
					if len(tt.args.payload) > 1024 {
						wg.Add(1)
						go func() {
							defer wg.Done()
							f()
						}()
						return
					}
					f()
				case 1:
					if tt.args.etag != nil {
						if etag, errE := r.ETag(); errE == nil && bytes.Equal(tt.args.etag, etag) {
							errS := w.SetResponse(codes.Valid, message.TextPlain, nil)
							require.NoError(t, errS)
							return
						}
					}
					errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("close")))
					require.NoError(t, errS)
				default:
					errS := w.SetResponse(codes.BadRequest, message.TextPlain, nil)
					require.NoError(t, errS)
				}
			}))
			defer s.Stop()

			wg.Add(1)
			go func() {
				defer wg.Done()
				errS := s.Serve(l)
				assert.NoError(t, errS)
			}()

			cc, err := udp.Dial(l.LocalAddr().String(), options.WithDebug(func(format string, args ...any) {
				t.Logf(format, args...)
			}))
			require.NoError(t, err)
			defer func() {
				errC := cc.Close()
				require.NoError(t, errC)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
			defer cancel()
			obs := &observer{
				t:         t,
				done:      make(chan bool, 1),
				numEvents: tt.args.numEvents,
			}
			got, err := cc.Observe(ctx, tt.args.path, func(req *pool.Message) {
				obs.observe(req)
				notificationReceived <- struct{}{}
			})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			_, err = cc.Get(ctx, tt.args.path)
			require.NoError(t, err)
			<-obs.done
			obs.Lock()
			observedMessages := append([]*pool.Message(nil), obs.msgs...)
			obs.Unlock()
			defer func() {
				for _, msg := range observedMessages {
					cc.ReleaseMessage(msg)
				}
			}()
			if len(tt.args.payload) > 1024 {
				require.Len(t, observedMessages, int(tt.args.numEvents))
				for _, msg := range observedMessages {
					require.NotNil(t, msg.Body())
					_, err = msg.Body().Seek(0, io.SeekStart)
					require.NoError(t, err)
					gotPayload, readErr := io.ReadAll(msg.Body())
					require.NoError(t, readErr)
					require.Equal(t, tt.args.payload, gotPayload)
					if tt.args.etag != nil {
						gotETag, etagErr := msg.GetOptionBytes(message.ETag)
						require.NoError(t, etagErr)
						require.Equal(t, tt.args.etag, gotETag)
					}
				}
			}

			opts := make(message.Options, 0, 1)
			if tt.args.etag != nil {
				buf := make([]byte, len(tt.args.etag))
				opts, _, err = opts.SetBytes(buf, message.ETag, tt.args.etag)
				require.NoError(t, err)
			}
			err = got.Cancel(ctx, opts...)
			require.NoError(t, err)
		})
	}
}

func TestConnObserveNotSupported(t *testing.T) {
	type args struct {
		path    string
		payload []byte
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "10bytes",
			args: args{
				path:    testObservePath,
				payload: make([]byte, 10),
			},
		},
		{
			name: "5000bytes",
			args: args{
				path:    testObservePath,
				payload: make([]byte, 5000),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := coapNet.NewListenUDP("udp", "")
			require.NoError(t, err)
			defer func() {
				errC := l.Close()
				require.NoError(t, errC)
			}()
			var wg sync.WaitGroup
			defer wg.Wait()

			s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				switch r.Code() {
				case codes.PUT, codes.POST, codes.DELETE:
					errS := w.SetResponse(codes.NotFound, message.TextPlain, nil)
					require.NoError(t, errS)
				case codes.GET:
				default:
					return
				}
				obs, errO := r.Observe()
				if errO != nil {
					errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(tt.args.payload))
					require.NoError(t, errS)
					return
				}
				require.NoError(t, errO)
				require.NotNil(t, w.Conn())
				token := r.Token()
				switch obs {
				case 0:
					cc := w.Conn()
					tmpPay := make([]byte, len(tt.args.payload))
					copy(tmpPay, tt.args.payload)
					p := bytes.NewReader(tt.args.payload)
					etag, errE := message.GetETag(p)
					require.NoError(t, errE)
					req := cc.AcquireMessage(cc.Context())
					defer cc.ReleaseMessage(req)
					req.SetCode(codes.Content)
					req.SetContentFormat(message.TextPlain)
					req.SetBody(p)
					errE = req.SetETag(etag)
					require.NoError(t, errE)
					req.SetToken(token)
					errW := cc.WriteMessage(req)
					require.NoError(t, errW)
					t.Logf("response was send %v", len(tt.args.payload))
				default:
					errS := w.SetResponse(codes.BadRequest, message.TextPlain, nil)
					require.NoError(t, errS)
				}
			}))
			defer s.Stop()

			wg.Add(1)
			go func() {
				defer wg.Done()
				errS := s.Serve(l)
				assert.NoError(t, errS)
			}()

			cc, err := udp.Dial(l.LocalAddr().String())
			require.NoError(t, err)
			defer func() {
				errC := cc.Close()
				require.NoError(t, errC)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
			defer cancel()
			obs := &observer{
				t:                        t,
				done:                     make(chan bool, 1),
				numEvents:                1,
				observeOptionNotRequired: true,
			}
			got, err := cc.Observe(ctx, tt.args.path, obs.observe)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			<-obs.done
			require.True(t, got.Canceled())
			err = got.Cancel(ctx)
			require.NoError(t, err)
			// to send acknowledge response
			time.Sleep(time.Millisecond * 100)
		})
	}
}

func TestConnObserveCancel(t *testing.T) {
	type cancelType int
	const (
		cancelContext cancelType = iota
		closeListeningConnection
		closeClientConnection
	)
	type args struct {
		cancel cancelType
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "cancel context",
			args: args{
				cancel: cancelContext,
			},
		},
		{
			name: "close client connection",
			args: args{
				cancel: closeClientConnection,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := coapNet.NewListenUDP("udp", "")
			require.NoError(t, err)
			closeListener := func() {
				errC := l.Close()
				require.NoError(t, errC)
			}
			defer closeListener()

			var wg sync.WaitGroup
			defer wg.Wait()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
			defer cancel()

			closeClient := func() {}
			s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				errS := w.SetResponse(codes.BadRequest, message.TextPlain, nil)
				require.NoError(t, errS)
				w.Message().SetContext(w.Conn().Context())

				switch tt.args.cancel {
				case cancelContext:
					cancel()
				case closeClientConnection:
					closeClient()
				}
			}))
			defer s.Stop()

			wg.Add(1)
			go func() {
				defer wg.Done()
				errS := s.Serve(l)
				assert.NoError(t, errS)
			}()

			cc, err := udp.Dial(l.LocalAddr().String())
			require.NoError(t, err)
			closeClient = func() {
				errC := cc.Close()
				require.NoError(t, errC)
			}
			defer closeClient()
			_, err = cc.Observe(ctx, testObservePath, func(*pool.Message) {
				// no-op
			})
			require.Error(t, err)
		})
	}
}

/*
func TestConnObserveIotivityLite(t *testing.T) {
	cc, err := Dial("10.112.112.10:60956")
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()
	obs, err := cc.Observe(ctx, "/light/2", func(cc *Conn, req *pool.Message) {
		fmt.Printf("observe %+v\n", req)
	})
	require.NoError(t, err)
	fmt.Printf("Running\n")
	time.Sleep(time.Second * 3600)

	defer obs.Cancel(context.Background())
}
*/

type observer struct {
	t    require.TestingT
	msgs []*pool.Message
	sync.Mutex
	done                     chan bool
	numEvents                uint32
	observeOptionNotRequired bool
}

func (o *observer) observe(req *pool.Message) {
	req.Hijack()
	o.Lock()
	defer o.Unlock()
	o.msgs = append(o.msgs, req)
	if o.observeOptionNotRequired {
		o.done <- true
		return
	}
	obs, err := req.Observe()
	require.NoError(o.t, err)
	if obs > o.numEvents {
		select {
		case o.done <- true:
		default:
		}
	}
}
