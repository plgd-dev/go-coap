package udp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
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
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

const Timeout = time.Second * 8

const (
	testNameOKA      = "ok-a"
	testNameOKB      = "ok-b"
	testNameNotFound = "notfound"
)

// TestDialDoesNotModifyOptionSlice dials concurrently with one shared option
// slice that has spare capacity. Dial must not write past the end of the
// slice into the caller's backing array, and so must not race with itself.
func TestDialDoesNotModifyOptionSlice(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()

	backing := []Option{options.WithMTU(1024), options.WithMaxMessageSize(2048)}
	opts := backing[:1]
	const dials = 8
	var wg sync.WaitGroup
	for range dials {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cc, errD := Dial(l.LocalAddr().String(), opts...)
			if !assert.NoError(t, errD) {
				return
			}
			assert.NoError(t, cc.Close())
			<-cc.Done()
		}()
	}
	wg.Wait()

	require.IsType(t, options.MTUOpt{}, backing[0])
	require.IsType(t, options.MaxMessageSizeOpt{}, backing[1], "Dial must not overwrite the caller's option backing array")
}

// TestDialClosesSocket checks that Dial still applies WithCloseSocket, so
// closing the client closes the socket that Dial opened, for nil, empty and
// non-empty options.
func TestDialClosesSocket(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()

	tests := []struct {
		name string
		opts []Option
	}{
		{name: "nil", opts: nil},
		{name: "empty", opts: []Option{}},
		{name: "options", opts: []Option{options.WithMTU(1024), options.WithMaxMessageSize(2048)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, errD := Dial(l.LocalAddr().String(), tt.opts...)
			require.NoError(t, errD)
			conn := cc.NetConn()
			require.NoError(t, cc.Close())
			<-cc.Done()
			_, errW := conn.Write([]byte{0})
			require.ErrorIs(t, errW, net.ErrClosed, "Dial must close the socket it opened")
		})
	}
}

func TestConnGet(t *testing.T) {
	type args struct {
		path string
		opts message.Options
		typ  message.Type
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
			name: "ok-b-non",
			args: args{
				path: "/b-non",
				typ:  message.NonConfirmable,
			},
			wantCode:          codes.Content,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte("b"),
		},
		{
			name: "ok-empty",
			args: args{
				path: "/empty",
			},
			wantCode:          codes.Content,
			wantContentFormat: &message.TextPlain,
			wantPayload:       []byte(nil),
		},
		{
			name: testNameNotFound,
			args: args{
				path: "/c",
			},
			wantCode: codes.NotFound,
		},
	}

	l, err := coapNet.NewListenUDP("udp", "")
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
		errS := w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
		require.NoError(t, errS)
		require.NotNil(t, w.Conn())
		require.Equal(t, message.Confirmable, r.Type())
	}))
	require.NoError(t, err)
	err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errS)
		require.NotNil(t, w.Conn())
		assert.Equal(t, message.Confirmable, r.Type())
	}))
	require.NoError(t, err)
	err = m.Handle("/b-non", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errS)
		require.NotNil(t, w.Conn())
		assert.NotEqual(t, message.Confirmable, r.Type())
	}))
	require.NoError(t, err)
	err = m.Handle("/empty", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		// Calling SetResponse was failing with an EOF error when the reader is empty
		// https://github.com/plgd-dev/go-coap/issues/157
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte{}))
		require.NoError(t, errS)
		require.NotNil(t, w.Conn())
		require.Equal(t, message.Confirmable, r.Type())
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

	cc, err := Dial(l.LocalAddr().String())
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

			req, err := cc.NewGetRequest(ctx, tt.args.path, tt.args.opts...)
			require.NoError(t, err)

			req.SetType(tt.args.typ)

			got, err := cc.Do(req)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCode, got.Code())
			require.Positive(t, got.Sequence())
			if tt.wantContentFormat != nil {
				ct, errC := got.ContentFormat()
				require.NoError(t, errC)
				require.Equal(t, *tt.wantContentFormat, ct)
			}
			if tt.wantPayload != nil {
				buf := bytes.NewBuffer(nil)
				if got.Body() != nil {
					_, errR := buf.ReadFrom(got.Body())
					require.NoError(t, errR)
				}

				require.Equal(t, tt.wantPayload, buf.Bytes())
			} else {
				require.Nil(t, got.Body())
			}
		})
	}
}

