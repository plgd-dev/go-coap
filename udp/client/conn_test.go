package client_test

import (
	"bytes"
	"context"
	"encoding/hex"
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
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testNumParallel = 64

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

func TestQBlockAutoDiscoveryUsesQBlock2(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	server := udp.NewServer(
		options.WithQBlockwise(options.QBlockwiseAuto),
	)
	defer server.Stop()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.Serve(listener)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := udp.Dial(listener.LocalAddr().String(),
		options.WithQBlockwise(options.QBlockwiseAuto),
	)
	require.NoError(t, err)
	defer conn.Close()

	req, err := conn.NewGetRequest(ctx, "/.well-known/core")
	require.NoError(t, err)
	qBlock, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, false)
	require.NoError(t, err)
	req.SetOptionUint32(message.QBlock2, qBlock)
	response, err := conn.Do(req)
	require.NoError(t, err)
	defer conn.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	responseQBlock := mustGetOptionUint32(t, response, message.QBlock2)
	responseSZX, responseNUM, responseMore, err := blockwise.DecodeQBlockOption(responseQBlock)
	require.NoError(t, err)
	require.Equal(t, blockwise.SZX16, responseSZX)
	require.Zero(t, responseNUM)
	require.False(t, responseMore)
	require.Equal(t, []byte("</>;rt=\"core\""), bodyToBytes(t, response.Body()))

	conn.Close()
	server.Stop()
	select {
	case err = <-serverDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func mustGetOptionUint32(t *testing.T, msg *pool.Message, option message.OptionID) uint32 {
	t.Helper()
	value, err := msg.GetOptionUint32(option)
	require.NoError(t, err)
	return value
}

func TestConnDeduplication(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()

	var cnt atomic.Int32
	// The response counts up with every get
	// so we can check if the handler is only called once per message ID
	err = m.Handle("/count", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		cnt.Add(1)
		errH := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{byte(cnt.Load())}))
		require.NoError(t, errH)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)

	s := udp.NewServer(options.WithMux(m),
		options.WithErrors(func(err error) {
			require.NoError(t, err)
		}))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String(),
		options.WithErrors(func(err error) {
			require.NoError(t, err)
		}),
	)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	// Setup done - Run Tests

	// Process several datagrams that reflect retries and block transfer with duplicate messages
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*60)
	defer cancel()

	var got *pool.Message

	// Same request, executed twice (needs the same token)
	getReq, err := cc.NewGetRequest(ctx, "/count")
	getReq.SetMessageID(1)

	require.NoError(t, err)
	got, err = cc.Do(getReq)
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())
	ct, err := got.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppOctets, ct)
	require.Equal(t, []byte{1}, bodyToBytes(t, got.Body()))

	// Do the same request with the same message ID
	// and expect the response from the first request
	got, err = cc.Do(getReq)
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())
	ct, err = got.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppOctets, ct)
	require.Equal(t, []byte{1}, bodyToBytes(t, got.Body()))
}

func TestConnDeduplicationRetransmission(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()

	var cnt atomic.Int32
	// The response counts up with every get
	// so we can check if the handler is only called once per message ID
	once := sync.Once{}
	err = m.Handle("/count", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.GET, r.Code())
		cnt.Add(1)
		errH := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{byte(cnt.Load())}))
		require.NoError(t, errH)

		// Only one delay to trigger retransmissions
		once.Do(func() {
			<-time.After(200 * time.Millisecond)
		})
	}))
	require.NoError(t, err)

	s := udp.NewServer(options.WithMux(m),
		options.WithErrors(func(err error) {
			require.NoError(t, err)
		}),
	)
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String(),
		options.WithErrors(func(err error) {
			require.NoError(t, err)
		}),
		options.WithTransmission(1, 100*time.Millisecond, 50),
	)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	// Setup done - Run Tests

	// Process several datagrams that reflect retries and block transfer with duplicate messages
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*60)
	defer cancel()

	var got *pool.Message

	// First request should get "1" as result
	// and is repeated due to retransmission parameters
	got, err = cc.Get(ctx, "/count")
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())
	ct, err := got.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppOctets, ct)
	require.Equal(t, []byte{1}, bodyToBytes(t, got.Body()))

	// Second request should get "2" as result
	// verifying that the handler was not called on retransmissions
	got, err = cc.Get(ctx, "/count")
	require.NoError(t, err)
	require.Equal(t, codes.Content.String(), got.Code().String())
	ct, err = got.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppOctets, ct)
	require.Equal(t, []byte{2}, bodyToBytes(t, got.Body()))
}

