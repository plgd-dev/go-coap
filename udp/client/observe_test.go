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
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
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

// serveBlock2WithObserveInEveryBlock answers every request with one Block2 block
// of body and repeats Observe in each block, as some servers do. Blockwise is
// disabled on the server, so the blocks are built here.
func serveBlock2WithObserveInEveryBlock(t *testing.T, body []byte, observationToken message.Token) (string, *atomic.Int32) {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	var registrations atomic.Int32
	server := udp.NewServer(
		options.WithBlockwise(false, blockwise.SZX1024, time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			szx, num := blockwise.SZX64, int64(0)
			if v, errB := r.GetOptionUint32(message.Block2); errB == nil {
				var errD error
				szx, num, _, errD = blockwise.DecodeBlockOption(v)
				assert.NoError(t, errD)
			}
			if num == 0 {
				registrations.Add(1)
			} else {
				// RFC 7252 §5.3.1: the observation token stays in use, so
				// continuations need their own.
				assert.NotEqual(t, observationToken, r.Token(), "Block2 continuation must not reuse the observation token")
				assert.False(t, r.HasOption(message.Observe), "Block2 continuation must not carry Observe")
			}
			start := num * szx.Size()
			end := min(start+szx.Size(), int64(len(body)))
			more := end < int64(len(body))
			block, errE := blockwise.EncodeBlockOption(szx, num, more)
			if !assert.NoError(t, errE) {
				return
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body[start:end])))
			w.Message().SetOptionUint32(message.Block2, block)
			w.Message().SetObserve(1)
		}))
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverResult)
		_ = listener.Close()
	})
	return listener.LocalAddr().String(), &registrations
}

// The server repeats Observe in every Block2 response; only the first block is a
// notification (RFC 7959 §2.6), so the client must still reassemble the
// representation and deliver it under the observation token.
func TestObserveWithObserveOptionInEveryBlock2Response(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			token := message.Token{0x42}
			responseBody := bytes.Repeat([]byte("observe-block2"), 32)
			addr, registrations := serveBlock2WithObserveInEveryBlock(t, responseBody, token)

			cc, err := udp.Dial(addr)
			require.NoError(t, err)
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			req.SetCode(code)
			req.SetToken(token)
			require.NoError(t, req.SetPath(testObservePath))
			req.SetObserve(0)
			if code == codes.FETCH {
				req.SetContentFormat(message.AppOctets)
				req.SetBody(bytes.NewReader([]byte("query")))
			}

			type result struct {
				token message.Token
				body  []byte
				err   error
			}
			// Every notification is kept, so an extra one, as a later block
			// taken for a notification, is seen.
			received := make(chan result, 16)
			obs, err := cc.DoObserve(req, func(r *pool.Message) {
				body, readErr := r.ReadBody()
				select {
				case received <- result{token: r.Token(), body: body, err: readErr}:
				default:
					t.Error("too many notifications")
				}
			})
			require.NoError(t, err)

			select {
			case got := <-received:
				require.NoError(t, got.err)
				require.Equal(t, responseBody, got.body)
				require.Equal(t, token, got.token, "reassembled notification must carry the observation token")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, int32(1), registrations.Load())
			// The server sends no other notification, so no other block may
			// have been delivered as one.
			require.NoError(t, obs.Cancel(ctx))
			require.Empty(t, received, "the server sent one notification")
		})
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
					if tt.args.etag != nil {
						w.Message().SetOptionBytes(message.ETag, tt.args.etag)
					}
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
								if errE != nil {
									t.Errorf("cannot get ETag: %v", errE)
									return
								}
							}
							req := cc.AcquireMessage(cc.Context())
							defer cc.ReleaseMessage(req)
							req.SetCode(codes.Content)
							req.SetContentFormat(message.TextPlain)
							req.SetObserve(i + 2)
							req.SetBody(p)
							errE = req.SetETag(etag)
							if errE != nil {
								t.Errorf("cannot set ETag: %v", errE)
								return
							}
							req.SetToken(token)
							errW := cc.WriteMessage(req)
							if errW != nil {
								t.Errorf("cannot write Observe notification: %v", errW)
								return
							}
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

			cc, err := udp.Dial(l.LocalAddr().String(), options.WithDebug(newTestDebugLogger(t)))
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
			select {
			case <-obs.done:
			case <-ctx.Done():
				require.FailNow(t, "timed out waiting for Observe notifications", "%v", ctx.Err())
			}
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

