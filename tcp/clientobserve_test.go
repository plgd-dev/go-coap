package tcp

import (
	"bytes"
	"context"
	"fmt"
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
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testObservePath = "/tmp"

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
			l, err := coapNet.NewTCPListener("tcp", "")
			require.NoError(t, err)
			defer func() {
				errC := l.Close()
				require.NoError(t, errC)
			}()
			var wg sync.WaitGroup
			defer wg.Wait()

			s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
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
								// force unexpected etag, Cancel should still succeed but with codes.Content
								// instead of codes.Valid
								etag = tt.args.etag
							} else {
								etag, errE = message.GetETag(p)
								require.NoError(t, errE)
							}
							require.NoError(t, errE)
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
							if errW != nil {
								fmt.Printf("errW %v\n", errW)
							}
							require.NoError(t, errW)
						}
					}
					if tt.args.goFunc != nil {
						tt.args.goFunc(f)
						return
					}
					f()
				case 1:
					p := bytes.NewReader(tt.args.payload)
					etag, errE := message.GetETag(p)
					require.NoError(t, errE)
					if retag, errE := r.ETag(); errE == nil && bytes.Equal(etag, retag) {
						errS := w.SetResponse(codes.Valid, message.TextPlain, nil)
						require.NoError(t, errS)
						return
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

			cc, err := Dial(l.Addr().String())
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
			got, err := cc.Observe(ctx, tt.args.path, obs.observe)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			<-obs.done

			err = got.Cancel(ctx)
			require.NoError(t, err)
		})
	}
}

