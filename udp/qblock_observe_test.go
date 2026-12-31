package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestGoQBlockObserveLifecycle(t *testing.T) {
	for _, secure := range []bool{false, true} {
		for _, mode := range []options.QBlockwiseMode{options.QBlockwiseAuto, options.QBlockwiseOnly} {
			for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
				t.Run(fmt.Sprintf("secure=%v/mode=%v/type=%v", secure, mode, typ), func(t *testing.T) {
					testQObserveLifecycle(t, secure, mode, typ)
				})
			}
		}
	}
}

func TestQBlockLibcoapObserveGoClient(t *testing.T) {
	t.Parallel()
	if qLibcoapMode(t) != qLibcoapEnabled {
		// The Q-disabled job exercises fallback, not Q notification payloads.
		return
	}
	binary := qLibcoapBinary(t, "coap-server")
	for _, secure := range []bool{false, true} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			t.Run(fmt.Sprintf("secure=%v/type=%v", secure, typ), func(t *testing.T) {
				t.Parallel()
				acquireQInterop(t)
				// With a server of its own, no case waits for the observation of
				// another one, and the log of a failure shows only its messages.
				addr := startQLibcoapServer(t, binary, true, blockwise.SZX128)
				testQLibcoapObserveGoClient(t, qSecureAddr(t, addr, secure), secure, typ)
			})
		}
	}
}

func testQLibcoapObserveGoClient(t *testing.T, addr string, secure bool, typ message.Type) {
	// Each step has the time of one transfer, as qDo allows it. libcoap answers a
	// NON request with the message ID of the request, which may be one it used
	// for a notification before: the payload is then a duplicate (RFC 7252
	// Section 4.5), and its recovery can take most of that time.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deadline := time.AfterFunc(qTransferTimeout, cancel)
	defer deadline.Stop()
	put := func(cc *client.Conn, body []byte) {
		t.Helper()
		deadline.Stop()
		response := qDo(t, cc, codes.PUT, "/example_data", body, typ)
		require.Contains(t, []codes.Code{codes.Created, codes.Changed}, response.Code())
		deadline.Reset(qTransferTimeout)
	}
	counts := new(qWireCounts)
	cc := qDial(t, addr, secure, blockwise.SZX128, options.QBlockwiseOnly, counts)
	original := bytes.Repeat([]byte{1, 2, 3}, 901)
	updated := bytes.Repeat([]byte{4, 5, 6}, 1001)
	put(cc, original)
	events := make(chan []byte, 8)
	req, err := cc.NewObserveRequest(ctx, "/example_data")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(typ)
	observation, err := cc.DoObserve(req, func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Error(readErr)
			return
		}
		events <- body
	})
	require.NoError(t, err)
	next := func(want []byte) {
		t.Helper()
		select {
		case got := <-events:
			require.Equal(t, want, got)
		case <-ctx.Done():
			t.Fatal("no notification in time")
		}
	}
	next(original)
	before := counts.q2.Load()
	put(cc, updated)
	next(updated)
	require.Greater(t, counts.q2.Load(), before)
	deadline.Reset(qTransferTimeout)
	require.NoError(t, observation.Cancel(ctx))
}

func TestQBlockLibcoapObserveGoServer(t *testing.T) {
	t.Parallel()
	if qLibcoapMode(t) != qLibcoapEnabled {
		return
	}
	binary := qLibcoapBinary(t, "coap-client")
	for _, secure := range []bool{false, true} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			t.Run(fmt.Sprintf("secure=%v/type=%v", secure, typ), func(t *testing.T) {
				t.Parallel()
				acquireQInterop(t)
				testQLibcoapObserveGoServer(t, binary, secure, typ)
			})
		}
	}
}