func TestConnDeduplicationNonConfirmable(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	m := mux.NewRouter()

	var cnt atomic.Int32
	err = m.Handle("/count", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		cnt.Add(1)
		errH := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{byte(cnt.Load())}))
		require.NoError(t, errH)
	}))
	require.NoError(t, err)
	// Messages without a matching route, such as an Empty message, are counted
	// here. A response never reaches the router: whether one is processed is
	// covered by TestConnNonRequestDuplicateNotAnsweredWithCachedResponse.
	var unrouted atomic.Int32
	m.DefaultHandle(mux.HandlerFunc(func(mux.ResponseWriter, *mux.Message) {
		unrouted.Add(1)
	}))

	s := udp.NewServer(options.WithMux(m))
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := conn.Close()
		require.NoError(t, errC)
	}()

	exchange := func(typ message.Type, mid int32, token message.Token) *pool.Message {
		req := pool.NewMessage(context.Background())
		errS := req.SetupGet("/count", token)
		require.NoError(t, errS)
		req.SetType(typ)
		req.SetMessageID(mid)
		data, errM := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		_, errW := conn.Write(data)
		require.NoError(t, errW)
		errD := conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		require.NoError(t, errD)
		buf := make([]byte, 4096)
		n, errR := conn.Read(buf)
		require.NoError(t, errR)
		resp := pool.NewMessage(context.Background())
		_, errU := resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, errU)
		return resp
	}

	// A duplicated NON request must be answered from the cache, not processed again.
	got := exchange(message.NonConfirmable, 0x1000, message.Token{0x0a})
	require.Equal(t, message.Token{0x0a}, got.Token())
	require.Equal(t, []byte{1}, bodyToBytes(t, got.Body()))
	responseMID := got.MessageID()

	got = exchange(message.NonConfirmable, 0x1000, message.Token{0x0a})
	require.Equal(t, message.Token{0x0a}, got.Token())
	require.Equal(t, []byte{1}, bodyToBytes(t, got.Body()))
	require.Equal(t, int32(1), cnt.Load())

	// A new request that happens to reuse the message ID of the server's
	// response must be processed, not answered with the cached response.
	got = exchange(message.Confirmable, responseMID, message.Token{0x0b})
	require.Equal(t, message.Acknowledgement, got.Type())
	require.Equal(t, message.Token{0x0b}, got.Token())
	require.Equal(t, []byte{2}, bodyToBytes(t, got.Body()))
	require.Equal(t, int32(2), cnt.Load())

	for _, code := range []codes.Code{codes.Content, codes.Empty} {
		nonRequest := pool.NewMessage(context.Background())
		nonRequest.SetType(message.NonConfirmable)
		nonRequest.SetMessageID(0x1000)
		nonRequest.SetCode(code)
		if code == codes.Content {
			nonRequest.SetToken(message.Token{0x0a})
		}
		data, errM := nonRequest.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		_, errW := conn.Write(data)
		require.NoError(t, errW)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(300*time.Millisecond)))

		_, errR := conn.Read(make([]byte, 4096))
		require.Error(t, errR, "non-request code %v must not receive the cached response", code)
		var netErr net.Error
		require.ErrorAs(t, errR, &netErr)
		require.True(t, netErr.Timeout())
	}

	// A CON response reusing the request's Message ID is a duplicate too: it
	// gets an Empty ACK, not the cached response (RFC 7252 §4.5, §5.2.1).
	conResponse := pool.NewMessage(context.Background())
	conResponse.SetType(message.Confirmable)
	conResponse.SetMessageID(0x1000)
	conResponse.SetCode(codes.Content)
	conResponse.SetToken(message.Token{0x0a})
	data, err := conResponse.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = conn.Write(data)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	ack := pool.NewMessage(context.Background())
	_, err = ack.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, codes.Empty, ack.Code())
	require.Equal(t, int32(0x1000), ack.MessageID())
	require.Empty(t, ack.Token())
	require.Nil(t, ack.Body())

	// The messages reuse a request's Message ID: they are duplicates (RFC 7252
	// §4.5), and the Empty message does not reach the router.
	require.Equal(t, int32(2), cnt.Load())
	require.Zero(t, unrouted.Load())
}

func testParallelConnGet(t *testing.T, numParallel int) {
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

	s := udp.NewServer(options.WithMux(m))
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

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wg sync.WaitGroup
			wg.Add(numParallel)
			for i := 0; i < numParallel; i++ {
				go func() {
					defer wg.Done()
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					got, err := cc.Get(ctx, tt.args.path, tt.args.opts...)
					if tt.wantErr {
						assert.Error(t, err)
						return
					}
					if !assert.NoError(t, err) {
						return
					}
					if !assert.Equal(t, tt.wantCode, got.Code()) {
						return
					}
					if tt.wantContentFormat != nil {
						ct, err := got.ContentFormat()
						assert.NoError(t, err)
						assert.Equal(t, *tt.wantContentFormat, ct)
						if !assert.NotNil(t, got.Body()) {
							return
						}
						buf := bytes.NewBuffer(nil)
						_, err = buf.ReadFrom(got.Body())
						assert.NoError(t, err)
						assert.Equal(t, tt.wantPayload, buf.Bytes())
					}
				}()
			}
			wg.Wait()
		})
	}
}

func TestParallelConnGet(t *testing.T) {
	testParallelConnGet(t, testNumParallel)
}

func TestConnGet(t *testing.T) {
	testParallelConnGet(t, 1)
}