func TestConnBlockwiseNotificationsDuringConfirmableRequest(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	payload := make([]byte, 2048)
	// The handler of the registration sets it, the handler of /slow reads it.
	var observerToken atomic.Pointer[message.Token]
	// Each notification may make the client wait for the slot that /slow
	// holds, to get the other blocks; keep them below the bound of the
	// hand-offs before such waits, the queue size. This is a regression guard
	// that blockwise notifications during a CON request do not stall it; it
	// passes without the hand-off too, and more notifications than the queue
	// size would exceed the bound of the hand-offs as well.
	const queueSize = 16
	const numNotifications = queueSize / 2
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		notify := func(seq uint32) {
			cc := w.Conn()
			n := cc.AcquireMessage(cc.Context())
			defer cc.ReleaseMessage(n)
			n.SetType(message.NonConfirmable)
			n.SetCode(codes.Content)
			n.SetToken(*observerToken.Load())
			n.SetContentFormat(message.TextPlain)
			n.SetBody(bytes.NewReader(payload))
			n.SetObserve(seq)
			if errW := cc.WriteMessage(n); errW != nil {
				t.Error(errW)
			}
		}
		path, errP := r.Path()
		if errP != nil {
			t.Error(errP)
			return
		}
		switch {
		case path == "/slow":
			for seq := uint32(2); seq < 2+numNotifications; seq++ {
				notify(seq)
			}
			time.Sleep(200 * time.Millisecond)
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("slow"))); errS != nil {
				t.Error(errS)
			}
		case r.HasOption(message.Observe):
			token := r.Token()
			observerToken.Store(&token)
			notify(1)
		default:
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(payload)); errS != nil {
				t.Error(errS)
			}
		}
	}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := udp.Dial(l.LocalAddr().String(), options.WithReceivedMessageQueueSize(queueSize))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = cc.Observe(ctx, testObservePath, func(*pool.Message) {})
	require.NoError(t, err)
	resp, err := cc.Get(ctx, "/slow")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	cc.ReleaseMessage(resp)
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
			select {
			case <-obs.done:
			case <-ctx.Done():
				require.FailNow(t, "timed out waiting for the response without Observe", "%v", ctx.Err())
			}
			// RFC 7641 §3.2: a response without Observe ends the observation.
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
	if !assert.NoError(o.t, err) {
		return
	}
	if obs > o.numEvents {
		select {
		case o.done <- true:
		default:
		}
	}
}

// newTestDebugLogger forwards connection diagnostics to t.Logf until the test
// completes. Receive goroutines of the connection can outlive the test
// function, and calling t.Logf after the test completed is a data race.
func newTestDebugLogger(t *testing.T) func(format string, args ...any) {
	t.Helper()
	var mu sync.Mutex
	completed := false
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		completed = true
	})
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if completed {
			return
		}
		t.Logf(format, args...)
	}
}

// observedRequest is what the server saw of a request.
type observedRequest struct {
	code    codes.Code
	token   []byte
	observe uint32
	options message.Options
	payload []byte
	err     error
}

func newObservedRequest(r *pool.Message) observedRequest {
	got := observedRequest{code: r.Code(), token: bytes.Clone(r.Token())}
	got.observe, got.err = r.Observe()
	if got.err != nil {
		return got
	}
	got.options, got.err = r.Options().Clone()
	if got.err != nil {
		return got
	}
	var payload []byte
	payload, got.err = r.ReadBody()
	got.payload = bytes.Clone(payload)
	return got
}

