package udp_test

import (
	"context"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

func marshalNonGET(t *testing.T, mid int32) []byte {
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetMessageID(mid)
	require.NoError(t, req.SetPath("/resource"))
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// A closed connection whose handler is still running must not stall the server
// read loop for other peers.
func TestServerReadLoopNotBlockedByActiveHandlerOfClosedConn(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	blocked := make(chan struct{})
	releaseHandler := make(chan struct{})
	// Remote addresses of the later handled messages: the first peer's
	// replacement connection is handled too, so only the second peer counts.
	handled := make(chan *net.UDPAddr, 64)
	var first atomic.Bool
	server := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if first.CompareAndSwap(false, true) {
			require.NoError(t, w.Conn().Close())
			close(blocked)
			<-releaseHandler
			return
		}
		if raddr, ok := w.Conn().RemoteAddr().(*net.UDPAddr); ok {
			select {
			case handled <- raddr:
			default:
			}
		}
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	defer close(releaseHandler)

	firstPeer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer firstPeer.Close()
	_, err = firstPeer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not start")
	}
	// The read loop finds the closed connection and closes it while its handler is active.
	_, err = firstPeer.Write(marshalNonGET(t, 2))
	require.NoError(t, err)

	second, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer second.Close()
	secondAddr, ok := second.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	deadline := time.After(5 * time.Second)
	for mid := int32(1); ; mid++ {
		_, err = second.Write(marshalNonGET(t, mid))
		require.NoError(t, err)
		if waitHandledFrom(t, handled, secondAddr, 100*time.Millisecond, deadline) {
			return
		}
	}
}

// waitHandledFrom reports whether a message from addr was handled within retry.
// It fails the test once deadline passes.
func waitHandledFrom(t *testing.T, handled <-chan *net.UDPAddr, addr *net.UDPAddr, retry time.Duration, deadline <-chan time.Time) bool {
	t.Helper()
	retryAfter := time.After(retry)
	for {
		select {
		case got := <-handled:
			if got.IP.Equal(addr.IP) && got.Port == addr.Port {
				return true
			}
		case <-retryAfter:
			return false
		case <-deadline:
			t.Fatal("server read loop is blocked by an active handler of a closed connection")
			return false
		}
	}
}

func TestServerStopFromHandlerRunsOnCloseAfterHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	var server *udpServer.Server
	stopped := make(chan struct{})
	releaseHandler := make(chan struct{})
	handlerDone := make(chan struct{})
	onClose := make(chan struct{})
	server = udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		defer close(handlerDone)
		w.Conn().AddOnClose(func() {
			select {
			case <-handlerDone:
			default:
				t.Error("OnClose ran before the active handler finished")
			}
			close(onClose)
		})
		server.Stop()
		close(stopped)
		<-releaseHandler
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()

	conn, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(marshalNonGET(t, 1))
	require.NoError(t, err)

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop called from a handler did not return")
	}
	// Stop returned while the handler still runs. The OnClose callbacks of its
	// connection wait for the handler, and Serve waits for them.
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the active handler finished")
	case err := <-serverDone:
		t.Fatalf("Serve returned (%v) before the OnClose callbacks waiting for the handler ran", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseHandler)
	select {
	case err := <-serverDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the handler finished")
	}
	select {
	case <-onClose:
	default:
		t.Fatal("Serve returned before the OnClose callbacks ran")
	}
}

// Stop called from a handler waits for no OnClose callbacks. Those of the
// handler's connection run only after the handler returns, and an OnClose
// callback of another connection may wait for them. The handler's connection
// may still be open or already closing when the handler calls Stop.
func TestServerStopFromHandlerDoesNotWaitForDependentOnClose(t *testing.T) {
	for name, closeFirst := range map[string]bool{"open": false, "closed-first": true} {
		t.Run(name, func(t *testing.T) {
			testServerStopFromHandlerDoesNotWaitForDependentOnClose(t, closeFirst)
		})
	}
}