func TestConnPostWithoutToken(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()

	payload := bytes.Repeat([]byte("payload"), 500)
	receivedBody := make(chan []byte, 1)
	m := mux.NewRouter()
	require.NoError(t, m.Handle("/tokenless", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		require.Empty(t, r.Token())
		body, readErr := r.ReadBody()
		require.NoError(t, readErr)
		receivedBody <- body
		require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok"))))
	})))

	s := udp.NewServer(options.WithMux(m))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()
	defer wg.Wait()
	defer s.Stop()

	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	req, err := cc.NewPostRequest(ctx, "/tokenless", message.AppOctets, bytes.NewReader(payload))
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetToken(nil)

	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.Changed, resp.Code())
	require.Empty(t, resp.Token())
	require.Equal(t, payload, <-receivedBody)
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
			customResp := message.Message{
				Code:    codes.Content,
				Token:   r.Token(),
				Options: make(message.Options, 0, 16),
				// Body:    bytes.NewReader(make([]byte, 10)),
			}
			optsBuf := make([]byte, 32)
			opts, used, errH := customResp.Options.SetContentFormat(optsBuf, message.TextPlain)
			if errors.Is(errH, message.ErrTooSmall) {
				optsBuf = append(optsBuf, make([]byte, used)...)
				opts, _, errH = customResp.Options.SetContentFormat(optsBuf, message.TextPlain)
			}
			if errH != nil {
				log.Printf("cannot set options to response: %v", errH)
				return
			}
			customResp.Options = opts
			resp := pool.NewMessage(r.Context())
			resp.SetMessage(customResp)

			errW := w.Conn().WriteMessage(resp)
			if errW != nil && !errors.Is(errW, context.Canceled) {
				log.Printf("cannot set response: %v", errW)
			}
		}()
	}))
	require.NoError(t, err)

	s := udp.NewServer(options.WithMux(m))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String(), options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		require.Failf(t, "Unexpected msg", "Received unexpected message: %+v", r)
	}))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()

	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	req.SetType(message.Confirmable)
	req.SetMessageID(message.GetMID())
	resp, err := cc.Do(req)
	require.NoError(t, err)
	assert.Equal(t, codes.Content, resp.Code())
}

func testConnPost(t *testing.T, numParallel int) {
	type args struct {
		path          string
		contentFormat message.MediaType
		payload       func() io.ReadSeeker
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
				payload:       func() io.ReadSeeker { return bytes.NewReader(make([]byte, 7000)) },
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
				payload:       func() io.ReadSeeker { return bytes.NewReader([]byte("b-send")) },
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
				payload:       func() io.ReadSeeker { return bytes.NewReader(make([]byte, 21)) },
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

			s := udp.NewServer(options.WithMux(m))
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

			var wgNumParallel sync.WaitGroup
			wgNumParallel.Add(numParallel)
			for i := 0; i < numParallel; i++ {
				go func() {
					defer wgNumParallel.Done()
					ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
					defer cancel()
					got, err := cc.Post(ctx, tt.args.path, tt.args.contentFormat, tt.args.payload(), tt.args.opts...)
					if tt.wantErr {
						assert.Error(t, err)
						return
					}
					if !assert.NoError(t, err) {
						return
					}
					if !assert.Equal(t, tt.wantCode, got.Code()) {
						return
					}
					if tt.wantContentFormat != nil {
						ct, err := got.ContentFormat()
						assert.NoError(t, err)
						assert.Equal(t, *tt.wantContentFormat, ct)
						if !assert.NotNil(t, got.Body()) {
							return
						}
						buf := bytes.NewBuffer(nil)
						_, err = buf.ReadFrom(got.Body())
						assert.NoError(t, err)
						assert.Equal(t, tt.wantPayload, buf.Bytes())
					}
				}()
			}
			wgNumParallel.Wait()
		})
	}
}

func TestConnPost(t *testing.T) {
	testConnPost(t, 1)
}

func TestParallelConnPost(t *testing.T) {
	testConnPost(t, testNumParallel)
}

func testConnPut(t *testing.T, numParallel int) {
	type args struct {
		path          string
		contentFormat message.MediaType
		payload       func() io.ReadSeeker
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
				payload:       func() io.ReadSeeker { return bytes.NewReader(make([]byte, 7000)) },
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
				payload:       func() io.ReadSeeker { return bytes.NewReader([]byte("b-send")) },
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
				payload:       func() io.ReadSeeker { return bytes.NewReader(make([]byte, 21)) },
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

			s := udp.NewServer(options.WithMux(m))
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
			var wgNumParallel sync.WaitGroup
			wgNumParallel.Add(numParallel)
			for i := 0; i < numParallel; i++ {
				go func() {
					defer wgNumParallel.Done()
					ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
					defer cancel()
					got, err := cc.Put(ctx, tt.args.path, tt.args.contentFormat, tt.args.payload(), tt.args.opts...)
					if tt.wantErr {
						assert.Error(t, err)
						return
					}
					if !assert.NoError(t, err) {
						return
					}
					if !assert.Equal(t, tt.wantCode, got.Code()) {
						return
					}
					if tt.wantContentFormat != nil {
						ct, err := got.ContentFormat()
						assert.NoError(t, err)
						assert.Equal(t, *tt.wantContentFormat, ct)
						if !assert.NotNil(t, got.Body()) {
							return
						}
						buf := bytes.NewBuffer(nil)
						_, err = buf.ReadFrom(got.Body())
						assert.NoError(t, err)
						assert.Equal(t, tt.wantPayload, buf.Bytes())
					}
				}()
			}
			wgNumParallel.Wait()
		})
	}
}

func TestConnPut(t *testing.T) {
	testConnPut(t, 1)
}