func TestConnObserveCancelRepeatsRegistration(t *testing.T) {
	registrationPayload := []byte(`{"filter":"temperature"}`)
	notificationETag := []byte("etag-1")
	tests := []struct {
		name        string
		opts        message.Options
		wantQueries []string
		wantETag    []byte
	}{
		{
			name:        "registration",
			wantQueries: []string{"rt=sensor", "if=a"},
			wantETag:    notificationETag,
		},
		{
			name: "opts replace the registration's options with the same ID",
			opts: message.Options{
				{ID: message.URIQuery, Value: []byte("a=1")},
				{ID: message.URIQuery, Value: []byte("b=2")},
			},
			wantQueries: []string{"a=1", "b=2"},
			wantETag:    notificationETag,
		},
		{
			name:        "ETag of opts wins",
			opts:        message.Options{{ID: message.ETag, Value: []byte("etag-2")}},
			wantQueries: []string{"rt=sensor", "if=a"},
			wantETag:    []byte("etag-2"),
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

			// The handler runs outside the test goroutine: it reports what it
			// saw over the channel and the test checks it.
			requests := make(chan observedRequest, 2)
			s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				got := newObservedRequest(r)
				defer func() { requests <- got }()
				if got.err != nil {
					return
				}
				got.err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok")))
				if got.err != nil || got.observe != 0 {
					return
				}
				w.Message().SetObserve(2)
				got.err = w.Message().SetETag(notificationETag)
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
			req, err := cc.NewFetchRequest(ctx, testObservePath, message.AppJSON, bytes.NewReader(registrationPayload))
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetObserve(0)
			require.NoError(t, req.AddQuery("rt=sensor"))
			require.NoError(t, req.AddQuery("if=a"))
			req.SetAccept(message.AppCBOR)
			// The callback runs after the client stored the ETag of the
			// notification, which DoObserve may return before.
			notified := make(chan struct{}, 1)
			obs, err := cc.DoObserve(req, func(*pool.Message) {
				select {
				case notified <- struct{}{}:
				default:
				}
			})
			require.NoError(t, err)

			receive := func() observedRequest {
				select {
				case got := <-requests:
					require.NoError(t, got.err)
					return got
				case <-ctx.Done():
					require.NoError(t, ctx.Err())
					return observedRequest{}
				}
			}
			registration := receive()
			require.Equal(t, codes.FETCH, registration.code)
			require.Equal(t, uint32(0), registration.observe)
			require.Equal(t, registrationPayload, registration.payload)

			select {
			case <-notified:
			case <-ctx.Done():
				require.NoError(t, ctx.Err())
			}
			err = obs.Cancel(ctx, tt.opts...)
			require.NoError(t, err)
			got := receive()
			require.Equal(t, codes.FETCH, got.code)
			require.Equal(t, registration.token, got.token)
			require.Equal(t, uint32(1), got.observe)
			require.Equal(t, registrationPayload, got.payload)
			path, err := got.options.Path()
			require.NoError(t, err)
			require.Equal(t, testObservePath, path)
			queries, err := got.options.Queries()
			require.NoError(t, err)
			require.Equal(t, tt.wantQueries, queries)
			contentFormat, err := got.options.ContentFormat()
			require.NoError(t, err)
			require.Equal(t, message.AppJSON, contentFormat)
			accept, err := got.options.Accept()
			require.NoError(t, err)
			require.Equal(t, message.AppCBOR, accept)
			etag, err := got.options.GetBytes(message.ETag)
			require.NoError(t, err)
			require.Equal(t, tt.wantETag, etag)
			require.False(t, got.options.HasOption(message.QBlock2))
			// The Request-Tag generated for the FETCH registration is one of
			// its options, which the deregistration repeats (RFC 7641
			// section 3.6).
			registrationTag, err := registration.options.GetBytes(message.RequestTag)
			require.NoError(t, err)
			require.Len(t, registrationTag, message.MaxTokenSize)
			tag, err := got.options.GetBytes(message.RequestTag)
			require.NoError(t, err)
			require.Equal(t, registrationTag, tag)
		})
	}
}