func testQLibcoapObserveGoServer(t *testing.T, binary string, secure bool, typ message.Type) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	original := bytes.Repeat([]byte("initial-observe\n"), 101)
	updated := bytes.Repeat([]byte("updated-observe\n"), 111)
	var registrations, cancellations atomic.Int32
	counts := new(qWireCounts)
	writes := make(chan error, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(original)))
		observe, err := r.Observe()
		if err != nil {
			t.Error("continuation reexecuted the observation handler")
			return
		}
		if observe == 1 {
			cancellations.Add(1)
			return
		}
		registrations.Add(1)
		w.Message().SetObserve(10)
		cc, token := w.Conn(), bytes.Clone(r.Token())
		go func() {
			select {
			case <-ctx.Done():
				writes <- ctx.Err()
				return
			case <-time.After(200 * time.Millisecond):
			}
			notification := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(notification)
			notification.SetCode(codes.Content)
			notification.SetToken(token)
			notification.SetType(typ)
			notification.SetObserve(11)
			notification.SetBody(bytes.NewReader(updated))
			notification.SetContentFormat(message.AppOctets)
			writes <- cc.WriteMessage(notification)
		}()
	})))
	uri := startQObserveEndpoint(t, secure, router, counts.monitor)
	args := []string{"-L", "7", "-b", "128", "-s", "2", "-B", "8", "-v", "0", "-o", "-"}
	if typ == message.NonConfirmable {
		args = append(args, "-N")
	}
	if secure {
		args = append(args, "-u", "qblock-test", "-k", qLibcoapPSK)
	}
	args = append(args, uri+"/observe")
	output, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), string(original))
	require.Contains(t, string(output), string(updated))
	select {
	case err := <-writes:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, int32(1), registrations.Load())
	require.Equal(t, int32(1), cancellations.Load())
	require.Positive(t, counts.q2.Load(), "native Observe registration must actually use Q")
	require.Zero(t, counts.legacy.Load())
}

// requireServed checks the result of Serve. A test that ends quickly may stop
// the server before Serve starts, and Serve then reports the server closed.
func requireServed(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, coapNet.ErrServerClosed) {
		return
	}
	require.NoError(t, err)
}

func startQObserveEndpoint(t *testing.T, secure bool, router *mux.Router, monitor func(*client.Conn, *pool.Message) (bool, error)) string {
	t.Helper()
	done := make(chan error, 1)
	if secure {
		listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(
			piondtls.WithPSK(qLibcoapPSKCallback), piondtls.WithPSKIdentityHint([]byte("qblock-test")),
			piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_GCM_SHA256)))
		require.NoError(t, err)
		server := dtls.NewServer(options.WithMux(router), options.WithQBlockwise(options.QBlockwiseAuto),
			options.WithBlockwise(true, blockwise.SZX128, time.Second), options.WithRequestMonitor(monitor))
		go func() { done <- server.Serve(listener) }()
		t.Cleanup(func() { server.Stop(); require.NoError(t, listener.Close()); requireServed(t, <-done) })
		return "coaps://" + listener.Addr().String()
	}
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	server := udp.NewServer(options.WithMux(router), options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX128, time.Second),
		options.WithRequestMonitor(monitor))
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); require.NoError(t, listener.Close()); requireServed(t, <-done) })
	return "coap://" + listener.LocalAddr().String()
}