func TestParallelConnPut(t *testing.T) {
	testConnPut(t, testNumParallel)
}

func testConnDelete(t *testing.T, numParallel int) {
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
		errS := w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader(make([]byte, 5330)))
		require.NoError(t, errS)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)
	err = m.Handle("/b", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		assert.Equal(t, codes.DELETE, r.Code())
		errS := w.SetResponse(codes.Deleted, message.TextPlain, bytes.NewReader([]byte("b")))
		require.NoError(t, errS)
		require.NotEmpty(t, w.Conn())
	}))
	require.NoError(t, err)

	s := udp.NewServer(options.WithMux(m))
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

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wgNumParallel sync.WaitGroup
			wgNumParallel.Add(numParallel)
			for i := 0; i < numParallel; i++ {
				go func() {
					defer wgNumParallel.Done()
					ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
					defer cancel()
					got, err := cc.Delete(ctx, tt.args.path, tt.args.opts...)
					if tt.wantErr {
						assert.Error(t, err)
						return
					}
					if !assert.NoError(t, err) {
						return
					}
					if !assert.Equal(t, tt.wantCode, got.Code()) {
						return
					}
					if tt.wantContentFormat != nil {
						ct, err := got.ContentFormat()
						assert.NoError(t, err)
						assert.Equal(t, *tt.wantContentFormat, ct)
						if !assert.NotNil(t, got.Body()) {
							return
						}
						buf := bytes.NewBuffer(nil)
						_, err = buf.ReadFrom(got.Body())
						assert.NoError(t, err)
						assert.Equal(t, tt.wantPayload, buf.Bytes())
					}
				}()
			}
			wgNumParallel.Wait()
		})
	}
}

func TestConnDelete(t *testing.T) {
	testConnDelete(t, 1)
}

func TestParallelConnDelete(t *testing.T) {
	testConnDelete(t, testNumParallel)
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

	s := udp.NewServer()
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

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*200)
	defer cancel()
	err = cc.Ping(ctx)
	require.NoError(t, err)
}

func TestConnPingResponseIsReset(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	s := udp.NewServer()
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	// Send a raw CoAP Ping (Empty CON) and verify the response is RST per RFC 7252 §4.2
	conn, errD := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, errD)
	defer func() {
		errC := conn.Close()
		require.NoError(t, errC)
	}()

	// Build empty CON message: Ver=1, T=CON(0), TKL=0, Code=0.00, MID=1234
	ping := []byte{
		0x40,       // Ver=1, T=CON, TKL=0
		0x00,       // Code=0.00 (Empty)
		0x04, 0xd2, // MID=1234
	}
	_, errW := conn.Write(ping)
	require.NoError(t, errW)

	err = conn.SetReadDeadline(time.Now().Add(time.Second * 2))
	require.NoError(t, err)
	buf := make([]byte, 1024)
	n, errR := conn.Read(buf)
	require.NoError(t, errR)
	require.GreaterOrEqual(t, n, 4)

	// Parse response: verify type is RST (3) and MID matches
	respType := message.Type((buf[0] >> 4) & 0x3)
	respCode := codes.Code(buf[1])
	respMID := uint16(buf[2])<<8 | uint16(buf[3])
	require.Equal(t, message.Reset, respType, "CoAP Ping response must be RST per RFC 7252 §4.2")
	require.Equal(t, codes.Empty, respCode, "CoAP Ping response code must be 0.00 (Empty)")
	require.Equal(t, uint16(0x04d2), respMID, "CoAP Ping response MID must match request MID")
}

func TestConnRejectUnknownCriticalOptions(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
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

	s := udp.NewServer(options.WithMux(m))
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

	testCases := []struct {
		name          string
		rawRequestHex string
		optionID      string
	}{
		{
			name:          "unknown critical option 99",
			rawRequestHex: "43036f1166f302b573746f726510d14a01ff61746c61732d637269746963616c2d42",
			optionID:      "99",
		},
		{
			name:          "unknown critical option 13 after content format",
			rawRequestHex: "43036f1166f302b573746f7265101101ff61746c61732d637269746963616c2d42",
			optionID:      "13",
		},
		{
			name:          "if-none-match with illegal length",
			rawRequestHex: "43036f1166f30251006573746f726510ff61746c61732d637269746963616c2d42",
			optionID:      "5",
		},
		{
			name:          "repeated non-repeatable accept",
			rawRequestHex: "43036f1166f302b573746f72651051000100ff61746c61732d637269746963616c2d42",
			optionID:      "17",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			setupResp, err := cc.Put(ctx, "/store", message.TextPlain, bytes.NewReader([]byte("atlas-critical-A")))
			require.NoError(t, err)
			require.Equal(t, codes.Changed, setupResp.Code())

			rawReq, err := hex.DecodeString(tc.rawRequestHex)
			require.NoError(t, err)
			rawResp := sendRawUDPDatagram(t, l.LocalAddr().String(), rawReq)

			decodedResp := pool.NewMessage(context.Background())
			_, err = decodedResp.UnmarshalWithDecoder(coder.DefaultCoder, rawResp)
			require.NoError(t, err)

			require.Equal(t, message.Acknowledgement, decodedResp.Type())
			require.Equal(t, codes.BadOption, decodedResp.Code())
			require.Contains(t, string(bodyToBytes(t, decodedResp.Body())), tc.optionID)

			getResp, err := cc.Get(ctx, "/store")
			require.NoError(t, err)
			require.Equal(t, codes.Content, getResp.Code())
			require.Equal(t, []byte("atlas-critical-A"), bodyToBytes(t, getResp.Body()))
		})
	}
}