// TestConnDeregistrationSkipsLateNotification checks that a notification
// the server sends on the token of a deregistration before its response is
// not taken for the response, which carries no Observe option (RFC 7641
// section 4.1).
func TestConnDeregistrationSkipsLateNotification(t *testing.T) {
	for _, tt := range []struct {
		name string
		body []byte
	}{
		{name: "single", body: []byte("late")},
		// Sent block-wise: the first block carries Observe.
		{name: "blockwise", body: bytes.Repeat([]byte("late"), 64)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnDeregistrationSkipsLateNotification(t, tt.body)
		})
	}
}

func testConnDeregistrationSkipsLateNotification(t *testing.T, notificationBody []byte) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	// The handler runs once per request: requests for further blocks of the
	// notification must not reach it either.
	errs := make(chan error, 4)
	// The server monitor counts requests for further blocks of the
	// notification: the client must not ask for them.
	var continuations atomic.Int32
	monitor := options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
		if req.HasOption(message.Block2) {
			continuations.Add(1)
		}
		return false, nil
	})
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		notification := w.Conn().AcquireMessage(r.Context())
		defer w.Conn().ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(r.Token())
		notification.SetObserve(3)
		notification.SetContentFormat(message.TextPlain)
		notification.SetBody(bytes.NewReader(notificationBody))
		errW := w.Conn().WriteMessage(notification)
		if errW == nil {
			errW = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("deregistered")))
		}
		select {
		case errs <- errW:
		default:
		}
	}), options.WithBlockwise(true, blockwise.SZX16, time.Second*10), monitor)
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, testObservePath)
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetObserve(1)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.NoError(t, <-errs)
	require.False(t, resp.HasOption(message.Observe))
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("deregistered"), body)
	// A request for further blocks would follow the first block at once.
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, continuations.Load())
	require.Empty(t, errs)
}

// TestConnDeregistrationAcceptsPiggybackedResponseWithObserve covers a server
// that keeps the Observe option in its response to a deregistration, against
// RFC 7641 section 4.1. A piggybacked response is matched to the
// deregistration by message ID, so it is not taken for a late notification.
func TestConnDeregistrationAcceptsPiggybackedResponseWithObserve(t *testing.T) {
	for _, tt := range []struct {
		name string
		body []byte
	}{
		{name: "single", body: []byte("deregistered")},
		// Sent block-wise: the piggybacked first block carries Observe.
		{name: "blockwise", body: bytes.Repeat([]byte("deregistered"), 16)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnDeregistrationAcceptsPiggybackedResponseWithObserve(t, tt.body)
		})
	}
}

func testConnDeregistrationAcceptsPiggybackedResponseWithObserve(t *testing.T, responseBody []byte) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		if errW := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(responseBody)); errW != nil {
			return
		}
		// Only the first block: Observe in a later one makes the server
		// start its block-wise response again.
		if !r.HasOption(message.Block2) {
			w.Message().SetObserve(5)
		}
	}), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, testObservePath)
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetObserve(1)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, responseBody, body)
}