func testQObserveLifecycle(t *testing.T, secure bool, mode options.QBlockwiseMode, typ message.Type) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	payload := bytes.Repeat([]byte{1, 2, 3, 4}, 769)
	notify := make(chan func(uint32, []byte) error, 1)
	var registrations, cancellations atomic.Int32
	state := qObserveLifecycleMonitor{partial: make(chan struct{}, 1)}
	state.observationToken.Store("")
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		observe, err := r.Observe()
		if err != nil {
			t.Errorf("recovery reexecuted application: code=%v token=%x options=%v", r.Code(), r.Token(), r.Options())
			return
		}
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(payload)))
		if observe == 1 {
			cancellations.Add(1)
			return
		}
		registrations.Add(1)
		w.Message().SetObserve(10)
		token := bytes.Clone(r.Token())
		cc := w.Conn()
		notify <- func(sequence uint32, body []byte) error {
			response := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetType(typ)
			response.SetObserve(sequence)
			response.SetContentFormat(message.AppOctets)
			response.SetBody(bytes.NewReader(body))
			return cc.WriteMessage(response)
		}
	})))
	uri := startQObserveEndpoint(t, secure, router, state.request)
	addr := strings.TrimPrefix(strings.TrimPrefix(uri, "coaps://"), "coap://")
	clientMonitor := options.WithRequestMonitor(state.response)
	cc := qDialWithOptions(t, addr, secure, options.WithQBlockwise(mode),
		options.WithBlockwise(true, blockwise.SZX128, time.Second), clientMonitor)
	defer func() { require.NoError(t, cc.Close()) }()
	type event struct {
		sequence uint32
		body     []byte
	}
	events := make(chan event, 8)
	req, err := cc.NewObserveRequest(ctx, "/observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(typ)
	state.observationToken.Store(string(req.Token()))
	observation, err := cc.DoObserve(req, func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Error(readErr)
		}
		sequence, _ := response.Observe()
		events <- event{sequence, body}
	})
	require.NoError(t, err)
	readEvent := func(sequence uint32, want []byte) {
		t.Helper()
		select {
		case got := <-events:
			require.Equal(t, sequence, got.sequence)
			require.Equal(t, want, got.body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	readEvent(10, payload)
	write := <-notify
	updated := bytes.Repeat([]byte{5, 6, 7}, 1101)
	require.NoError(t, write(11, updated))
	readEvent(11, updated)
	require.True(t, state.dropped.Load())
	if typ == message.NonConfirmable {
		require.Positive(t, state.recoveries.Load())
		require.Positive(t, state.recoveryResponses.Load())
		require.Zero(t, state.recoveryTokenCollision.Load(),
			"missing-block recovery must not reuse the Observe registration token")
		require.NoError(t, write(12, bytes.Repeat([]byte{9}, 1<<20)))
		select {
		case <-state.partial:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		replacement := bytes.Repeat([]byte{7, 8, 9}, 1201)
		require.NoError(t, write(13, replacement))
		readEvent(13, replacement)
		require.NoError(t, write(14, bytes.Repeat([]byte{8}, 1<<20)))
		select {
		case <-state.partial:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	state.canceling.Store(true)
	require.NoError(t, observation.Cancel(ctx))
	require.True(t, observation.Canceled())
	require.Equal(t, int32(1), registrations.Load())
	require.Equal(t, int32(1), cancellations.Load())
	require.Positive(t, state.qPayloads.Load())
	require.Zero(t, state.invalidObserve.Load())
}

func TestQBlockFETCHObserveLifecycle(t *testing.T) {
	for _, initialSize := range []int{32, 2103} {
		t.Run(fmt.Sprintf("initial-response-size=%d", initialSize), func(t *testing.T) {
			testQBlockFETCHObserveLifecycle(t, initialSize)
		})
	}
}

func testQBlockFETCHObserveLifecycle(t *testing.T, initialSize int) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requestBody := bytes.Repeat([]byte{1, 2, 3}, 901)
	initialBody := bytes.Repeat([]byte{4}, initialSize)
	updatedBody := bytes.Repeat([]byte{7, 8, 9}, 801)
	var registrations, cancellations atomic.Int32
	notifications := make(chan func() error, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		observe, err := r.Observe()
		if err != nil {
			t.Errorf("cannot read Observe: %v", err)
			return
		}
		switch {
		case r.Code() == codes.FETCH && observe == 0:
			body, readErr := r.ReadBody()
			if readErr != nil {
				t.Errorf("cannot read FETCH body: %v", readErr)
				return
			}
			if !bytes.Equal(body, requestBody) {
				t.Errorf("FETCH body mismatch: got %d bytes, want %d", len(body), len(requestBody))
				return
			}
			registrations.Add(1)
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(initialBody)))
			w.Message().SetObserve(10)
			token := bytes.Clone(r.Token())
			serverConn := w.Conn()
			notifications <- func() error {
				response := serverConn.AcquireMessage(ctx)
				defer serverConn.ReleaseMessage(response)
				response.SetCode(codes.Content)
				response.SetToken(token)
				response.SetObserve(11)
				response.SetContentFormat(message.AppOctets)
				response.SetBody(bytes.NewReader(updatedBody))
				return serverConn.WriteMessage(response)
			}
		case observe == 1:
			cancellations.Add(1)
			// The deregistration is sent with Q-Block1 in several payloads,
			// each with a token of its own: the handler must see the token
			// of the observation.
			if !bytes.Equal(r.Token(), []byte("fetchobs")) {
				t.Errorf("deregistration token: got %q, want %q", r.Token(), "fetchobs")
			}
			body, readErr := r.ReadBody()
			if readErr != nil || !bytes.Equal(body, requestBody) {
				t.Errorf("deregistration body: got %d bytes (%v), want %d", len(body), readErr, len(requestBody))
			}
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(nil)))
		default:
			t.Errorf("unexpected request method/Observe: %v/%v", r.Code(), observe)
		}
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	addr := strings.TrimPrefix(uri, "coap://")
	cc := qDialWithOptions(t, addr, false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(requestBody))
	type event struct {
		sequence uint32
		body     []byte
	}
	events := make(chan event, 4)
	observation, err := cc.DoObserve(req, func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("cannot read Observe body: %v", readErr)
			return
		}
		sequence, _ := response.Observe()
		events <- event{sequence: sequence, body: body}
	})
	require.NoError(t, err)
	assertEvent := func(sequence uint32, expected []byte) {
		t.Helper()
		select {
		case got := <-events:
			require.Equal(t, sequence, got.sequence)
			require.Equal(t, expected, got.body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	assertEvent(10, initialBody)
	select {
	case notify := <-notifications:
		require.NoError(t, notify())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assertEvent(11, updatedBody)
	require.NoError(t, observation.Cancel(ctx))
	require.Equal(t, int32(1), registrations.Load())
	require.Equal(t, int32(1), cancellations.Load())
}

// The first response of a Q-Block FETCH Observe is delivered to the callback
// in the DoObserve caller; a callback that hijacks it keeps it.
func TestQBlockFETCHObserveCallbackHijacksInitialResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	requestBody := bytes.Repeat([]byte{1, 2, 3}, 901)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		if observe, err := r.Observe(); err != nil || r.Code() != codes.FETCH || observe != 0 {
			return
		}
		if err := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("initial"))); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		w.Message().SetObserve(10)
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	cc := qDialWithOptions(t, strings.TrimPrefix(uri, "coap://"), false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(requestBody))
	var hijacked *pool.Message
	_, err := cc.DoObserve(req, func(response *pool.Message) {
		response.Hijack()
		hijacked = response
	})
	require.NoError(t, err)
	require.NotNil(t, hijacked)
	require.Equal(t, codes.Content, hijacked.Code(), "a hijacked response must not be released")
	body, err := hijacked.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("initial"), body)
	cc.ReleaseMessage(hijacked)
}

