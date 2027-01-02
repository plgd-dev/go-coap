package tcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

// startTCPAcceptor accepts TCP connections until the test ends and closes
// them afterwards.
func startTCPAcceptor(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var mu sync.Mutex
	var accepted []net.Conn
	var wg sync.WaitGroup
	t.Cleanup(func() {
		require.NoError(t, listener.Close())
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range accepted {
			_ = c.Close()
		}
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, errA := listener.Accept()
			if errA != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()
		}
	}()
	return listener.Addr().String()
}

// TestDialDoesNotModifyOptionSlice dials concurrently with one shared option
// slice that has spare capacity. Dial must not write past the end of the
// slice into the caller's backing array, and so must not race with itself.
func TestDialDoesNotModifyOptionSlice(t *testing.T) {
	addr := startTCPAcceptor(t)

	backing := []Option{options.WithMaxMessageSize(1024), options.WithConnectionCacheSize(64)}
	opts := backing[:1]
	const dials = 8
	var dialWg sync.WaitGroup
	for range dials {
		dialWg.Add(1)
		go func() {
			defer dialWg.Done()
			cc, errD := Dial(addr, opts...)
			if !assert.NoError(t, errD) {
				return
			}
			assert.NoError(t, cc.Close())
			<-cc.Done()
		}()
	}
	dialWg.Wait()

	require.IsType(t, options.MaxMessageSizeOpt{}, backing[0])
	require.IsType(t, options.ConnectionCacheSizeOpt{}, backing[1], "Dial must not overwrite the caller's option backing array")
}

// TestDialClosesSocket checks that Dial still applies WithCloseSocket, so
// closing the client closes the socket that Dial opened, for nil, empty and
// non-empty options.
func TestDialClosesSocket(t *testing.T) {
	addr := startTCPAcceptor(t)

	tests := []struct {
		name string
		opts []Option
	}{
		{name: "nil", opts: nil},
		{name: "empty", opts: []Option{}},
		{name: "options", opts: []Option{options.WithMaxMessageSize(1024), options.WithConnectionCacheSize(64)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, errD := Dial(addr, tt.opts...)
			require.NoError(t, errD)
			conn := cc.NetConn()
			require.NoError(t, cc.Close())
			<-cc.Done()
			_, errW := conn.Write([]byte{0})
			require.ErrorIs(t, errW, net.ErrClosed, "Dial must close the socket it opened")
		})
	}
}

const (
	testNameOKA      = "ok-a"
	testNameOKB      = "ok-b"
	testNameNotFound = "notfound"
)

func bodyToBytes(t *testing.T, r io.Reader) []byte {
	t.Helper()
	buf := bytes.NewBuffer(nil)
	_, err := buf.ReadFrom(r)
	require.NoError(t, err)
	return buf.Bytes()
}

func TestConnGet(t *testing.T) {
	type args struct {
		path string
		opts message.Options
	}
	tests := []struct {
		name              string
		args              args
		wantCode          codes.Code
		wantContentFormat *message.MediaType
		wantPayload       interface{}
		wantErr           bool
	}{
		{
			name: testNameOKA,
			args: args{
				path: "/a",
			},
			wantCode:          codes.BadRequest,
			wantContentFormat: &message.TextPlain,
			wantPayload:       make([]byte, 5330),
		},
		{
			name: testNameOKB,
			args: args{
				path: "/b",
			},
			wantCode:          codes.Content,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte("b"),
		},
		{
			name: testNameNotFound,
			args: args{
				path: "/c",
			},
			wantCode: codes.NotFound,
		},
	}

	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()
	err = m.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		errH := w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
		require.NoError(t, errH)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)
	err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		errH := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errH)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)

	s := NewServer(options.WithMux(m))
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
		<-cc.Done()
	}()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*3600)
			defer cancel()
			got, err := cc.Get(ctx, tt.args.path, tt.args.opts...)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, got.Code())
			if tt.wantContentFormat != nil {
				ct, err := got.ContentFormat()
				require.NoError(t, err)
				require.Equal(t, *tt.wantContentFormat, ct)
				buf := bytes.NewBuffer(nil)
				_, err = buf.ReadFrom(got.Body())
				require.NoError(t, err)
				require.Equal(t, tt.wantPayload, buf.Bytes())
			}
		})
	}
}