// TestConnDeregistrationWithTakenTokenKeepsTheOneInFlight checks that a
// deregistration that fails because its token is taken does not end the
// tracking of the deregistration in flight with that token.
func TestConnDeregistrationWithTakenTokenKeepsTheOneInFlight(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	received := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	errs := make(chan error, 1)
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		close(received)
		<-release
		notification := w.Conn().AcquireMessage(r.Context())
		defer w.Conn().ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(r.Token())
		notification.SetObserve(3)
		notification.SetContentFormat(message.TextPlain)
		notification.SetBody(bytes.NewReader([]byte("late")))
		errW := w.Conn().WriteMessage(notification)
		if errW == nil {
			errW = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("deregistered")))
		}
		errs <- errW
	}))
	defer s.Stop()
	defer releaseServer()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	// Without block-wise transfer, the second request reaches the token
	// handler map of the connection.
	// The parallel request limits would make the second request wait for
	// the first.
	cc, err := udp.Dial(l.LocalAddr().String(), options.WithBlockwise(false, blockwise.SZX1024, time.Second),
		options.WithLimitClientParallelRequest(2), options.WithLimitClientEndpointParallelRequest(2))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	newDeregistration := func() *pool.Message {
		req, errR := cc.NewGetRequest(ctx, testObservePath)
		require.NoError(t, errR)
		req.SetToken([]byte("observe"))
		req.SetObserve(1)
		return req
	}
	first := newDeregistration()
	type result struct {
		body []byte
		err  error
	}
	results := make(chan result, 1)
	go func() {
		defer cc.ReleaseMessage(first)
		resp, errD := cc.Do(first)
		if errD != nil {
			results <- result{err: errD}
			return
		}
		defer cc.ReleaseMessage(resp)
		body, errD := resp.ReadBody()
		results <- result{body: body, err: errD}
	}()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	second := newDeregistration()
	defer cc.ReleaseMessage(second)
	_, err = cc.Do(second)
	require.ErrorIs(t, err, coapErrors.ErrKeyAlreadyExists)

	releaseServer()
	require.NoError(t, <-errs)
	select {
	case got := <-results:
		require.NoError(t, got.err)
		require.Equal(t, []byte("deregistered"), got.body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConnObserveRefusedReturnsNilObservation(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		errS := w.SetResponse(codes.NotFound, message.TextPlain, nil)
		require.NoError(t, errS)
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
	got, err := cc.Observe(ctx, testObservePath, func(*pool.Message) {})
	// The refusal ends the registration, not the deadline.
	require.ErrorContains(t, err, "unexpected return code")
	require.NoError(t, ctx.Err())
	// require.Nil also accepts a typed nil; compare the interface directly.
	if got != nil {
		t.Fatalf("expected nil Observation interface, got %#v", got)
	}
}

func TestConnObserveNotificationsAcrossObserveWrap(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	// The server counts with a uint32 past the 24 bits of the Observe option.
	sequence := []uint32{message.MaxObserve - 1, message.MaxObserve, message.MaxObserve + 1, message.MaxObserve + 2}
	var serverConn atomic.Pointer[client.Conn]
	var observerToken atomic.Pointer[message.Token]
	notify := func(cc *client.Conn, seq uint32) {
		n := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(n)
		n.SetType(message.NonConfirmable)
		n.SetCode(codes.Content)
		n.SetToken(*observerToken.Load())
		n.SetContentFormat(message.TextPlain)
		n.SetBody(bytes.NewReader([]byte("n")))
		n.SetObserve(seq)
		if errW := cc.WriteMessage(n); errW != nil {
			t.Error(errW)
		}
	}
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		if !r.HasOption(message.Observe) {
			return
		}
		token := r.Token()
		observerToken.Store(&token)
		serverConn.Store(w.Conn())
		notify(w.Conn(), sequence[0])
	}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	var mutex sync.Mutex
	var received []uint32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	obs, err := cc.Observe(ctx, testObservePath, func(n *pool.Message) {
		v, errO := n.Observe()
		if errO != nil {
			t.Error(errO)
			return
		}
		mutex.Lock()
		defer mutex.Unlock()
		received = append(received, v)
	})
	require.NoError(t, err)
	receivedLen := func() int {
		mutex.Lock()
		defer mutex.Unlock()
		return len(received)
	}
	for i, seq := range sequence[1:] {
		require.Eventually(t, func() bool { return receivedLen() == i+1 }, 3*time.Second, time.Millisecond)
		notify(serverConn.Load(), seq)
	}
	require.Eventually(t, func() bool { return receivedLen() == len(sequence) }, 3*time.Second, time.Millisecond)
	mutex.Lock()
	require.Equal(t, []uint32{message.MaxObserve - 1, message.MaxObserve, 0, 1}, received)
	mutex.Unlock()
	require.False(t, obs.Canceled(), "the observation ended at the wrap of the Observe value")
}