// unknownCriticalOption is a critical option that no layer knows.
const unknownCriticalOption = 99

// rawRequestWithUnknownCriticalOption returns a GET of type typ, with Message
// ID mid, token 0xab and an empty unknownCriticalOption.
func rawRequestWithUnknownCriticalOption(typ message.Type, mid uint16) []byte {
	return []byte{
		0x41 | byte(typ)<<4, byte(codes.GET), byte(mid >> 8), byte(mid), 0xab,
		0xd0, unknownCriticalOption - 13,
	}
}

// monitorCalls records the Message IDs of the requests a request monitor
// sees, without ever blocking the connection's read loop.
type monitorCalls chan int32

func (c monitorCalls) record(t *testing.T, req *pool.Message) {
	select {
	case c <- req.MessageID():
	default:
		t.Errorf("request monitor called more often than expected, for Message ID %d", req.MessageID())
	}
}

// requireOnce checks that the monitor saw the request with Message ID mid and
// no other request.
func (c monitorCalls) requireOnce(t *testing.T, mid uint16) {
	t.Helper()
	select {
	case got := <-c:
		require.Equal(t, int32(mid), got)
	case <-time.After(time.Second):
		require.FailNow(t, "request monitor was not called")
	}
	select {
	case got := <-c:
		require.FailNow(t, "request monitor called again", "Message ID %d", got)
	default:
	}
}

// startRequestMonitorServer serves UDP with the request monitor and returns a
// socket connected to the server and a channel closed when the server closes
// the connection of that socket.
func startRequestMonitorServer(t *testing.T, monitor client.RequestMonitorFunc) (net.Conn, <-chan struct{}) {
	t.Helper()
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	closed := make(chan struct{})
	var closeOnce sync.Once
	s := udp.NewServer(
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
	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, closed
}

func requireNoDatagram(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
	n, err := conn.Read(make([]byte, 64))
	var netErr net.Error
	require.ErrorAs(t, err, &netErr, "unexpected datagram of %d bytes", n)
	require.True(t, netErr.Timeout())
}

func TestConnRequestMonitorDropsRequestWithUnknownCriticalOption(t *testing.T) {
	calls := make(monitorCalls, 4)
	conn, _ := startRequestMonitorServer(t, func(_ *client.Conn, req *pool.Message) (bool, error) {
		calls.record(t, req)
		return true, nil
	})
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		mid := uint16(0x1234) + uint16(typ)
		_, err := conn.Write(rawRequestWithUnknownCriticalOption(typ, mid))
		require.NoError(t, err)
		calls.requireOnce(t, mid)
	}
	// The monitor dropped both requests, so not even the CON one gets 4.02.
	requireNoDatagram(t, conn)
}

func TestConnRequestMonitorAcceptsRequestWithUnknownCriticalOption(t *testing.T) {
	calls := make(monitorCalls, 4)
	conn, _ := startRequestMonitorServer(t, func(_ *client.Conn, req *pool.Message) (bool, error) {
		calls.record(t, req)
		return false, nil
	})

	_, err := conn.Write(rawRequestWithUnknownCriticalOption(message.Confirmable, 0x2345))
	require.NoError(t, err)
	calls.requireOnce(t, 0x2345)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	_, err = resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, message.Acknowledgement, resp.Type())
	require.Equal(t, codes.BadOption, resp.Code())
	require.Equal(t, int32(0x2345), resp.MessageID())
	require.Equal(t, message.Token{0xab}, resp.Token())

	// RFC 7252 section 5.4.1: a NON request is rejected silently.
	_, err = conn.Write(rawRequestWithUnknownCriticalOption(message.NonConfirmable, 0x2346))
	require.NoError(t, err)
	calls.requireOnce(t, 0x2346)
	requireNoDatagram(t, conn)
}

func TestConnRequestMonitorErrorForRequestWithUnknownCriticalOptionClosesConnection(t *testing.T) {
	calls := make(monitorCalls, 4)
	errMonitor := errors.New("monitor refuses the request")
	conn, closed := startRequestMonitorServer(t, func(_ *client.Conn, req *pool.Message) (bool, error) {
		calls.record(t, req)
		return false, errMonitor
	})

	_, err := conn.Write(rawRequestWithUnknownCriticalOption(message.Confirmable, 0x3456))
	require.NoError(t, err)
	calls.requireOnce(t, 0x3456)
	select {
	case <-closed:
	case <-time.After(time.Second):
		require.FailNow(t, "the connection was not closed")
	}
	requireNoDatagram(t, conn)
}