func TestConnGetWithoutToken(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()
	require.NoError(t, m.Handle("/tokenless", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		require.Empty(t, r.Token())
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))))
	})))
	s := NewServer(options.WithMux(m))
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

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/tokenless")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetToken(nil)

	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.Content, resp.Code())
	require.Empty(t, resp.Token())
	require.Equal(t, []byte("ok"), bodyToBytes(t, resp.Body()))
}

func TestConnPost(t *testing.T) {
	type args struct {
		path          string
		contentFormat message.MediaType
		payload       io.ReadSeeker
		opts          message.Options
	}
	tests := []struct {
		name              string
		args              args
		wantCode          codes.Code
		wantContentFormat *message.MediaType
		wantPayload       interface{}
		wantErr           bool
	}{
		{
			name: testNameOKA,
			args: args{
				path:          "/a",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader(make([]byte, 7000)),
			},
			wantCode:          codes.BadRequest,
			wantContentFormat: &message.TextPlain,
			wantPayload:       make([]byte, 5330),
		},
		{
			name: testNameOKB,
			args: args{
				path:          "/b",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader([]byte("b-send")),
			},
			wantCode:          codes.Content,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte("b"),
		},
		{
			name: testNameNotFound,
			args: args{
				path:          "/c",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader(make([]byte, 21)),
			},
			wantCode: codes.NotFound,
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

			m := mux.NewRouter()
			err = m.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				assert.Equal(t, codes.POST, r.Code())
				ct, errH := r.Options().GetUint32(message.ContentFormat)
				require.NoError(t, errH)
				assert.Equal(t, message.TextPlain, message.MediaType(ct))
				buf, errH := io.ReadAll(r.Body())
				require.NoError(t, errH)
				assert.Len(t, buf, 7000)

				errH = w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
				require.NoError(t, errH)
				require.NotEmpty(t, w.Conn())
			}))
			require.NoError(t, err)
			err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				assert.Equal(t, codes.POST, r.Code())
				ct, errH := r.Options().GetUint32(message.ContentFormat)
				require.NoError(t, errH)
				assert.Equal(t, message.TextPlain, message.MediaType(ct))
				buf, errH := io.ReadAll(r.Body())
				require.NoError(t, errH)
				assert.Equal(t, buf, []byte("b-send"))
				errH = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("b")))
				require.NoError(t, errH)
				require.NotEmpty(t, w.Conn())
			}))
			require.NoError(t, err)

			s := NewServer(options.WithMux(m))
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
				<-cc.Done()
			}()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*3600)
			defer cancel()
			got, err := cc.Post(ctx, tt.args.path, tt.args.contentFormat, tt.args.payload, tt.args.opts...)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, got.Code())
			if tt.wantContentFormat != nil {
				ct, err := got.ContentFormat()
				require.NoError(t, err)
				require.Equal(t, *tt.wantContentFormat, ct)
				buf := bytes.NewBuffer(nil)
				_, err = buf.ReadFrom(got.Body())
				require.NoError(t, err)
				require.Equal(t, tt.wantPayload, buf.Bytes())
			}
		})
	}
}