func TestConnGetSeparateMessage(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()
	err = m.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		r.Hijack()
		go func() {
			defer w.Conn().ReleaseMessage(r.Message)
			time.Sleep(time.Second * 1)
			assert.Equal(t, codes.GET, r.Code())
			assert.Equal(t, message.Confirmable, r.Type())
			customResp := message.Message{
				Code:    codes.Content,
				Token:   r.Token(),
				Options: make(message.Options, 0, 16),
				// Body:    bytes.NewReader(make([]byte, 10)),
			}
			optsBuf := make([]byte, 32)
			opts, used, errS := customResp.Options.SetContentFormat(optsBuf, message.TextPlain)
			if errors.Is(errS, message.ErrTooSmall) {
				optsBuf = append(optsBuf, make([]byte, used)...)
				opts, _, errS = customResp.Options.SetContentFormat(optsBuf, message.TextPlain)
			}
			if errS != nil {
				log.Printf("cannot set options to response: %v", errS)
				return
			}
			customResp.Options = opts
			msg := pool.NewMessage(r.Context())
			msg.SetMessage(customResp)
			errW := w.Conn().WriteMessage(msg)
			if errW != nil && !errors.Is(errW, context.Canceled) {
				log.Printf("cannot set response: %v", errW)
			}
		}()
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

	cc, err := Dial(l.LocalAddr().String(), options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		require.Failf(t, "Unexpected msg", "Received unexpected message: %+v", r)
	}))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*3600)
	defer cancel()

	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	req.SetType(message.Confirmable)
	req.SetMessageID(message.GetMID())
	resp, err := cc.Do(req)
	require.NoError(t, err)
	assert.Equal(t, codes.Content, resp.Code())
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
			l, err := coapNet.NewListenUDP("udp", "")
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
				require.NotNil(t, w.Conn())
				assert.Equal(t, message.Confirmable, r.Type())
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
				require.NotNil(t, w.Conn())
				assert.Equal(t, message.Confirmable, r.Type())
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

			cc, err := Dial(l.LocalAddr().String())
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
			l, err := coapNet.NewListenUDP("udp", "")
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
				require.NotNil(t, w.Conn())
				assert.Equal(t, message.Confirmable, r.Type())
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
				require.NotNil(t, w.Conn())
				assert.Equal(t, message.Confirmable, r.Type())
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

			cc, err := Dial(l.LocalAddr().String())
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

	l, err := coapNet.NewListenUDP("udp", "")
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
		require.NotNil(t, w.Conn())
		assert.Equal(t, message.Confirmable, r.Type())
	}))
	require.NoError(t, err)
	err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.DELETE, r.Code())
		errH := w.SetResponse(codes.Deleted, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errH)
		require.NotNil(t, w.Conn())
		assert.Equal(t, message.Confirmable, r.Type())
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

	cc, err := Dial(l.LocalAddr().String())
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
	l, err := coapNet.NewListenUDP("udp", "")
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

	cc, err := Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	err = cc.Ping(ctx)
	require.NoError(t, err)
}

// A Ping that waits for its reply ends with an error when the connection
// closes, whatever its context.
func TestConnPingEndsWhenConnectionCloses(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() { require.NoError(t, l.Close()) }()

	cc, err := Dial(l.LocalAddr().String())
	require.NoError(t, err)
	pinged := make(chan error, 1)
	go func() { pinged <- cc.Ping(context.Background()) }()
	// The peer receives the Ping and never answers it.
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	_, _, err = l.ReadWithContext(ctx, make([]byte, 1500))
	require.NoError(t, err)

	require.NoError(t, cc.Close())
	select {
	case err := <-pinged:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(Timeout):
		require.FailNow(t, "the Ping did not end when the connection closed")
	}
	<-cc.Done()
}

func TestClientInactiveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	ld, err := coapNet.NewListenUDP("udp4", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	checkClose := semaphore.NewWeighted(1)
	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)

	sd := NewServer(
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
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
		ld.LocalAddr().String(),
		options.WithInactivityMonitor(100*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*100)),
		options.WithReceivedMessageQueueSize(32),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}),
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

	// wait for fire inactivity
	time.Sleep(time.Second * 2)

	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestClientKeepAliveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	ld, err := coapNet.NewListenUDP("udp4", "")
	require.NoError(t, err)

	var serverWg sync.WaitGroup
	serverWg.Add(1)
	defer serverWg.Wait()
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	go func() {
		defer serverWg.Done()
		for {
			_, _, errR := ld.ReadWithContext(ctx, make([]byte, 1024))
			if errR != nil {
				// Close racing with the read surfaces either as net.ErrClosed
				// (read interrupted in the socket) or as ErrConnectionIsClosed
				// (listener already marked closed).
				if errors.Is(errR, net.ErrClosed) || errors.Is(errR, coapNet.ErrConnectionIsClosed) {
					return
				}
			}
			assert.NoError(t, errR)
		}
	}()

	checkClose := semaphore.NewWeighted(1)
	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	cc, err := Dial(
		ld.LocalAddr().String(),
		options.WithKeepAlive(3, 100*time.Millisecond, func(cc *client.Conn) {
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

	// send ping to create server side connection
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = cc.Get(ctxPing, "/tmp")
	require.Error(t, err)

	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestClientRejectsMalformedConfirmableWithoutClosingConnection(t *testing.T) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	cc, err := Dial(peer.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()
	clientAddr, ok := cc.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)

	sendAndRead := func(req []byte) []byte {
		errD := peer.SetDeadline(time.Now().Add(time.Second))
		require.NoError(t, errD)
		_, errW := peer.WriteToUDP(req, clientAddr)
		require.NoError(t, errW)
		buf := make([]byte, 1500)
		n, _, errR := peer.ReadFromUDP(buf)
		require.NoError(t, errR)
		return buf[:n]
	}
	requireReset := func(datagram []byte, mid uint16) {
		require.Len(t, datagram, 4)
		require.Equal(t, byte(0x70), datagram[0])
		require.Equal(t, byte(0x00), datagram[1])
		require.Equal(t, mid, uint16(datagram[2])<<8|uint16(datagram[3]))
	}

	// Unknown version (RFC 7252 section 3) is silently ignored.
	_, err = peer.WriteToUDP([]byte{0x09, 0x01, 0x11, 0x11}, clientAddr)
	require.NoError(t, err)
	// Malformed CON: version=1, type=CON, TKL=9 (invalid), MID=0x2222.
	requireReset(sendAndRead([]byte{0x49, 0x01, 0x22, 0x22}), 0x2222)
	// The same connection still answers a valid CoAP ping.
	requireReset(sendAndRead([]byte{0x40, 0x00, 0x33, 0x33}), 0x3333)
	require.NoError(t, cc.Context().Err())
}

// A handler of the client, /trigger, sends a request while a request of
// another handler, /a, holds the only slot of the parallel request limit or of
// NSTART (RFC 7252 §4.7). /trigger is queued before the message that frees the
// slot, so the reader runs it first: unless it hands the reader over before it
// waits, that message is never read.
//
// The response to a NON request is read by the reader. The ACK of a CON
// request is handled by the receive path, which blocks while the queue is
// full, so the nstart case fills the queue behind /trigger.
//
// /a hands the reader over once, when its request is sent, while the reader
// runs /a itself, so that hand-off cannot let /trigger pass.
func TestConnHandlerRequestWaitsForRequestSlot(t *testing.T) {
	tests := []struct {
		name string
		typ  message.Type
		opts []Option
	}{
		{name: "parallelRequestLimit", typ: message.NonConfirmable},
		{
			name: "nstart",
			typ:  message.Confirmable,
			opts: []Option{
				options.WithLimitClientParallelRequest(0),
				options.WithLimitClientEndpointParallelRequest(0),
				options.WithReceivedMessageQueueSize(1),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testConnHandlerRequestWaitsForRequestSlot(t, tt.typ, tt.opts...)
		})
	}
}

func readPeerMessage(t *testing.T, peer *net.UDPConn, deadline time.Time) (*pool.Message, *net.UDPAddr) {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(deadline))
	buf := make([]byte, 1500)
	n, addr, err := peer.ReadFromUDP(buf)
	require.NoError(t, err)
	m := pool.NewMessage(context.Background())
	_, err = m.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	return m, addr
}

type peerMessage struct {
	typ   message.Type
	code  codes.Code
	mid   int32
	token message.Token
	path  string
}

func writePeerMessage(t *testing.T, peer *net.UDPConn, addr *net.UDPAddr, pm peerMessage) {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(pm.typ)
	m.SetCode(pm.code)
	m.SetMessageID(pm.mid)
	m.SetToken(pm.token)
	if pm.path != "" {
		require.NoError(t, m.SetPath(pm.path))
	}
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = peer.WriteToUDP(data, addr)
	require.NoError(t, err)
}

func testConnHandlerRequestWaitsForRequestSlot(t *testing.T, slowType message.Type, opts ...Option) {
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, peer.Close())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	slowErr := make(chan error, 1)
	triggerErr := make(chan error, 1)
	doGet := func(cc *client.Conn, path string, typ message.Type) error {
		req, errR := cc.NewGetRequest(ctx, path)
		if errR != nil {
			return errR
		}
		defer cc.ReleaseMessage(req)
		req.SetType(typ)
		resp, errG := cc.Do(req)
		if errG == nil {
			cc.ReleaseMessage(resp)
		}
		return errG
	}
	var cc *client.Conn
	cc, err = Dial(peer.LocalAddr().String(), append([]Option{options.WithMux(mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		path, _ := r.Options().Path()
		switch path {
		case "/a":
			slowErr <- doGet(cc, "/slow", slowType)
		case "/trigger":
			triggerErr <- doGet(cc, "/other", message.Confirmable)
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done"))); errS != nil {
			t.Error(errS)
		}
	}))}, opts...)...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()

	// The peer learns the address of the client from a first request.
	helloErr := make(chan error, 1)
	go func() {
		resp, errG := cc.Get(ctx, "/hello")
		if errG == nil {
			cc.ReleaseMessage(resp)
		}
		helloErr <- errG
	}()
	deadline := time.Now().Add(2 * time.Second)
	hello, addr := readPeerMessage(t, peer, deadline)
	writePeerMessage(t, peer, addr, peerMessage{typ: message.Acknowledgement, code: codes.Content, mid: hello.MessageID(), token: hello.Token()})
	require.NoError(t, <-helloErr)

	writePeerMessage(t, peer, addr, peerMessage{typ: message.Confirmable, code: codes.GET, mid: 0x200, token: message.Token{0x55}, path: "/a"})
	var slow *pool.Message
	for slow == nil {
		m, _ := readPeerMessage(t, peer, deadline)
		if path, errP := m.Path(); errP == nil && path == "/slow" {
			slow = m
		}
	}
	writePeerMessage(t, peer, addr, peerMessage{typ: message.Confirmable, code: codes.GET, mid: 0x100, token: message.Token{0x77}, path: "/trigger"})
	if slowType == message.Confirmable {
		// Fill the queue, of one message, and block the receive path, so that
		// it does not read the ACK of /slow.
		for i := range int32(4) {
			writePeerMessage(t, peer, addr, peerMessage{typ: message.NonConfirmable, code: codes.GET, mid: 0x300 + i, token: message.Token{0x66, byte(i)}, path: "/n"})
		}
		writePeerMessage(t, peer, addr, peerMessage{typ: message.Acknowledgement, code: codes.Content, mid: slow.MessageID(), token: slow.Token()})
	} else {
		writePeerMessage(t, peer, addr, peerMessage{typ: message.NonConfirmable, code: codes.Content, mid: 0x101, token: slow.Token()})
	}

	var answeredA, answeredTrigger bool
	for !answeredA || !answeredTrigger {
		m, from := readPeerMessage(t, peer, deadline)
		switch {
		case m.Code() == codes.GET && m.Type() == message.Confirmable:
			writePeerMessage(t, peer, from, peerMessage{typ: message.Acknowledgement, code: codes.Content, mid: m.MessageID(), token: m.Token()})
		case m.Code() == codes.GET:
			writePeerMessage(t, peer, from, peerMessage{typ: message.NonConfirmable, code: codes.Content, mid: 0x102, token: m.Token()})
		case bytes.Equal(m.Token(), message.Token{0x55}):
			answeredA = true
		case bytes.Equal(m.Token(), message.Token{0x77}):
			answeredTrigger = true
		}
	}
	require.NoError(t, <-slowErr)
	require.NoError(t, <-triggerErr)
}