type qObserveLifecycleMonitor struct {
	recoveries, qPayloads, invalidObserve atomic.Int32
	recoveryResponses                     atomic.Int32
	recoveryTokenCollision                atomic.Int32
	dropped, canceling                    atomic.Bool
	observationToken                      atomic.Value
	recoveryTokens                        sync.Map
	partial                               chan struct{}
}

func (s *qObserveLifecycleMonitor) request(_ *client.Conn, req *pool.Message) (bool, error) {
	if req.HasOption(message.QBlock2) && isQBlock2MissingRequest(req.Options()) {
		s.recoveries.Add(1)
		if req.HasOption(message.Observe) {
			s.invalidObserve.Add(1)
		}
		originalToken, _ := s.observationToken.Load().(string)
		if string(req.Token()) == originalToken {
			s.recoveryTokenCollision.Add(1)
		}
		s.recoveryTokens.Store(string(req.Token()), struct{}{})
	}
	return false, nil
}

func isQBlock2MissingRequest(options message.Options) bool {
	values := make([][]byte, 0)
	for _, option := range options {
		if option.ID == message.QBlock2 {
			values = append(values, option.Value)
		}
	}
	if len(values) == 0 {
		return false
	}
	for _, encoded := range values {
		value, _, err := message.DecodeUint32(encoded)
		if err != nil {
			return false
		}
		_, _, more, err := blockwise.DecodeQBlockOption(value)
		if err != nil || more {
			return false
		}
	}
	return true
}