func TestConnPut(t *testing.T) {
	type args struct {
		path          string
		contentFormat message.MediaType
		payload       io.ReadSeeker
		opts          message.Options
	}
	tests := []struct {
		name              string
		args              args
		wantCode          codes.Code
		wantContentFormat *message.MediaType
		wantPayload       interface{}
		wantErr           bool
	}{
		{
			name: testNameOKA,
			args: args{
				path:          "/a",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader(make([]byte, 7000)),
			},
			wantCode:          codes.BadRequest,
			wantContentFormat: &message.TextPlain,
			wantPayload:       make([]byte, 5330),
		},
		{
			name: testNameOKB,
			args: args{
				path:          "/b",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader([]byte("b-send")),
			},
			wantCode:          codes.Content,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte("b"),
		},
		{
			name: testNameNotFound,
			args: args{
				path:          "/c",
				contentFormat: message.TextPlain,
				payload:       bytes.NewReader(make([]byte, 21)),
			},
			wantCode: codes.NotFound,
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

			m := mux.NewRouter()
			err = m.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				assert.Equal(t, codes.PUT, r.Code())
				ct, errH := r.Options().GetUint32(message.ContentFormat)
				require.NoError(t, errH)
				assert.Equal(t, message.TextPlain, message.MediaType(ct))
				buf, errH := io.ReadAll(r.Body())
				require.NoError(t, errH)
				assert.Len(t, buf, 7000)

				errH = w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
				require.NoError(t, errH)
				require.NotEmpty(t, w.Conn())
			}))
			require.NoError(t, err)
			err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
				assert.Equal(t, codes.PUT, r.Code())
				ct, errH := r.Options().GetUint32(message.ContentFormat)
				require.NoError(t, errH)
				assert.Equal(t, message.TextPlain, message.MediaType(ct))
				buf, errH := io.ReadAll(r.Body())
				require.NoError(t, errH)
				assert.Equal(t, buf, []byte("b-send"))
				errH = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("b")))
				require.NoError(t, errH)
				require.NotEmpty(t, w.Conn())
			}))
			require.NoError(t, err)

			s := NewServer(options.WithMux(m))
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
				<-cc.Done()
			}()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*3600)
			defer cancel()
			got, err := cc.Put(ctx, tt.args.path, tt.args.contentFormat, tt.args.payload, tt.args.opts...)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, got.Code())
			if tt.wantContentFormat != nil {
				ct, err := got.ContentFormat()
				require.NoError(t, err)
				require.Equal(t, *tt.wantContentFormat, ct)
				buf := bytes.NewBuffer(nil)
				_, err = buf.ReadFrom(got.Body())
				require.NoError(t, err)
				require.Equal(t, tt.wantPayload, buf.Bytes())
			}
		})
	}
}

func TestConnDelete(t *testing.T) {
	type args struct {
		path string
		opts message.Options
	}
	tests := []struct {
		name              string
		args              args
		wantCode          codes.Code
		wantContentFormat *message.MediaType
		wantPayload       interface{}
		wantErr           bool
	}{
		{
			name: testNameOKA,
			args: args{
				path: "/a",
			},
			wantCode:          codes.BadRequest,
			wantContentFormat: &message.TextPlain,
			wantPayload:       make([]byte, 5330),
		},
		{
			name: testNameOKB,
			args: args{
				path: "/b",
			},
			wantCode:          codes.Deleted,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte("b"),
		},
		{
			name: testNameNotFound,
			args: args{
				path: "/c",
			},
			wantCode: codes.NotFound,
		},
	}

	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()
	err = m.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.DELETE, r.Code())
		errH := w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
		require.NoError(t, errH)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)
	err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.DELETE, r.Code())
		errH := w.SetResponse(codes.Deleted, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errH)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)

	s := NewServer(options.WithMux(m))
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
		<-cc.Done()
	}()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*3600)
			defer cancel()
			got, err := cc.Delete(ctx, tt.args.path, tt.args.opts...)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, got.Code())
			if tt.wantContentFormat != nil {
				ct, err := got.ContentFormat()
				require.NoError(t, err)
				require.Equal(t, *tt.wantContentFormat, ct)
				buf := bytes.NewBuffer(nil)
				_, err = buf.ReadFrom(got.Body())
				require.NoError(t, err)
				require.Equal(t, tt.wantPayload, buf.Bytes())
			}
		})
	}
}

func TestConnPing(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := NewServer()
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
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*200)
	defer cancel()
	err = cc.Ping(ctx)
	require.NoError(t, err)
}

func TestClientInactiveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	ld, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)

	sd := NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				checkClose.Release(1)
			})
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
		options.WithReceivedMessageQueueSize(32),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}),
	)

	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(
		ld.Addr().String(),
		options.WithInactivityMonitor(100*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
	)
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})

	// send ping to create serverside connection
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.NoError(t, err)

	err = cc.Ping(ctx)
	require.NoError(t, err)

	time.Sleep(time.Second * 2)

	err = cc.Close()
	require.NoError(t, err)
	<-cc.Done()

	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestClientKeepAliveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool

	ld, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)

	sd := NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				checkClose.Release(1)
			})
			time.Sleep(time.Millisecond * 500)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
	)

	var serverWg sync.WaitGroup
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()

	cc, err := Dial(
		ld.Addr().String(),
		options.WithKeepAlive(3, 100*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*100)),
	)
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})

	// send ping to create serverside connection
	ctxPing, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.Error(t, err)

	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestConnRequestMonitorCloseConnection(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()

	// The response counts up with every get
	// so we can check if the handler is only called once per message ID
	err = m.Handle("/test", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		errH := w.SetResponse(codes.Content, message.TextPlain, nil)
		require.NoError(t, errH)
	}))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	ctxRegMonitor, cancelReqMonitor := context.WithCancel(ctx)
	defer cancelReqMonitor()
	reqMonitorErr := make(chan struct{}, 1)
	testEOFError := errors.New("test error")
	s := NewServer(
		options.WithMux(m),
		options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
			if req.Code() == codes.DELETE {
				return false, testEOFError
			}
			return false, nil
		}),
		options.WithErrors(func(err error) {
			t.Log(err)
			if errors.Is(err, testEOFError) {
				select {
				case reqMonitorErr <- struct{}{}:
					cancelReqMonitor()
				default:
				}
			}
		}),
		options.WithOnNewConn(func(c *client.Conn) {
			t.Log("new conn")
			c.AddOnClose(func() {
				t.Log("close conn")
			})
		}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(l.Addr().String(),
		options.WithErrors(func(err error) {
			t.Log(err)
		}),
	)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	// Setup done - Run Tests
	// Same request, executed twice (needs the same token)
	getReq, err := cc.NewGetRequest(ctx, "/test")
	getReq.SetMessageID(1)

	require.NoError(t, err)
	got, err := cc.Do(getReq)
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())

	// New request but with DELETE code to trigger EOF error from request monitor
	deleteReq, err := cc.NewDeleteRequest(ctxRegMonitor, "/test")
	require.NoError(t, err)
	deleteReq.SetMessageID(2)
	_, err = cc.Do(deleteReq)
	require.Error(t, err)
	select {
	case <-reqMonitorErr:
	case <-ctx.Done():
		require.Fail(t, "request monitor not called")
	}
}

func TestConnRequestMonitorDropRequest(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()

	// The response counts up with every get
	// so we can check if the handler is only called once per message ID
	err = m.Handle("/test", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		errH := w.SetResponse(codes.Content, message.TextPlain, nil)
		require.NoError(t, errH)
	}))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()
	s := NewServer(
		options.WithMux(m),
		options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
			if req.Code() == codes.DELETE {
				t.Log("drop request")
				return true, nil
			}
			return false, nil
		}),
		options.WithErrors(func(err error) {
			require.NoError(t, err)
		}),
		options.WithOnNewConn(func(c *client.Conn) {
			t.Log("new conn")
			c.AddOnClose(func() {
				t.Log("close conn")
			})
		}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := Dial(l.Addr().String(),
		options.WithErrors(func(err error) {
			t.Log(err)
		}),
	)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	// Setup done - Run Tests
	// Same request, executed twice (needs the same token)
	getReq, err := cc.NewGetRequest(ctx, "/test")
	getReq.SetMessageID(1)

	require.NoError(t, err)
	got, err := cc.Do(getReq)
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())

	// New request but with DELETE code to trigger EOF error from request monitor
	deleteReq, err := cc.NewDeleteRequest(ctx, "/test")
	require.NoError(t, err)
	deleteReq.SetMessageID(2)
	_, err = cc.Do(deleteReq)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// unknownCriticalOption is a critical option that no layer knows.
const unknownCriticalOption = 99