func TestConnDropNonConfirmableWithUnknownCriticalOptions(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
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

	s := udp.NewServer(options.WithMux(m))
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

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// NON PUT /store with unknown critical option 99 and payload "atlas-critical-B"
	rawReq, err := hex.DecodeString("53036f1166f302b573746f726510d14a01ff61746c61732d637269746963616c2d42")
	require.NoError(t, err)

	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := conn.Close()
		require.NoError(t, errC)
	}()
	_, err = conn.Write(rawReq)
	require.NoError(t, err)

	// RFC 7252 section 5.4.1: the message is rejected, so the handler must not answer it.
	err = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	require.NoError(t, err)
	buf := make([]byte, 4096)
	_, err = conn.Read(buf)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())

	getResp, err := cc.Get(ctx, "/store")
	require.NoError(t, err)
	require.Equal(t, codes.Content, getResp.Code())
	require.Equal(t, []byte("atlas-critical-A"), bodyToBytes(t, getResp.Body()))
}

func sendRawUDPDatagram(t *testing.T, target string, rawReq []byte) []byte {
	t.Helper()
	conn, err := net.Dial("udp", target)
	require.NoError(t, err)
	defer func() {
		errC := conn.Close()
		require.NoError(t, errC)
	}()

	err = conn.SetDeadline(time.Now().Add(2 * time.Second))
	require.NoError(t, err)

	_, err = conn.Write(rawReq)
	require.NoError(t, err)

	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	return append([]byte(nil), buf[:n]...)
}

func TestConnRequestMonitorCloseConnection(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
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
	s := udp.NewServer(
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
				if errors.Is(err, testEOFError) {
					select {
					case reqMonitorErr <- struct{}{}:
						cancelReqMonitor()
					default:
					}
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

	cc, err := udp.Dial(l.LocalAddr().String(),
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
	l, err := coapNet.NewListenUDP("udp", "")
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
	s := udp.NewServer(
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

	cc, err := udp.Dial(l.LocalAddr().String(),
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

// A peer's own Confirmable or Non-confirmable message carries a Message ID from
// the peer's ID space (RFC 7252 section 4.4). Only an Acknowledgement or Reset
// with the same Message ID may complete an outstanding Confirmable message.
func TestConnConfirmableNotAcknowledgedByPeerRequestWithSameMID(t *testing.T) {
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	cc, err := udp.Dial(peer.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	err = req.SetupPost("/a", []byte{0x01, 0x02}, message.TextPlain, bytes.NewReader([]byte("data")))
	require.NoError(t, err)
	req.SetType(message.Confirmable)

	writeErr := make(chan error, 1)
	go func() {
		writeErr <- cc.WriteMessage(req)
	}()

	buf := make([]byte, 1500)
	err = peer.SetReadDeadline(time.Now().Add(time.Second * 2))
	require.NoError(t, err)
	n, clientAddr, err := peer.ReadFromUDP(buf)
	require.NoError(t, err)
	sent := pool.NewMessage(ctx)
	_, err = sent.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, message.Confirmable, sent.Type())

	encode := func(m message.Message) []byte {
		data := make([]byte, 64)
		l, errE := coder.DefaultCoder.Encode(m, data)
		require.NoError(t, errE)
		return data[:l]
	}
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		// The peer's request happens to reuse the Message ID of the client's CON.
		_, err = peer.WriteToUDP(encode(message.Message{
			Code:      codes.GET,
			Token:     []byte{0x09},
			MessageID: sent.MessageID(),
			Type:      typ,
		}), clientAddr)
		require.NoError(t, err)
	}

	select {
	case err = <-writeErr:
		require.Failf(t, "CON completed by a peer request", "WriteMessage returned %v without an ACK", err)
	case <-time.After(time.Millisecond * 300):
	}

	_, err = peer.WriteToUDP(encode(message.Message{
		Code:      codes.Empty,
		MessageID: sent.MessageID(),
		Type:      message.Acknowledgement,
	}), clientAddr)
	require.NoError(t, err)
	select {
	case err = <-writeErr:
		require.NoError(t, err)
	case <-ctx.Done():
		require.FailNow(t, "WriteMessage did not complete after ACK")
	}
}

func TestConnConfirmableRejectedByReset(t *testing.T) {
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	cc, err := udp.Dial(peer.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	err = req.SetupPost("/a", []byte{0x01, 0x02}, message.TextPlain, bytes.NewReader([]byte("data")))
	require.NoError(t, err)
	req.SetType(message.Confirmable)

	writeErr := make(chan error, 1)
	go func() {
		writeErr <- cc.WriteMessage(req)
	}()

	buf := make([]byte, 1500)
	err = peer.SetReadDeadline(time.Now().Add(time.Second * 2))
	require.NoError(t, err)
	n, clientAddr, err := peer.ReadFromUDP(buf)
	require.NoError(t, err)
	sent := pool.NewMessage(ctx)
	_, err = sent.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, message.Confirmable, sent.Type())

	// The peer rejects the CON with a matching Reset (RFC 7252 section 4.2).
	rst := make([]byte, 64)
	l, err := coder.DefaultCoder.Encode(message.Message{
		Code:      codes.Empty,
		MessageID: sent.MessageID(),
		Type:      message.Reset,
	}, rst)
	require.NoError(t, err)
	_, err = peer.WriteToUDP(rst[:l], clientAddr)
	require.NoError(t, err)

	select {
	case err = <-writeErr:
		require.ErrorIs(t, err, client.ErrMessageReset)
	case <-ctx.Done():
		require.FailNow(t, "WriteMessage did not complete after RST")
	}
}

func TestConnObserveNotificationRejectedByReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	// The server keeps sending CON notifications until WriteMessage fails,
	// like examples/observe/server. The first notification is held back until
	// the peer has read the initial response, so the two can't be reordered.
	notifyErr := make(chan error, 1)
	startNotifying := make(chan struct{})
	router := mux.NewRouter()
	router.HandleFunc("/obs", func(w mux.ResponseWriter, r *mux.Message) {
		if obs, errO := r.Options().Observe(); errO != nil || obs != 0 {
			return
		}
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("0")))
		require.NoError(t, errS)
		w.Message().SetObserve(2)
		cc, token := w.Conn(), bytes.Clone(r.Token())
		go func() {
			select {
			case <-startNotifying:
			case <-ctx.Done():
				return
			}
			for seq := uint32(3); ; seq++ {
				m := cc.AcquireMessage(ctx)
				m.SetCode(codes.Content)
				m.SetType(message.Confirmable)
				m.SetToken(token)
				m.SetObserve(seq)
				m.SetContentFormat(message.TextPlain)
				m.SetBody(bytes.NewReader([]byte("notification")))
				errW := cc.WriteMessage(m)
				cc.ReleaseMessage(m)
				if errW != nil {
					notifyErr <- errW
					return
				}
				time.Sleep(time.Millisecond * 50)
			}
		}()
	})

	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := listener.Close()
		require.NoError(t, errC)
	}()
	server := udp.NewServer(options.WithMux(router))
	defer server.Stop()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.Serve(listener)
	}()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	serverAddr, ok := listener.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	peer, err := net.DialUDP("udp", nil, serverAddr)
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	send := func(m message.Message) {
		t.Helper()
		data := make([]byte, 64)
		l, errE := coder.DefaultCoder.Encode(m, data)
		require.NoError(t, errE)
		_, errW := peer.Write(data[:l])
		require.NoError(t, errW)
	}
	receive := func(deadline time.Duration) (*pool.Message, bool) {
		t.Helper()
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(deadline)))
		buf := make([]byte, 1500)
		n, errR := peer.Read(buf)
		if errR != nil {
			return nil, false
		}
		m := pool.NewMessage(ctx)
		_, errD := m.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, errD)
		return m, true
	}
	token := []byte{0x0b, 0x5e}
	isNotification := func(m *pool.Message) bool {
		return m.Code() == codes.Content && bytes.Equal(m.Token(), token) && m.HasOption(message.Observe)
	}

	send(message.Message{
		Code:      codes.GET,
		Token:     token,
		MessageID: 1234,
		Type:      message.NonConfirmable,
		Options:   message.Options{{ID: message.Observe, Value: nil}, {ID: message.URIPath, Value: []byte("obs")}},
	})
	resp, ok := receive(time.Second * 2)
	require.True(t, ok)
	require.True(t, isNotification(resp))
	close(startNotifying)

	notification, ok := receive(time.Second * 2)
	require.True(t, ok)
	require.True(t, isNotification(notification))
	require.Equal(t, message.Confirmable, notification.Type())

	// The client rejects the notification with Reset: the server MUST remove it
	// from the observers (RFC 7641 section 4.5), so WriteMessage must fail.
	send(message.Message{
		Code:      codes.Empty,
		MessageID: notification.MessageID(),
		Type:      message.Reset,
	})
	select {
	case err = <-notifyErr:
		require.ErrorIs(t, err, client.ErrMessageReset)
	case <-time.After(time.Second * 2):
		require.FailNow(t, "notifications continued after RST")
	}
	for {
		m, ok := receive(time.Millisecond * 500)
		if !ok {
			break
		}
		require.False(t, isNotification(m), "notification %v sent after RST", m)
	}
}