func (s *qObserveLifecycleMonitor) response(_ *client.Conn, response *pool.Message) (bool, error) {
	if !response.HasOption(message.QBlock2) {
		return false, nil
	}
	value, optionErr := response.GetOptionUint32(message.QBlock2)
	if optionErr != nil {
		return false, optionErr
	}
	s.qPayloads.Add(1)
	if _, recovery := s.recoveryTokens.Load(string(response.Token())); recovery {
		s.recoveryResponses.Add(1)
		if response.HasOption(message.Observe) {
			s.invalidObserve.Add(1)
		}
	}
	originalToken, _ := s.observationToken.Load().(string)
	if !s.canceling.Load() && string(response.Token()) == originalToken && !response.HasOption(message.Observe) {
		s.invalidObserve.Add(1)
	}
	_, num, _, decodeErr := blockwise.DecodeQBlockOption(value)
	if seq, err := response.Observe(); decodeErr == nil && err == nil && seq == 11 && num == 3 && s.dropped.CompareAndSwap(false, true) {
		return true, nil
	}
	if seq, err := response.Observe(); err == nil && (seq == 12 || seq == 14) {
		if num != 0 {
			return true, nil
		}
		select {
		case s.partial <- struct{}{}:
		default:
		}
	}
	return false, nil
}

// Q-Block Observe callbacks run outside the reader loop: the first response of
// a Q-Block FETCH Observe in the DoObserve caller and later notifications in
// the observation goroutine. OnClose callbacks must run only after such a
// callback returns.
func TestQBlockObserveCallbackReturnsBeforeOnClose(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sequence uint32
	}{
		{name: "initial-response", sequence: 10},
		{name: "notification", sequence: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testQBlockObserveCallbackReturnsBeforeOnClose(t, tc.sequence)
		})
	}
}

func testQBlockObserveCallbackReturnsBeforeOnClose(t *testing.T, blockedSequence uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requestBody := bytes.Repeat([]byte{1, 2, 3}, 901)
	updatedBody := bytes.Repeat([]byte{7, 8, 9}, 801)
	notifications := make(chan func() error, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		if observe, err := r.Observe(); err != nil || r.Code() != codes.FETCH || observe != 0 {
			return
		}
		if err := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("initial"))); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		w.Message().SetObserve(10)
		token := bytes.Clone(r.Token())
		serverConn := w.Conn()
		notifications <- func() error {
			response := serverConn.AcquireMessage(ctx)
			defer serverConn.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetObserve(11)
			response.SetContentFormat(message.AppOctets)
			response.SetBody(bytes.NewReader(updatedBody))
			return serverConn.WriteMessage(response)
		}
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	cc := qDialWithOptions(t, strings.TrimPrefix(uri, "coap://"), false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	callbackDone := make(chan struct{})
	onClose := make(chan struct{})
	cc.AddOnClose(func() {
		select {
		case <-callbackDone:
		default:
			t.Error("OnClose ran before the Observe callback returned")
		}
		close(onClose)
	})

	req := cc.AcquireMessage(ctx)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(requestBody))
	blocked := make(chan struct{})
	releaseCallback := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCallback) }) }
	defer release()
	initial := make(chan struct{})
	observed := make(chan error, 1)
	go func() {
		defer cc.ReleaseMessage(req)
		_, err := cc.DoObserve(req, func(response *pool.Message) {
			sequence, _ := response.Observe()
			switch sequence {
			case blockedSequence:
				close(blocked)
				<-releaseCallback
				close(callbackDone)
			case 10:
				close(initial)
			}
		})
		observed <- err
	}()
	if blockedSequence != 10 {
		select {
		case <-initial:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.NoError(t, <-observed)
		select {
		case notify := <-notifications:
			require.NoError(t, notify())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, cc.Close())
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the Observe callback returned")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-onClose:
	case <-ctx.Done():
		t.Fatal("OnClose was not called after the Observe callback returned")
	}
	if blockedSequence == 10 {
		// The connection closed while DoObserve was delivering the response,
		// so it may report either outcome.
		if err := <-observed; err != nil {
			t.Logf("DoObserve: %v", err)
		}
	}
}

// TestQBlockObserveCancelRepeatsCallerRequestTag checks that Cancel repeats the
// registration as the caller made it: with the caller's Request-Tag, and
// without the Request-Tag the transport generated for the registration.
// The deregistration is a request of its own: in QBlockwiseOnly mode Do asks
// for a Q-Block2 response to it, as to any GET, with a Request-Tag of its own
// unless the request has one.
func TestQBlockObserveCancelRepeatsCallerRequestTag(t *testing.T) {
	for _, requestTag := range [][]byte{nil, []byte("user-tag")} {
		t.Run(fmt.Sprintf("request-tag=%q", requestTag), func(t *testing.T) {
			testQBlockObserveCancelRepeatsCallerRequestTag(t, requestTag)
		})
	}
}