func testServerStopFromHandlerDoesNotWaitForDependentOnClose(t *testing.T, closeFirst bool) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	stopped := make(chan struct{})
	handlerRelease := make(chan struct{})
	releaseHandler := sync.OnceFunc(func() { close(handlerRelease) })
	stoppingClosed := make(chan struct{})
	idleOnClose := make(chan bool, 1) // whether it saw the other OnClose callback finish
	var server *udpServer.Server
	server = udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		w.Conn().AddOnClose(func() { close(stoppingClosed) })
		if closeFirst {
			if errC := w.Conn().Close(); errC != nil {
				t.Errorf("cannot close the connection: %v", errC)
			}
			// Done is closed once the server has started to close the
			// connection, so Stop no longer finds it among its connections.
			<-w.Conn().Done()
		}
		server.Stop()
		close(stopped)
		<-handlerRelease
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	serveReturned := false
	defer func() {
		releaseHandler()
		if serveReturned {
			return
		}
		select {
		case serveErr := <-serverDone:
			if serveErr != nil {
				t.Errorf("Serve failed: %v", serveErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("Serve did not return")
		}
	}()

	// The idle connection runs no handler, so its close never waits for one.
	// Its OnClose callback waits for the one of the connection whose handler
	// calls Stop.
	idlePeer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer idlePeer.Close()
	idlePeerAddr, ok := idlePeer.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	var idle *client.Conn
	require.Eventually(t, func() bool { // NewConn fails until Serve has set the listener
		cc, errN := server.NewConn(idlePeerAddr)
		if errN != nil {
			return false
		}
		idle = cc
		return true
	}, 5*time.Second, time.Millisecond)
	idle.AddOnClose(func() {
		select {
		case <-stoppingClosed:
			idleOnClose <- true
		case <-time.After(10 * time.Second):
			idleOnClose <- false
		}
	})
	stoppingPeer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer stoppingPeer.Close()
	_, err = stoppingPeer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop called from a handler waited for an OnClose callback that waits for the handler's connection")
	}
	releaseHandler()
	select {
	case err := <-serverDone:
		serveReturned = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the handler returned")
	}
	select {
	case ok := <-idleOnClose:
		require.True(t, ok, "the OnClose callback of the idle connection did not see the other one finish")
	default:
		t.Fatal("Serve returned before the OnClose callback of the idle connection finished")
	}
}

// A connection closed by its own handler must be replaced for later messages
// from the same endpoint while that handler is still running.
func TestServerReplacesClosedConnWhileHandlerActive(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	blocked := make(chan struct{})
	releaseHandler := make(chan struct{})
	replacementHandled := make(chan struct{})
	var replacementOnce sync.Once
	var first atomic.Bool
	var firstConn atomic.Pointer[client.Conn]
	server := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if first.CompareAndSwap(false, true) {
			firstConn.Store(w.Conn())
			require.NoError(t, w.Conn().Close())
			close(blocked)
			<-releaseHandler
			return
		}
		if w.Conn() != firstConn.Load() {
			replacementOnce.Do(func() { close(replacementHandled) })
		}
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	defer close(releaseHandler)

	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not start")
	}
	deadline := time.After(5 * time.Second)
	for mid := int32(2); ; mid++ {
		_, err = peer.Write(marshalNonGET(t, mid))
		require.NoError(t, err)
		select {
		case <-replacementHandled:
			return
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatal("closed connection was not replaced while its handler was active")
		}
	}
}

// Stop called outside a handler does not wait for OnClose callbacks that wait
// for a running handler, but Serve does.
func TestServerServeWaitsForOnCloseDeferredByHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	defer release()
	var onCloseRan atomic.Bool
	server := udp.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() { onCloseRan.Store(true) })
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			close(handlerStarted)
			<-releaseHandler
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	select {
	case <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}

	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited for OnClose callbacks that wait for a running handler")
	}
	select {
	case err = <-serverDone:
		t.Fatalf("Serve returned (%v) while OnClose callbacks waited for a handler", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.False(t, onCloseRan.Load())

	release()
	select {
	case err = <-serverDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the handler returned")
	}
	require.True(t, onCloseRan.Load())
}

// A handler that a custom processor runs from another goroutine through
// ProcessReceivedMessageWithHandler must return before OnClose callbacks run.
func TestServerOnCloseWaitsForAsyncProcessedHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	handlerStarted := make(chan *client.Conn, 1)
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	handlerDone := make(chan struct{})
	onClose := make(chan struct{})
	server := udp.NewServer(
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			go cc.ProcessReceivedMessageWithHandler(req, handler)
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			defer close(handlerDone)
			w.Conn().AddOnClose(func() {
				select {
				case <-handlerDone:
				default:
					t.Error("OnClose ran before the asynchronously dispatched handler finished")
				}
				close(onClose)
			})
			handlerStarted <- w.Conn()
			<-releaseHandler
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	// Serve waits for OnClose, which waits for the handler: release it first.
	defer release()

	conn, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	var cc *client.Conn
	select {
	case cc = <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	require.NoError(t, cc.Close())
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the asynchronously dispatched handler finished")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-onClose:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose was not called after the handler finished")
	}
}

