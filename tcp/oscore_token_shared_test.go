package tcp_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// copyTCPFrames copies the frames of from to to, after convert changed their
// tokens.
func copyTCPFrames(to io.Writer, from io.Reader, convert func(token []byte)) {
	for {
		var frame []byte
		read := func(n int) bool {
			start := len(frame)
			frame = append(frame, make([]byte, n)...)
			_, err := io.ReadFull(from, frame[start:])
			return err == nil
		}
		if !read(1) {
			return
		}
		// The length of RFC 8323 section 3.2.
		length, extended := int(frame[0]>>4), 0
		if length >= 13 {
			extended = 1 << (length - 13)
			length = map[int]int{13: 13, 14: 269, 15: 65805}[length]
		}
		if !read(extended) {
			return
		}
		value := 0
		for _, b := range frame[1:] {
			value = value<<8 | int(b)
		}
		start, size := len(frame)+1, int(frame[0]&0xf)
		if !read(1 + size + length + value) {
			return
		}
		if frame[start-1]>>5 != 7 {
			// Not a signaling message (RFC 8323 section 5).
			convert(frame[start : start+size])
		}
		if _, err := to.Write(frame); err != nil {
			return
		}
	}
}

// relayTCPWithSharedToken relays the frames of one client to addr with a sharedToken,
// and returns the address of the relay and the token.
func relayTCPWithSharedToken(t *testing.T, addr string) (string, *sharedToken) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	back, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	var wg sync.WaitGroup
	shared := &sharedToken{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		front, errA := listener.Accept()
		if errA != nil {
			return
		}
		defer front.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			copyTCPFrames(back, front, shared.request)
		}()
		copyTCPFrames(front, back, shared.response)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		_ = back.Close()
		wg.Wait()
	})
	return listener.Addr().String(), shared
}

// sharedToken lets the first two tokens of a client be one token for the server:
// requests with the second one get the first one, and responses from then on
// the second one.
type sharedToken struct {
	mu            sync.Mutex
	first, second []byte
}

func (r *sharedToken) request(token []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case len(token) == 0:
	case r.first == nil:
		r.first = bytes.Clone(token)
	case !bytes.Equal(token, r.first) && len(token) == len(r.first) && (r.second == nil || bytes.Equal(token, r.second)):
		r.second = bytes.Clone(token)
		copy(token, r.first)
	}
}

func (r *sharedToken) response(token []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.second != nil && bytes.Equal(token, r.first) {
		copy(token, r.second)
	}
}

// release lets the responses keep the first token again.
func (r *sharedToken) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.second = nil
}

// unknownTestPath is that of a resource which the server does not have.
const unknownTestPath = "/unknown"

// relayedObserver is an observer as the application of the server keeps it.
type relayedObserver struct {
	cc    *client.Conn
	token message.Token
	ctx   context.Context
}

func (o relayedObserver) notify(ctx context.Context, body string) error {
	msg := o.cc.AcquireMessage(ctx)
	defer o.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(o.token)
	msg.SetObserve(7)
	msg.SetBody(bytes.NewReader([]byte(body)))
	return o.cc.WriteMessage(msg)
}

// TestOSCOREObservationsWithSharedToken checks that a client which
// observes two resources does not get a notification of one of them as that of
// the other when their registrations reach the server with one token, and that a
// refused registration does not end the observation before it.
func TestOSCOREObservationsWithSharedToken(t *testing.T) {
	for _, second := range []string{"/second", unknownTestPath} {
		t.Run(second[1:], func(t *testing.T) {
			observers := make(chan relayedObserver, 2)
			addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				path, err := req.Path()
				assert.NoError(t, err)
				if path == unknownTestPath {
					assert.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
					return
				}
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(path))))
				if observe, errO := req.Observe(); errO == nil && observe == 0 {
					w.Message().SetObserve(1)
					observers <- relayedObserver{cc: w.Conn(), token: bytes.Clone(req.Token()), ctx: context.WithoutCancel(req.Context())}
				}
			})
			relay, shared := relayTCPWithSharedToken(t, addr)
			cc, err := tcp.Dial(relay, options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got := make(chan string, 8)
			observe := func(path string) error {
				_, errO := cc.Observe(ctx, path, func(n *pool.Message) {
					body, errR := n.ReadBody()
					if errR != nil {
						t.Error(errR)
					}
					got <- path + " is " + string(body)
				})
				return errO
			}
			requireNotification := func(want string) {
				select {
				case notification := <-got:
					require.Equal(t, want, notification)
				case <-ctx.Done():
					require.Fail(t, "no notification")
				}
			}
			require.NoError(t, observe("/first"))
			require.Equal(t, "/first is /first", <-got)
			first := <-observers
			if second == unknownTestPath {
				require.Error(t, observe(second))
				shared.release()
				require.NoError(t, first.notify(first.cc.Context(), "/first changed"))
				requireNotification("/first is /first changed")
				return
			}
			require.NoError(t, observe(second))
			require.Equal(t, "/second is /second", <-got)
			later := <-observers
			require.Equal(t, first.token, later.token)

			var notSent *coapClient.RequestNotSentError
			require.ErrorAs(t, first.notify(first.cc.Context(), "/first changed"), &notSent)
			require.ErrorAs(t, first.notify(first.ctx, "/first changed"), &notSent)
			require.NoError(t, later.notify(later.ctx, "/second changed"))
			requireNotification("/second is /second changed")
		})
	}
}