func testQBlockObserveCancelRepeatsCallerRequestTag(t *testing.T, requestTag []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		observe, err := r.Observe()
		if err != nil {
			t.Errorf("cannot read Observe: %v", err)
			return
		}
		if err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		if observe == 0 {
			w.Message().SetObserve(2)
		}
	})))
	// The monitor sees each request as it came in, before the server handles
	// the Q-Block options.
	requests := make(chan message.Options, 2)
	uri := startQObserveEndpoint(t, false, router, func(_ *client.Conn, req *pool.Message) (bool, error) {
		if !req.HasOption(message.Observe) {
			return false, nil
		}
		opts, err := req.Options().Clone()
		if err != nil {
			return false, err
		}
		select {
		case requests <- opts:
		default:
			t.Errorf("unexpected request: %v", opts)
		}
		return false, nil
	})
	addr := strings.TrimPrefix(uri, "coap://")
	cc := qDialWithOptions(t, addr, false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req, err := cc.NewObserveRequest(ctx, "/observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	if requestTag != nil {
		require.NoError(t, req.SetRequestTag(requestTag))
	}
	observation, err := cc.DoObserve(req, func(*pool.Message) {
		// no-op
	})
	require.NoError(t, err)
	receive := func() message.Options {
		t.Helper()
		select {
		case got := <-requests:
			return got
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	registration := receive()
	require.True(t, registration.HasOption(message.QBlock2))
	registrationTag, err := registration.GetBytes(message.RequestTag)
	require.NoError(t, err)
	if requestTag != nil {
		require.Equal(t, requestTag, registrationTag)
	}

	require.NoError(t, observation.Cancel(ctx))
	deregistration := receive()
	observe, err := deregistration.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
	deregistrationTag, err := deregistration.GetBytes(message.RequestTag)
	require.NoError(t, err)
	if requestTag == nil {
		require.NotEqual(t, registrationTag, deregistrationTag)
		return
	}
	require.Equal(t, requestTag, deregistrationTag)
}

// unreadableBody has a size but fails the test when read.
type unreadableBody struct {
	t      *testing.T
	size   int64
	offset int64
}

func (b *unreadableBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

func (b *unreadableBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		b.offset = offset
	case io.SeekCurrent:
		b.offset += offset
	case io.SeekEnd:
		b.offset = b.size + offset
	}
	return b.offset, nil
}

// TestQBlockFETCHObserveRejectsOversizedBodyWithoutReadingIt checks that a
// FETCH Observe body Q-Block1 would not send is rejected before Cancel's copy
// of the registration reads it.
func TestQBlockFETCHObserveRejectsOversizedBodyWithoutReadingIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	uri := startQObserveEndpoint(t, false, mux.NewRouter(), func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	addr := strings.TrimPrefix(uri, "coap://")
	cc := qDialWithOptions(t, addr, false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req, err := cc.NewObserveRequest(ctx, "/fetch-observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(&unreadableBody{t: t, size: 16<<20 + 1})
	_, err = cc.DoObserve(req, func(*pool.Message) {
		// no-op
	})
	require.ErrorIs(t, err, blockwise.ErrQBlockTooLarge)
}

// TestQBlockFETCHObserveRecoveryOmitsPayload checks that a request for
// further blocks of a FETCH notification carries no payload (RFC 9177 section
// 10.3.3), and that the notification is still completed.
func TestQBlockFETCHObserveRecoveryOmitsPayload(t *testing.T) {
	// Recovery waits for the Q-Block timers: about 12 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	requestBody := []byte(`{"filter":"temperature"}`)
	updatedBody := bytes.Repeat([]byte{7, 8, 9}, 801)
	notifications := make(chan func() error, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		observe, err := r.Observe()
		if err != nil || observe != 0 {
			if err = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(nil)); err != nil {
				t.Errorf("cannot set response: %v", err)
			}
			return
		}
		if err = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{4})); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		w.Message().SetObserve(10)
		token := bytes.Clone(r.Token())
		serverConn := w.Conn()
		notifications <- func() error {
			response := serverConn.AcquireMessage(ctx)
			defer serverConn.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetObserve(11)
			response.SetContentFormat(message.AppOctets)
			response.SetBody(bytes.NewReader(updatedBody))
			return serverConn.WriteMessage(response)
		}
	})))
	// The server monitor reports the payload of each request for further
	// blocks of the notification: for missing blocks, and for the next set of
	// blocks of a body longer than one burst.
	recoveries := make(chan []byte, 8)
	var requested atomic.Bool
	uri := startQObserveEndpoint(t, false, router, func(_ *client.Conn, req *pool.Message) (bool, error) {
		if req.Code() != codes.FETCH || !req.HasOption(message.QBlock2) || req.HasOption(message.Observe) {
			return false, nil
		}
		requested.Store(true)
		body, err := req.ReadBody()
		if err != nil {
			return false, err
		}
		select {
		case recoveries <- bytes.Clone(body):
		default:
		}
		return false, nil
	})
	// The client drops every copy of one block of the notification until it
	// asks the server for further blocks, so it cannot complete the body
	// without such a request.
	var dropped atomic.Bool
	addr := strings.TrimPrefix(uri, "coap://")
	cc := qDialWithOptions(t, addr, false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second),
		options.WithRequestMonitor(func(_ *client.Conn, response *pool.Message) (bool, error) {
			seq, _ := response.Observe()
			if !response.HasOption(message.Observe) || seq != 11 || !response.HasOption(message.QBlock2) {
				return false, nil
			}
			value, err := response.GetOptionUint32(message.QBlock2)
			if err != nil {
				return false, err
			}
			_, num, _, err := blockwise.DecodeQBlockOption(value)
			if err != nil || num != 3 || requested.Load() {
				return false, err
			}
			dropped.Store(true)
			return true, nil
		}))
	defer func() { require.NoError(t, cc.Close()) }()

	req, err := cc.NewObserveRequest(ctx, "/fetch-observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader(requestBody))
	bodies := make(chan []byte, 4)
	observation, err := cc.DoObserve(req, func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("cannot read Observe body: %v", readErr)
			return
		}
		bodies <- bytes.Clone(body)
	})
	require.NoError(t, err)
	receive := func() []byte {
		t.Helper()
		select {
		case body := <-bodies:
			return body
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	require.Equal(t, []byte{4}, receive())
	select {
	case notify := <-notifications:
		require.NoError(t, notify())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, updatedBody, receive())
	require.True(t, dropped.Load())
	select {
	case body := <-recoveries:
		require.Empty(t, body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The server may still send blocks of the notification on the token of
	// the observation: they are not the response to the deregistration.
	require.NoError(t, observation.Cancel(ctx))
}

// TestQBlockFETCHObserveLostFirstPayloadKeepsObservationToken checks that a
// registration or deregistration sent in several CON Q-Block1 payloads
// reaches the handler with the token of the observation, and that Cancel
// succeeds, when the first payload is lost: the server takes the token of the
// payload with NUM 0. TestQBlock1RetransmittedFirstPayloadKeepsObservationToken
// covers a first payload the client sends again on a report of missing
// payloads.
func TestQBlockFETCHObserveLostFirstPayloadKeepsObservationToken(t *testing.T) {
	for _, tt := range []struct {
		name    string
		observe uint32
	}{
		{name: "registration", observe: 0},
		{name: "deregistration", observe: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testQBlockFETCHObserveLostFirstPayload(t, tt.observe)
		})
	}
}

func testQBlockFETCHObserveLostFirstPayload(t *testing.T, dropObserve uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	requestBody := bytes.Repeat([]byte{1, 2, 3}, 901)
	tokens := make(chan []byte, 4)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		observe, err := r.Observe()
		if err != nil {
			t.Errorf("cannot read Observe: %v", err)
			return
		}
		select {
		case tokens <- bytes.Clone(r.Token()):
		default:
		}
		if err = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{4})); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		if observe == 0 {
			w.Message().SetObserve(10)
		}
	})))
	// The server drops the first copy of the payload with NUM 0.
	var dropped atomic.Bool
	uri := startQObserveEndpoint(t, false, router, func(_ *client.Conn, req *pool.Message) (bool, error) {
		if !req.HasOption(message.Observe) || !req.HasOption(message.QBlock1) {
			return false, nil
		}
		if observe, _ := req.Observe(); observe != dropObserve {
			return false, nil
		}
		value, err := req.GetOptionUint32(message.QBlock1)
		if err != nil {
			return false, err
		}
		_, num, _, err := blockwise.DecodeQBlockOption(value)
		if err != nil || num != 0 {
			return false, err
		}
		return dropped.CompareAndSwap(false, true), nil
	})
	addr := strings.TrimPrefix(uri, "coap://")
	cc := qDialWithOptions(t, addr, false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(requestBody))
	observation, err := cc.DoObserve(req, func(*pool.Message) {
		// no-op
	})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
	require.True(t, dropped.Load())
	for _, want := range []string{"registration", "deregistration"} {
		select {
		case token := <-tokens:
			require.Equal(t, []byte("fetchobs"), token, want)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// TestQBlockFETCHObserveCancelAcceptsPiggybackedResponseWithObserve covers a
// server that keeps the Observe option in its piggybacked Q-Block2 response
// to a deregistration, against RFC 7641 section 4.1: the response answers
// the deregistration, so Cancel succeeds.
func TestQBlockFETCHObserveCancelAcceptsPiggybackedResponseWithObserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch-observe", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		// Sent in several Q-Block2 payloads.
		if err := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{4}, 3000))); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		// Also in the response to the deregistration.
		w.Message().SetObserve(10)
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	cc := qDialWithOptions(t, strings.TrimPrefix(uri, "coap://"), false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader([]byte(`{"filter":"temperature"}`)))
	observation, err := cc.DoObserve(req, func(*pool.Message) {
		// no-op
	})
	require.NoError(t, err)
	require.NoError(t, observation.Cancel(ctx))
}