// Once OnClose callbacks have run, a custom processor that dispatches a held
// message through ProcessReceivedMessageWithHandler must not reach the handler.
func TestServerAsyncProcessorDoesNotRunHandlerAfterOnClose(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	held := make(chan *client.Conn, 1)
	dispatched := make(chan struct{})
	server := udp.NewServer(
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			onClose := make(chan struct{})
			cc.AddOnClose(func() { close(onClose) })
			go func() {
				<-onClose
				cc.ProcessReceivedMessageWithHandler(req, handler)
				close(dispatched)
			}()
			held <- cc
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			t.Error("handler ran after the OnClose callbacks of its connection")
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	conn, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	var cc *client.Conn
	select {
	case cc = <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("processor did not receive the message")
	}
	require.NoError(t, cc.Close())
	select {
	case <-dispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("held message was not dispatched after OnClose")
	}
}

// A custom processor that waits for the handler it runs from another goroutine
// must not stall shutdown when the connection is closed before that goroutine
// calls ProcessReceivedMessageWithHandler: the handler still runs, the OnClose
// callbacks run after it, and Serve returns.
func TestServerStopCompletesWhenProcessorWaitsForHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	workerSlot := make(chan struct{})
	openWorkerSlot := sync.OnceFunc(func() { close(workerSlot) })
	defer openWorkerSlot()
	processing := make(chan struct{}, 1)
	var handlerRan atomic.Bool
	onClose := make(chan bool, 1) // whether the handler had run
	server := udp.NewServer(
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.AddOnClose(func() { onClose <- handlerRan.Load() })
			done := make(chan struct{})
			go func() {
				<-workerSlot // a busy worker pool
				cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					defer close(done)
					handler(w, r)
				})
			}()
			processing <- struct{}{}
			<-done
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			handlerRan.Store(true)
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()

	conn, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	select {
	case <-processing:
	case <-time.After(5 * time.Second):
		t.Fatal("processor did not receive the message")
	}
	// The processor is active, so Stop returns without waiting for OnClose.
	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	openWorkerSlot()
	select {
	case err := <-serverDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return: the handler the processor waits for was not run")
	}
	select {
	case ran := <-onClose:
		require.True(t, ran, "OnClose ran before the handler")
	default:
		t.Fatal("OnClose did not run before Serve returned")
	}
}

// A handler of an asynchronous processor that runs as the connection closes
// may wait for the handler of a message handed to a busy worker before the
// close, as a long poll answered by the next request does. The reader loop is
// idle and returns at once, so that handler must still run: otherwise neither
// OnClose nor Serve ever finishes.
func TestServerStopCompletesWhenHandlerWaitsForHandedOffHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	workerSlot := make(chan struct{})
	openWorkerSlot := sync.OnceFunc(func() { close(workerSlot) })
	defer openWorkerSlot()
	answered := make(chan struct{})
	answer := sync.OnceFunc(func() { close(answered) })
	defer answer()
	firstRunning := make(chan struct{})
	handedOff := make(chan struct{}, 2)
	var messages atomic.Int32
	var secondRan atomic.Bool
	onClose := make(chan bool, 1) // whether the second handler had run
	server := udp.NewServer(
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, _ config.HandlerFunc[*client.Conn]) {
			if messages.Add(1) == 1 {
				cc.AddOnClose(func() { onClose <- secondRan.Load() })
				go cc.ProcessReceivedMessageWithHandler(req, func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
					close(firstRunning)
					<-answered
				})
			} else {
				go func() {
					<-workerSlot // a busy worker pool
					cc.ProcessReceivedMessageWithHandler(req, func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
						secondRan.Store(true)
						answer()
					})
				}()
			}
			handedOff <- struct{}{}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()

	conn, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer conn.Close()
	for mid := int32(1); mid <= 2; mid++ {
		_, err = conn.Write(marshalNonGET(t, mid))
		require.NoError(t, err)
		select {
		case <-handedOff:
		case <-time.After(5 * time.Second):
			t.Fatalf("processor did not receive message %d", mid)
		}
	}
	<-firstRunning
	// The first handler is active, so Stop returns without waiting for OnClose.
	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	time.Sleep(50 * time.Millisecond) // let the idle reader loop return first
	openWorkerSlot()
	select {
	case err := <-serverDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		answer() // let Serve return
		t.Fatalf("Serve did not return: the handler the running handler waits for was refused (then returned %v)", <-serverDone)
	}
	select {
	case ran := <-onClose:
		require.True(t, ran, "OnClose ran before the awaited handler")
	default:
		t.Fatal("OnClose did not run before Serve returned")
	}
}