// startRequestMonitorServer serves TCP with the request monitor and a /test
// resource, and returns a connection to it and a channel closed when the
// server closes its side of that connection.
func startRequestMonitorServer(t *testing.T, monitor client.RequestMonitorFunc) (*client.Conn, <-chan struct{}) {
	t.Helper()
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	m := mux.NewRouter()
	err = m.Handle("/test", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
	}))
	require.NoError(t, err)
	closed := make(chan struct{})
	var closeOnce sync.Once
	s := NewServer(
		options.WithMux(m),
		options.WithRequestMonitor(monitor),
		options.WithErrors(func(err error) { t.Log(err) }),
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() { closeOnce.Do(func() { close(closed) }) })
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()
	t.Cleanup(func() {
		s.Stop()
		wg.Wait()
		_ = l.Close()
	})
	cc, err := Dial(l.Addr().String(), options.WithErrors(func(err error) { t.Log(err) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc, closed
}

func TestConnRequestMonitorAcceptsRequestWithUnknownCriticalOption(t *testing.T) {
	var monitorCalls atomic.Int32
	cc, _ := startRequestMonitorServer(t, func(_ *client.Conn, req *pool.Message) (bool, error) {
		if req.HasOption(unknownCriticalOption) {
			monitorCalls.Add(1)
		}
		return false, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/test", message.Option{ID: unknownCriticalOption, Value: []byte{0x01}})
	require.NoError(t, err)
	require.Equal(t, codes.BadOption, resp.Code())
	require.Equal(t, int32(1), monitorCalls.Load())

	// The connection stays usable.
	resp, err = cc.Get(ctx, "/test")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, int32(1), monitorCalls.Load())
}

func TestConnRequestMonitorErrorForRequestWithUnknownCriticalOptionClosesConnection(t *testing.T) {
	var monitorCalls atomic.Int32
	cc, closed := startRequestMonitorServer(t, func(_ *client.Conn, req *pool.Message) (bool, error) {
		if req.HasOption(unknownCriticalOption) {
			monitorCalls.Add(1)
			return false, errors.New("monitor refuses the request")
		}
		return false, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := cc.Get(ctx, "/test", message.Option{ID: unknownCriticalOption, Value: []byte{0x01}})
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "the connection must close instead of answering")
	select {
	case <-closed:
	case <-time.After(time.Second):
		require.FailNow(t, "the connection was not closed")
	}
	require.Equal(t, int32(1), monitorCalls.Load())
}

func TestConnRejectUnknownCriticalOptions(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	storeMu := sync.Mutex{}
	storeValue := []byte("atlas-critical-A")

	m := mux.NewRouter()
	err = m.Handle("/store", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		switch r.Code() {
		case codes.PUT:
			storeMu.Lock()
			storeValue = append(storeValue[:0], bodyToBytes(t, r.Body())...)
			storeMu.Unlock()
			errS := w.SetResponse(codes.Changed, message.TextPlain, nil)
			require.NoError(t, errS)
		case codes.GET:
			storeMu.Lock()
			payload := append([]byte(nil), storeValue...)
			storeMu.Unlock()
			errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(payload))
			require.NoError(t, errS)
		default:
			errS := w.SetResponse(codes.MethodNotAllowed, message.TextPlain, nil)
			require.NoError(t, errS)
		}
	}))
	require.NoError(t, err)

	s := NewServer(options.WithMux(m))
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

	testCases := []struct {
		name     string
		options  message.Options
		optionID string
	}{
		{
			name: "unknown critical option 99",
			options: message.Options{
				{ID: 99, Value: []byte{0x01}},
			},
			optionID: "99",
		},
		{
			name: "unknown critical option 13 with content format",
			options: message.Options{
				{ID: 13, Value: []byte{0x01}},
			},
			optionID: "13",
		},
		{
			name: "if-none-match with illegal length",
			options: message.Options{
				{ID: message.IfNoneMatch, Value: []byte{0x00}},
			},
			optionID: "5",
		},
		{
			name: "repeated non-repeatable accept",
			options: message.Options{
				{ID: message.Accept, Value: []byte{0x00}},
				{ID: message.Accept, Value: []byte{0x00}},
			},
			optionID: "17",
		},
		{
			name: "OCF content format versions with 3-byte values",
			options: message.Options{
				{ID: message.OCFAcceptContentFormatVersion, Value: []byte{0x00, 0x08, 0x00}},
				{ID: message.OCFContentFormatVersion, Value: []byte{0x00, 0x08, 0x00}},
			},
			optionID: "2049,2053",
		},
	}

	t.Run("OCF content format versions are recognized", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		setupResp, err := cc.Put(ctx, "/store", message.TextPlain, bytes.NewReader([]byte("atlas-critical-A")))
		require.NoError(t, err)
		require.Equal(t, codes.Changed, setupResp.Code())

		// A PUT with both options set to OCF 1.0 (as OCF devices send them) is
		// not rejected; the plain GET below proves it reached the handler.
		ocfVersion := []byte{0x08, 0x00}
		putResp, err := cc.Put(ctx, "/store", message.TextPlain, bytes.NewReader([]byte("atlas-critical-B")),
			message.Option{ID: message.OCFAcceptContentFormatVersion, Value: ocfVersion},
			message.Option{ID: message.OCFContentFormatVersion, Value: ocfVersion},
		)
		require.NoError(t, err)
		require.Equal(t, codes.Changed, putResp.Code())

		// The PUT with the options reached the handler and changed the value.
		getResp, err := cc.Get(ctx, "/store")
		require.NoError(t, err)
		require.Equal(t, codes.Content, getResp.Code())
		require.Equal(t, []byte("atlas-critical-B"), bodyToBytes(t, getResp.Body()))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			setupResp, err := cc.Put(ctx, "/store", message.TextPlain, bytes.NewReader([]byte("atlas-critical-A")))
			require.NoError(t, err)
			require.Equal(t, codes.Changed, setupResp.Code())

			probeResp, err := cc.Put(ctx, "/store", message.TextPlain, bytes.NewReader([]byte("atlas-critical-B")), tc.options...)
			require.NoError(t, err)
			require.Equal(t, codes.BadOption, probeResp.Code())
			require.Contains(t, string(bodyToBytes(t, probeResp.Body())), tc.optionID)

			getResp, err := cc.Get(ctx, "/store")
			require.NoError(t, err)
			require.Equal(t, codes.Content, getResp.Code())
			require.Equal(t, []byte("atlas-critical-A"), bodyToBytes(t, getResp.Body()))
		})
	}
}

