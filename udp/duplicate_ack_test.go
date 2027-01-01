package udp_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// requestCounter counts the Confirmable requests of a client by message ID, so
// that a retransmission is not counted.
type requestCounter struct {
	mutex    sync.Mutex
	requests map[int32]struct{}
}

// add counts datagram and reports whether it is a new request.
func (c *requestCounter) add(datagram []byte) bool {
	msg := message.Message{Options: make(message.Options, 0, 32)}
	if _, err := coder.DefaultCoder.Decode(datagram, &msg); err != nil || msg.Type != message.Confirmable {
		return false
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, ok := c.requests[msg.MessageID]; ok {
		return false
	}
	if c.requests == nil {
		c.requests = make(map[int32]struct{})
	}
	c.requests[msg.MessageID] = struct{}{}
	return true
}

func (c *requestCounter) count() int {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return len(c.requests)
}

// duplicateACKs makes relay repeat every ACK of the server: at once, and again
// when the client sends its next request.
func duplicateACKs(relay *continuationRelay) *requestCounter {
	requests := &requestCounter{}
	var last []byte
	// inspect is called with the mutex of the relay held.
	relay.setInspect(func(fromClient bool, datagram []byte) {
		if fromClient {
			if !requests.add(datagram) {
				return
			}
		} else {
			last = bytes.Clone(datagram)
		}
		if last != nil {
			_, _ = relay.conn.WriteTo(last, relay.client)
		}
	})
	return requests
}

// lossyRelay forwards datagrams between a client and server, and loses,
// duplicates and, as each takes another time, reorders them as seed says.
func lossyRelay(t *testing.T, server string, seed uint64) (string, *requestCounter) {
	t.Helper()
	front, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	back, err := net.Dial("udp4", server)
	require.NoError(t, err)
	requests := &requestCounter{}
	var clientAddr atomic.Value
	var wg sync.WaitGroup
	forward := func(stream uint64, read func([]byte) (int, error), write func([]byte)) {
		defer wg.Done()
		random := rand.New(rand.NewPCG(seed, stream))
		buf := make([]byte, 2048)
		for {
			n, errR := read(buf)
			if errR != nil {
				return
			}
			datagram := bytes.Clone(buf[:n])
			copies := 1
			switch p := random.IntN(100); {
			case p < 15:
				copies = 0
			case p < 45:
				copies = 2
			}
			for range copies {
				time.AfterFunc(time.Duration(random.IntN(8000))*time.Microsecond, func() { write(datagram) })
			}
		}
	}
	wg.Add(2)
	go forward(1, func(buf []byte) (int, error) {
		n, addr, errR := front.ReadFrom(buf)
		if errR == nil {
			clientAddr.Store(addr)
			requests.add(buf[:n])
		}
		return n, errR
	}, func(datagram []byte) { _, _ = back.Write(datagram) })
	go forward(2, back.Read, func(datagram []byte) {
		if addr, ok := clientAddr.Load().(net.Addr); ok {
			_, _ = front.WriteTo(datagram, addr)
		}
	})
	t.Cleanup(func() {
		_ = front.Close()
		_ = back.Close()
		wg.Wait()
	})
	return front.LocalAddr().String(), requests
}

type duplicateACKCase struct {
	name          string
	oscore, outer bool
	nStart        uint32
}

func duplicateACKCases() []duplicateACKCase {
	cases := make([]duplicateACKCase, 0, 6)
	for _, nStart := range []uint32{1, 2} {
		cases = append(cases,
			duplicateACKCase{name: fmt.Sprintf("plain, NSTART %d", nStart), nStart: nStart},
			duplicateACKCase{name: fmt.Sprintf("OSCORE, NSTART %d", nStart), nStart: nStart, oscore: true},
			duplicateACKCase{name: fmt.Sprintf("OSCORE Outer Block-wise, NSTART %d", nStart), nStart: nStart, oscore: true, outer: true},
		)
	}
	return cases
}

// When every ACK arrives three times, each block of an upload and of the
// response is still sent, or requested, once, the handler runs once, and Post
// returns its response, also with OSCORE inside or outside of the blocks. So
// it is for a registration with a response in blocks, except with OSCORE Outer
// Block-wise, which does not support that.
func TestDuplicateACKsSendEachBlockOnce(t *testing.T) {
	for _, tt := range duplicateACKCases() {
		t.Run(tt.name, func(t *testing.T) {
			testBlocksSentOnce(t, tt, 5*time.Second, func(server string) (string, *requestCounter) {
				relay := newContinuationRelay(t, server)
				return relay.addr(), duplicateACKs(relay)
			})
		})
	}
}

// The same with datagrams that are lost, duplicated and reordered.
func TestLossyNetworkSendsEachBlockOnce(t *testing.T) {
	for i, tt := range duplicateACKCases() {
		for seed := range uint64(3) {
			t.Run(fmt.Sprintf("%s, seed %d", tt.name, seed), func(t *testing.T) {
				testBlocksSentOnce(t, tt, 40*time.Millisecond, func(server string) (string, *requestCounter) {
					return lossyRelay(t, server, uint64(i)*100+seed)
				})
			})
		}
	}
}

func testBlocksSentOnce(t *testing.T, tt duplicateACKCase, ackTimeout time.Duration, connect func(server string) (string, *requestCounter)) {
	upload, download := bytes.Repeat([]byte("u"), 1000), bytes.Repeat([]byte("d"), 1000)
	var posts atomic.Int32
	stopRunner := make(chan struct{})
	defer close(stopRunner)
	serverOpts := []server.Option{
		options.WithBlockwise(true, blockwise.SZX256, 30*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			code, body := codes.Content, download
			switch path, _ := r.Path(); path {
			case "/upload":
				posts.Add(1)
				code = codes.Changed
				if got, err := r.ReadBody(); err != nil || !bytes.Equal(upload, got) {
					t.Errorf("unexpected request body of %d bytes: %v", len(got), err)
				}
			case "/end":
				body = nil
			}
			if err := w.SetResponse(code, message.TextPlain, bytes.NewReader(body)); err != nil {
				t.Errorf("set response: %v", err)
			}
			if observe, err := r.Observe(); err == nil && observe == 0 {
				w.Message().SetObserve(1)
			}
		}),
	}
	clientOpts := []udp.Option{
		options.WithBlockwise(true, blockwise.SZX256, 30*time.Second),
		options.WithTransmission(tt.nStart, ackTimeout, 10),
		options.WithPeriodicRunner(periodic.New(stopRunner, 10*time.Millisecond)),
	}
	if tt.oscore {
		serverOpts = append(serverOpts, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
		clientOpts = append(clientOpts, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	}
	if tt.outer {
		serverOpts = append(serverOpts, options.WithOSCOREOuterBlockwise())
		clientOpts = append(clientOpts, options.WithOSCOREOuterBlockwise())
	}
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(serverOpts...)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()

	addr, requests := connect(listener.LocalAddr().String())
	cc, err := udp.Dial(addr, clientOpts...)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := cc.Post(ctx, "/upload", message.TextPlain, bytes.NewReader(upload))
	require.NoError(t, err)
	require.Equal(t, codes.Changed, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, download, body)
	require.EqualValues(t, 1, posts.Load())

	// 4 blocks of the upload, whose last ACK brings the first of the 4 blocks
	// of the response.
	want := 4 + 3
	notifications := make(chan []byte, 4)
	if !tt.outer {
		// Outer Block-wise has no response in blocks to a request in one
		// message, see docs/oscore/oscore.md.
		_, err = cc.Observe(ctx, "/observe", func(r *pool.Message) {
			notification, errR := r.ReadBody()
			if errR != nil {
				t.Errorf("read notification: %v", errR)
			}
			notifications <- notification
		})
		require.NoError(t, err)
		require.Equal(t, download, <-notifications)
		want += 4
	}

	// Messages are handled in the order they come, so what the ones before
	// the response to this request cause has been sent when it returns.
	_, err = cc.Get(ctx, "/end")
	require.NoError(t, err)
	require.Equal(t, want+1, requests.count())
	require.Empty(t, notifications)
}

// Transfers of a connection at the same time do not keep each other from
// telling a duplicate ACK, also when it comes after the ACKs of many blocks.
func TestDuplicateACKsOfParallelObservations(t *testing.T) {
	const observations, blocks = 10, 10
	// delay is the number of ACKs that come before the copy of an ACK.
	const delay = 80
	body := bytes.Repeat([]byte("d"), blocks*64)
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX64, 30*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			if path, _ := r.Path(); path == "/end" {
				w.Message().SetBody(nil)
			}
			if observe, errO := r.Observe(); errO == nil && observe == 0 {
				w.Message().SetObserve(1)
			}
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()

	relay := newContinuationRelay(t, listener.LocalAddr().String())
	requests := &requestCounter{}
	var acks [][]byte
	repeatFirst := func() {
		_, _ = relay.conn.WriteTo(acks[0], relay.client)
		acks = acks[1:]
	}
	relay.setInspect(func(fromClient bool, datagram []byte) {
		if fromClient {
			requests.add(datagram)
			return
		}
		if acks = append(acks, bytes.Clone(datagram)); len(acks) > delay {
			repeatFirst()
		}
	})
	cc, err := udp.Dial(relay.addr(),
		options.WithBlockwise(true, blockwise.SZX64, 30*time.Second),
		options.WithTransmission(observations, 5*time.Second, 4),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Twice as many as expected, so that a repeated one does not block.
	notifications := make(chan []byte, 2*observations)
	for i := range observations {
		go func() {
			_, errO := cc.Observe(ctx, fmt.Sprintf("/observe/%d", i), func(r *pool.Message) {
				got, errR := r.ReadBody()
				if errR != nil {
					t.Errorf("read notification: %v", errR)
				}
				notifications <- got
			})
			if errO != nil {
				t.Errorf("observe: %v", errO)
			}
		}()
	}
	for range observations {
		select {
		case got := <-notifications:
			require.Len(t, got, len(body))
		case <-ctx.Done():
			require.FailNow(t, "missing notification")
		}
	}
	relay.mutex.Lock()
	for len(acks) > 0 {
		repeatFirst()
	}
	relay.mutex.Unlock()
	// Messages are handled in the order they come, see testBlocksSentOnce.
	_, err = cc.Get(ctx, "/end")
	require.NoError(t, err)
	require.Equal(t, observations*blocks+1, requests.count())
	require.Empty(t, notifications)
}