// The default request monitor is not run, but it is still a function: a
// monitor that adds a check and then delegates to it keeps working.
func TestServerRequestMonitorDelegatingToDefault(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	monitored := make(chan struct{}, 1)
	handled := make(chan struct{}, 1)
	server := udp.NewServer(
		options.WithRequestMonitor(func(cc *client.Conn, req *pool.Message) (bool, error) {
			select {
			case monitored <- struct{}{}:
			default:
			}
			return udpServer.DefaultConfig.RequestMonitor(cc, req)
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			select {
			case handled <- struct{}{}:
			default:
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	for name, done := range map[string]chan struct{}{"monitored": monitored, "handled": handled} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("the request was not %s", name)
		}
	}
}

// The server read loop runs the request monitor and AsyncPing callbacks for
// received messages. They must return before the OnClose callbacks of their
// connection run, also when the connection is closed from another goroutine.
func TestServerOnCloseWaitsForReadPathCallback(t *testing.T) {
	t.Run("request-monitor", func(t *testing.T) {
		testServerOnCloseWaitsForReadPathCallback(t, false)
	})
	t.Run("async-ping", func(t *testing.T) {
		testServerOnCloseWaitsForReadPathCallback(t, true)
	})
}

func testServerOnCloseWaitsForReadPathCallback(t *testing.T, asyncPing bool) {
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	conns := make(chan *client.Conn, 1)
	started := make(chan struct{})
	releaseCallback := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCallback) }) }
	callbackDone := make(chan struct{})
	callback := func() {
		defer close(callbackDone)
		close(started)
		<-releaseCallback
	}
	onClose := make(chan struct{})
	var monitored atomic.Bool
	server := udp.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				select {
				case <-callbackDone:
				default:
					t.Error("OnClose ran before the read path callback returned")
				}
				close(onClose)
			})
			conns <- cc
		}),
		options.WithRequestMonitor(func(*client.Conn, *pool.Message) (bool, error) {
			if !asyncPing && monitored.CompareAndSwap(false, true) {
				callback()
			}
			return false, nil
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	// Serve waits for OnClose, which waits for the callback: release it first.
	defer release()

	peer, err := net.Dial("udp4", listener.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.Write(marshalNonGET(t, 1))
	require.NoError(t, err)
	var cc *client.Conn
	select {
	case cc = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not create a connection")
	}
	if asyncPing {
		_, err = cc.AsyncPing(callback)
		require.NoError(t, err)
		answerPingWithReset(t, peer)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("read path callback did not start")
	}
	require.NoError(t, cc.Close())
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the read path callback returned")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-onClose:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose was not called after the read path callback returned")
	}
}

// answerPingWithReset reads datagrams from peer until the server's CoAP ping (an
// empty Confirmable message) arrives, and answers it with a Reset.
func answerPingWithReset(t *testing.T, peer net.Conn) {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 1500)
	for {
		n, err := peer.Read(buf)
		require.NoError(t, err)
		msg := pool.NewMessage(context.Background())
		if _, err = msg.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err != nil ||
			msg.Type() != message.Confirmable || msg.Code() != codes.Empty {
			continue
		}
		rst := pool.NewMessage(context.Background())
		rst.SetType(message.Reset)
		rst.SetCode(codes.Empty)
		rst.SetMessageID(msg.MessageID())
		data, err := rst.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		_, err = peer.Write(data)
		require.NoError(t, err)
		return
	}
}