func TestConnWithCSMExchangeTimeout(t *testing.T) {
	type args struct {
		clientOptions []Option
		serverOptions []server.Option
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "client-server-no-csm",
			args: args{
				clientOptions: []Option{},
				serverOptions: []server.Option{},
			},
			wantErr: false,
		},
		{
			name: "client-server-csm-success",
			args: args{
				clientOptions: []Option{
					options.WithCSMExchangeTimeout(time.Second * 3),
				},
			},
			wantErr: false,
		},
		{
			name: "client-server-csm-timeout",
			args: args{
				clientOptions: []Option{
					options.WithCSMExchangeTimeout(time.Second * 3),
				},
				serverOptions: []server.Option{
					options.WithDisableTCPSignalMessageCSM(),
				},
			},
			wantErr: true,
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

			s := NewServer(tt.args.serverOptions...)
			defer s.Stop()
			wg.Add(1)
			go func() {
				defer wg.Done()
				errS := s.Serve(l)
				assert.NoError(t, errS)
			}()

			cc, err := Dial(l.Addr().String(), tt.args.clientOptions...)
			if tt.wantErr {
				require.Nil(t, cc)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cc)
			defer func() {
				_ = cc.Close()
				<-cc.Done()
			}()
			// The system accepts the connection before Serve runs: wait until it
			// does, as Serve fails on a server that was stopped before.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, cc.Ping(ctx))
		})
	}
}