func TestConnObserveCallbackSendsRequest(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	const numNotifications = 3
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		if _, errO := r.Observe(); errO != nil {
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("details"))))
			return
		}
		cc := w.Conn()
		for i := uint32(1); i <= numNotifications; i++ {
			n := cc.AcquireMessage(cc.Context())
			n.SetCode(codes.Content)
			n.SetContentFormat(message.TextPlain)
			n.SetBody(bytes.NewReader([]byte("status")))
			n.SetObserve(i)
			n.SetToken(r.Token())
			errW := cc.WriteMessage(n)
			cc.ReleaseMessage(n)
			if !assert.NoError(t, errW) {
				return
			}
		}
	}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	type result struct {
		seq uint32
		err error
	}
	results := make(chan result, numNotifications)
	_, err = cc.Observe(ctx, testObservePath, func(n *pool.Message) {
		seq, errO := n.Observe()
		if errO != nil {
			results <- result{err: errO}
			return
		}
		// The Get waits for a response that only the reader of received
		// messages can deliver, while this callback holds up that reader.
		resp, errG := cc.Get(ctx, "/details")
		if errG == nil {
			cc.ReleaseMessage(resp)
		}
		results <- result{seq: seq, err: errG}
	})
	require.NoError(t, err)
	// Notifications that arrive while a callback runs may be coalesced into
	// the freshest one, so wait for the callback of the last notification.
	for {
		select {
		case r := <-results:
			require.NoError(t, r.err)
			if r.seq == numNotifications {
				return
			}
		case <-ctx.Done():
			require.Fail(t, "the last notification was not handled")
			return
		}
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
			l, err := coapNet.NewTCPListener("tcp", "")
			require.NoError(t, err)
			defer func() {
				errC := l.Close()
				require.NoError(t, errC)
			}()
			var wg sync.WaitGroup
			defer wg.Wait()

			s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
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
				case 1:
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

			cc, err := Dial(l.Addr().String())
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
			err = got.Cancel(ctx)
			require.NoError(t, err)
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
			name: "close listening connection",
			args: args{
				cancel: closeListeningConnection,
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
			l, err := coapNet.NewTCPListener("tcp", "")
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
			s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				errS := w.SetResponse(codes.BadRequest, message.TextPlain, nil)
				require.NoError(t, errS)
				w.Message().SetContext(w.Conn().Context())

				switch tt.args.cancel {
				case cancelContext:
					cancel()
				case closeListeningConnection:
					closeListener()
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

			cc, err := Dial(l.Addr().String())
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

func TestConnObserveDeregistersAfterContextCancel(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	registered := make(chan message.Token, 1)
	deregistered := make(chan message.Token, 1)
	release := make(chan struct{})
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		obs, errO := r.Observe()
		token := append(message.Token(nil), r.Token()...)
		switch {
		case errO == nil && obs == 0:
			registered <- token
			<-release
			w.Message().SetObserve(2)
		case errO == nil && obs == 1:
			deregistered <- token
		}
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state")))
		assert.NoError(t, errS)
	}))
	defer s.Stop()
	// Release the handler also when the test ends early, or when Observe
	// does not return after its context ended: its response then ends the
	// wait, and the assertions below fail instead of the test hanging.
	releaseHandler := sync.OnceFunc(func() { close(release) })
	defer releaseHandler()
	releaseTimer := time.AfterFunc(time.Second*10, releaseHandler)
	defer releaseTimer.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	registeredToken := make(chan message.Token, 1)
	go func() {
		token := <-registered
		registeredToken <- token
		cancel()
	}()
	_, err = cc.Observe(ctx, testObservePath, func(*pool.Message) {
		// no-op
	})
	// The server answers the registration only now, so its late response
	// races the deregistration instead of the end of the wait for it.
	releaseHandler()
	require.ErrorIs(t, err, context.Canceled)

	select {
	case token := <-deregistered:
		require.Equal(t, <-registeredToken, token)
	case <-time.After(time.Second * 10):
		require.Fail(t, "observation was not deregistered at the server")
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

func TestConnObserveCancelRepeatsRegistration(t *testing.T) {
	type observedRequest struct {
		code    codes.Code
		token   []byte
		observe uint32
		options message.Options
		payload []byte
		err     error
	}
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	// The handler runs outside the test goroutine: it reports what it saw
	// over the channel and the test checks it.
	requests := make(chan observedRequest, 2)
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		got := observedRequest{code: r.Code(), token: bytes.Clone(r.Token())}
		defer func() { requests <- got }()
		got.observe, got.err = r.Observe()
		if got.err != nil {
			return
		}
		got.options, got.err = r.Options().Clone()
		if got.err != nil {
			return
		}
		var payload []byte
		payload, got.err = r.ReadBody()
		if got.err != nil {
			return
		}
		got.payload = bytes.Clone(payload)
		got.err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok")))
		if got.err != nil || got.observe != 0 {
			return
		}
		w.Message().SetObserve(2)
		got.err = w.Message().SetETag([]byte("etag-1"))
	}))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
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
	// The callback runs after the client stored the ETag of the
	// notification, which Observe may return before.
	notified := make(chan struct{}, 1)
	obs, err := cc.Observe(ctx, testObservePath, func(*pool.Message) {
		select {
		case notified <- struct{}{}:
		default:
		}
	},
		message.Option{ID: message.URIQuery, Value: []byte("rt=sensor")},
		message.Option{ID: message.Accept, Value: []byte{byte(message.AppCBOR)}},
	)
	require.NoError(t, err)
	registration := receive()
	require.Equal(t, uint32(0), registration.observe)

	select {
	case <-notified:
	case <-ctx.Done():
		require.NoError(t, ctx.Err())
	}
	err = obs.Cancel(ctx,
		message.Option{ID: message.URIQuery, Value: []byte("a=1")},
		message.Option{ID: message.URIQuery, Value: []byte("b=2")},
	)
	require.NoError(t, err)
	got := receive()
	require.Equal(t, codes.GET, got.code)
	require.Equal(t, registration.token, got.token)
	require.Equal(t, uint32(1), got.observe)
	require.Empty(t, got.payload)
	path, err := got.options.Path()
	require.NoError(t, err)
	require.Equal(t, testObservePath, path)
	queries, err := got.options.Queries()
	require.NoError(t, err)
	require.Equal(t, []string{"a=1", "b=2"}, queries)
	accept, err := got.options.Accept()
	require.NoError(t, err)
	require.Equal(t, message.AppCBOR, accept)
	etag, err := got.options.GetBytes(message.ETag)
	require.NoError(t, err)
	require.Equal(t, []byte("etag-1"), etag)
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
	l, err := coapNet.NewTCPListener("tcp", "")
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
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		if observe, errO := r.Observe(); errO != nil || observe != 1 {
			// TCP sends block-wise only to a peer that announced it in CSM
			// (RFC 8323 section 5.3.2).
			if errW := writeBlockwiseCSM(w.Conn()); errW != nil {
				t.Errorf("cannot write CSM: %v", errW)
			}
			if errW := w.SetResponse(codes.Content, message.TextPlain, nil); errW != nil {
				t.Errorf("cannot set response: %v", errW)
			}
			return
		}
		notification := w.Conn().AcquireMessage(r.Context())
		defer w.Conn().ReleaseMessage(notification)
		notification.SetCode(codes.Content)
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

	cc, err := Dial(l.Addr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	require.NoError(t, writeBlockwiseCSM(cc))
	negotiated, err := cc.Get(ctx, testObservePath)
	require.NoError(t, err)
	cc.ReleaseMessage(negotiated)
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

func writeBlockwiseCSM(cc *client.Conn) error {
	csm := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(csm)
	csm.SetCode(codes.CSM)
	csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
	return cc.WriteMessage(csm)
}

// TestConnDeregistrationWaitsForResponseWithoutObserve covers a server that
// keeps the Observe option in its response to a deregistration, against RFC
// 7641 section 4.1. Over TCP nothing tells that response from a late
// notification, so the deregistration ends with the deadline of its context.
func TestConnDeregistrationWaitsForResponseWithoutObserve(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if errW := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("deregistered"))); errW != nil {
			return
		}
		w.Message().SetObserve(5)
	}))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetObserve(1)
	_, err = cc.Do(req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestConnObserveRefusedReturnsNilObservation(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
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

	cc, err := Dial(l.Addr().String())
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