// TestQBlockNONFetchBodyCompletes checks that a NON FETCH whose body is sent
// in several Q-Block1 payloads completes, with and without Observe. Each
// payload carries Q-Block2, so a payload counted as a request for Q-Block2
// blocks waited for the probing rate, and the server reported the next
// payloads missing before the client sent them.
func TestQBlockNONFetchBodyCompletes(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%v", observe), func(t *testing.T) {
			testQBlockNONFetchBodyCompletes(t, observe)
		})
	}
}

func testQBlockNONFetchBodyCompletes(t *testing.T, observe bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	requestBody := bytes.Repeat([]byte{1, 2, 3}, 901)
	bodies := make(chan []byte, 1)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/fetch", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		body, err := r.ReadBody()
		if err != nil {
			t.Errorf("cannot read FETCH body: %v", err)
			return
		}
		select {
		case bodies <- body:
		default:
		}
		if err = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte{4})); err != nil {
			t.Errorf("cannot set response: %v", err)
			return
		}
		if observe {
			w.Message().SetObserve(10)
		}
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	cc := qDialWithOptions(t, strings.TrimPrefix(uri, "coap://"), false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.NonConfirmable)
	req.SetToken([]byte("fetchnon"))
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(requestBody))
	if observe {
		req.SetObserve(0)
		observation, err := cc.DoObserve(req, func(*pool.Message) {
			// no-op
		})
		require.NoError(t, err)
		defer func() { _ = observation.Cancel(ctx) }()
	} else {
		resp, err := cc.Do(req)
		require.NoError(t, err)
		defer cc.ReleaseMessage(resp)
		require.Equal(t, codes.Content, resp.Code())
	}
	select {
	case body := <-bodies:
		require.Equal(t, requestBody, body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestQBlockNONResponseWithCode408Completes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	responseBody := bytes.Repeat([]byte{1, 2, 3}, 301)
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/relay", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if err := w.SetResponse(codes.RequestEntityIncomplete, message.AppOctets, bytes.NewReader(responseBody)); err != nil {
			t.Errorf("cannot set response: %v", err)
		}
	})))
	uri := startQObserveEndpoint(t, false, router, func(*client.Conn, *pool.Message) (bool, error) {
		return false, nil
	})
	cc := qDialWithOptions(t, strings.TrimPrefix(uri, "coap://"), false, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	defer func() { require.NoError(t, cc.Close()) }()

	req, err := cc.NewGetRequest(ctx, "/relay")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(message.NonConfirmable)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.RequestEntityIncomplete, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, responseBody, body)
}