// A handler of the client, /trigger, sends a request while a request of
// another handler, /a, holds the only slot of the parallel request limit. The
// server sends /trigger before the response that frees the slot, so the reader
// runs /trigger first: unless it hands the reader over before it waits, the
// response is never read.
//
// /a may first wait for the slot that /start holds, and hand the reader over
// then. Once its request is written, /a hands the reader over again if the
// reader is busy; if /trigger already runs on it, that hand-off lets the
// response be read without /trigger's own, so the test may rarely pass
// without the fix, but it does not fail with it.
func TestConnHandlerRequestWaitsForRequestLimit(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	sendRequest := func(cc *client.Conn, path string, token message.Token) error {
		req := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		if errP := req.SetPath(path); errP != nil {
			return errP
		}
		return cc.WriteMessage(req)
	}
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, errP := r.Path()
		if errP != nil {
			// the responses to /a and /trigger
			return
		}
		switch path {
		case "/start":
			if errS := sendRequest(w.Conn(), "/a", message.Token{0x55}); errS != nil {
				t.Error(errS)
			}
		case "/slow":
			if errS := sendRequest(w.Conn(), "/trigger", message.Token{0x77}); errS != nil {
				t.Error(errS)
			}
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(path))); errS != nil {
			t.Error(errS)
		}
	}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	slowErr := make(chan error, 1)
	triggerErr := make(chan error, 1)
	get := func(cc *client.Conn, path string) error {
		resp, errG := cc.Get(ctx, path)
		if errG == nil {
			cc.ReleaseMessage(resp)
		}
		return errG
	}
	var cc *client.Conn
	cc, err = Dial(l.Addr().String(), options.WithMux(mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		path, _ := r.Options().Path()
		switch path {
		case "/a":
			slowErr <- get(cc, "/slow")
		case "/trigger":
			triggerErr <- get(cc, "/other")
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done"))); errS != nil {
			t.Error(errS)
		}
	})))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	require.NoError(t, get(cc, "/start"))
	for _, ch := range []chan error{slowErr, triggerErr} {
		select {
		case errG := <-ch:
			require.NoError(t, errG)
		case <-ctx.Done():
			require.Fail(t, "a handler request did not complete")
		}
	}
}

// Handlers that send a request to a peer that never answers wait for the only
// slot of the parallel request limit. The reader hands itself over before such
// a wait only up to a bound, so the handlers of one connection stay bounded
// however many requests the peer sends, and they all return once the
// connection closes.
func TestConnHandlersWaitingForRequestLimitAreBounded(t *testing.T) {
	const queueSize = 2
	const numRequests = 20
	l, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	var entered, returned atomic.Int32
	serverConn := make(chan *client.Conn, 1)
	s := NewServer(options.WithReceivedMessageQueueSize(queueSize), options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if entered.Add(1) == 1 {
			serverConn <- w.Conn()
		}
		defer returned.Add(1)
		resp, errG := w.Conn().Get(w.Conn().Context(), "/trigger")
		if errG == nil {
			w.Conn().ReleaseMessage(resp)
		}
	}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	unblock := make(chan struct{})
	cc, err := Dial(l.Addr().String(), options.WithLimitClientParallelRequest(0), options.WithLimitClientEndpointParallelRequest(0),
		options.WithMux(mux.HandlerFunc(func(mux.ResponseWriter, *mux.Message) {
			// never answer the requests of the server's handlers
			<-unblock
		})))
	require.NoError(t, err)
	defer func() {
		close(unblock)
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	// The requests are never answered; they end with the test.
	ctx, cancel := context.WithCancel(context.Background())
	var requests sync.WaitGroup
	defer requests.Wait()
	defer cancel()
	for range numRequests {
		requests.Add(1)
		go func() {
			defer requests.Done()
			resp, errG := cc.Get(ctx, "/a")
			if errG == nil {
				cc.ReleaseMessage(resp)
			}
		}()
	}
	// The first handler holds the slot and hands the reader over once its
	// request is written (not bounded); then queueSize handlers wait for the
	// slot after a hand-off, and one more waits for it on the reading loop.
	const bound = queueSize + 2
	require.Eventually(t, func() bool {
		return entered.Load() == bound
	}, 2*time.Second, 10*time.Millisecond, "handlers waiting for the slot did not hand the reader over")
	require.Never(t, func() bool {
		return entered.Load() > bound
	}, 200*time.Millisecond, 10*time.Millisecond, "more handlers started than the bound allows")

	// Closing the connection of the waiting handlers lets them all return.
	require.NoError(t, (<-serverConn).Close())
	require.Eventually(t, func() bool {
		return returned.Load() == entered.Load()
	}, 2*time.Second, 10*time.Millisecond, "handlers still wait after the connection closed")
}