// TestConnUnmatchedResponseIsNotAnswered checks that a response matching no request is
// rejected with Reset when confirmable and ignored otherwise (RFC 7252 section 5.3.2),
// including when the handler leaves the response writer untouched.
// Answering it with the handler's reply let one spoofed datagram start an endless
// CON/ACK loop between two servers. Both a handler that answers with 4.04 and one that
// answers with an Empty message are covered, because an Empty reply to an unmatched NON
// is answered with 4.04 by the default handler and loops just as well.
func TestConnUnmatchedResponseIsNotAnswered(t *testing.T) {
	t.Run("NotFound handler", func(t *testing.T) {
		testConnUnmatchedResponseIsNotAnswered(t, codes.NotFound, true, false)
	})
	t.Run("Empty handler", func(t *testing.T) {
		testConnUnmatchedResponseIsNotAnswered(t, codes.Empty, true, false)
	})
	t.Run("No-op handler", func(t *testing.T) {
		testConnUnmatchedResponseIsNotAnswered(t, codes.Empty, false, false)
	})
	t.Run("Unmatched mux route", func(t *testing.T) {
		testConnUnmatchedResponseIsNotAnswered(t, codes.NotFound, true, true)
	})
}

func testConnUnmatchedResponseIsNotAnswered(t *testing.T, handlerCode codes.Code, modifyResponse, useMux bool) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	var s *server.Server
	var handlerCalls atomic.Int32
	if useMux {
		s = udp.NewServer(options.WithMux(mux.NewRouter()))
	} else {
		s = udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls.Add(1)
			if modifyResponse {
				w.Message().SetCode(handlerCode)
				if handlerCode == codes.NotFound {
					w.Message().SetOptionUint32(message.Observe, 1)
					w.Message().SetBody(bytes.NewReader([]byte("discard")))
				}
			}
		}))
	}
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := conn.Close()
		require.NoError(t, errC)
	}()

	send := func(m message.Message) {
		data := make([]byte, 64)
		n, errE := coder.DefaultCoder.Encode(m, data)
		require.NoError(t, errE)
		_, errW := conn.Write(data[:n])
		require.NoError(t, errW)
	}
	read := func() *pool.Message {
		errD := conn.SetReadDeadline(time.Now().Add(time.Millisecond * 500))
		require.NoError(t, errD)
		buf := make([]byte, 1024)
		n, errR := conn.Read(buf)
		var netErr net.Error
		if errors.As(errR, &netErr) && netErr.Timeout() {
			return nil
		}
		require.NoError(t, errR)
		resp := pool.NewMessage(context.Background())
		_, errU := resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, errU)
		return resp
	}
	exchange := func(m message.Message) *pool.Message {
		send(m)
		return read()
	}

	noResponseCases := []struct {
		name string
		msg  message.Message
	}{
		{
			name: "NON response",
			msg:  message.Message{Code: codes.NotFound, Token: []byte{0x01}, MessageID: 0x1234, Type: message.NonConfirmable},
		},
		{
			name: "ACK response",
			msg:  message.Message{Code: codes.NotFound, Token: []byte{0x01}, MessageID: 0x1235, Type: message.Acknowledgement},
		},
		{
			name: "Reset",
			msg:  message.Message{Code: codes.Empty, MessageID: 0x1236, Type: message.Reset},
		},
	}
	resetCases := []struct {
		name string
		msg  message.Message
	}{
		{
			name: "CON response",
			msg:  message.Message{Code: codes.NotFound, Token: []byte{0x01}, MessageID: 0x1237, Type: message.Confirmable},
		},
		{
			name: "CON Empty ping",
			msg:  message.Message{Code: codes.Empty, MessageID: 0x1239, Type: message.Confirmable},
		},
	}
	sendSentinel := func(mid int32) {
		sentinel := message.Message{Code: codes.GET, Token: []byte{0x02}, MessageID: mid, Type: message.Confirmable}
		send(sentinel)
		resp := read()
		require.NotNil(t, resp, "sentinel request should receive a response")
		require.Equal(t, sentinel.MessageID, resp.MessageID(), "a previous unmatched message received a response")
		require.Equal(t, message.Acknowledgement, resp.Type())
		wantHandlerCode := handlerCode
		if !modifyResponse {
			wantHandlerCode = codes.Empty
		}
		require.Equal(t, wantHandlerCode, resp.Code())
	}
	for i, tc := range noResponseCases {
		t.Run(tc.name, func(_ *testing.T) {
			send(tc.msg)
			sendSentinel(int32(0x1400 + i))
			if !useMux {
				require.Equal(t, int32(i+1), handlerCalls.Load(), "unmatched responses must not invoke the application handler")
			}
		})
	}
	for i, tc := range resetCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := exchange(tc.msg)
			require.NotNil(t, resp)
			require.Equal(t, message.Reset, resp.Type())
			require.Equal(t, codes.Empty, resp.Code())
			require.Equal(t, tc.msg.MessageID, resp.MessageID())
			require.Empty(t, resp.Token())
			if handlerCode == codes.NotFound {
				require.Empty(t, resp.Options())
				body, err := resp.ReadBody()
				require.NoError(t, err)
				require.Empty(t, body)
			}
			sendSentinel(int32(0x1500 + i))
			if !useMux {
				require.Equal(t, int32(len(noResponseCases)+i+1), handlerCalls.Load(), "unmatched responses must not invoke the application handler")
			}
		})
	}

	// requests are still answered by the handler
	resp := exchange(message.Message{Code: codes.GET, Token: []byte{0x03}, MessageID: 0x1238, Type: message.Confirmable})
	require.Equal(t, message.Acknowledgement, resp.Type())
	require.Equal(t, handlerCode, resp.Code())
	require.Equal(t, int32(0x1238), resp.MessageID())
	if !useMux {
		require.Equal(t, int32(len(noResponseCases)+len(resetCases)+1), handlerCalls.Load())
	}
}

func TestConnRequestClassReplyToResponseIsRejected(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() { require.NoError(t, l.Close()) }()
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		w.Message().SetCode(codes.GET)
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	}()

	conn, err := net.Dial("udp", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	msg := message.Message{Code: codes.Content, Token: []byte{1}, MessageID: 0x2345, Type: message.Confirmable}
	data := make([]byte, 64)
	n, err := coder.DefaultCoder.Encode(msg, data)
	require.NoError(t, err)
	_, err = conn.Write(data[:n])
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(500*time.Millisecond)))
	buf := make([]byte, 1024)
	n, err = conn.Read(buf)
	require.NoError(t, err)
	ack := pool.NewMessage(context.Background())
	_, err = ack.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, message.Reset, ack.Type())
	require.Equal(t, codes.Empty, ack.Code())
	require.Equal(t, msg.MessageID, ack.MessageID())
	require.Empty(t, ack.Token())

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = conn.Read(buf)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())
}
