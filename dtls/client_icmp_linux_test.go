package dtls_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// udpRelay forwards datagrams between one client and a server. Its
// client-facing socket can be closed and reopened on the same port, so that
// the client gets an ICMP port unreachable meanwhile, while its server-facing
// socket, and so the DTLS association with the server, stays.
type udpRelay struct {
	back   *net.UDPConn
	frontA *net.UDPAddr

	mutex  sync.Mutex
	front  *net.UDPConn
	client *net.UDPAddr
	wg     sync.WaitGroup
}

func newUDPRelay(t *testing.T, serverAddr string) *udpRelay {
	t.Helper()
	raddr, err := net.ResolveUDPAddr("udp4", serverAddr)
	require.NoError(t, err)
	back, err := net.DialUDP("udp4", nil, raddr)
	require.NoError(t, err)
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	r := &udpRelay{back: back, front: front, frontA: front.LocalAddr().(*net.UDPAddr)}
	r.wg.Add(2)
	go r.forwardToClient()
	go r.forwardToServer(front)
	t.Cleanup(func() {
		r.mutex.Lock()
		_ = r.front.Close()
		r.mutex.Unlock()
		_ = r.back.Close()
		r.wg.Wait()
	})
	return r
}

func (r *udpRelay) forwardToServer(front *net.UDPConn) {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, from, err := front.ReadFromUDP(buf)
		if err != nil {
			return
		}
		r.mutex.Lock()
		r.client = from
		r.mutex.Unlock()
		_, _ = r.back.Write(buf[:n])
	}
}

func (r *udpRelay) forwardToClient() {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, err := r.back.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		r.mutex.Lock()
		front, client := r.front, r.client
		r.mutex.Unlock()
		if client != nil {
			_, _ = front.WriteToUDP(buf[:n], client)
		}
	}
}

func (r *udpRelay) closeFront(t *testing.T) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	require.NoError(t, r.front.Close())
}

func (r *udpRelay) reopenFront(t *testing.T) {
	front, err := net.ListenUDP("udp4", r.frontA)
	require.NoError(t, err)
	r.mutex.Lock()
	r.front = front
	r.mutex.Unlock()
	r.wg.Add(1)
	go r.forwardToServer(front)
}

func icmpTestRouter(t *testing.T) *mux.Router {
	t.Helper()
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a"))); errS != nil {
			t.Errorf("cannot set response: %v", errS)
		}
	})))
	return router
}

// TestClientSurvivesICMPPortUnreachable verifies that an ICMP port unreachable
// received after the handshake neither ends the DTLS client session nor the
// association: once the peer is reachable again, the same session gets
// responses.
func TestClientSurvivesICMPPortUnreachable(t *testing.T) {
	relay := newUDPRelay(t, serveDTLS(t, options.WithMux(icmpTestRouter(t))))
	var clientErrors errorRecorder
	cc, err := dtls.Dial(relay.frontA.String(), newPSKConfig(), options.WithErrors(clientErrors.record))
	require.NoError(t, err)
	testClientSurvivesICMPPortUnreachable(t, relay, cc, &clientErrors)
}

// TestClientV4SurvivesICMPPortUnreachable mirrors
// TestClientSurvivesICMPPortUnreachable for pion/dtls/v4, over DTLS 1.2 and
// DTLS 1.3.
func TestClientV4SurvivesICMPPortUnreachable(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			relay := newUDPRelay(t, serveDTLSv4(t, v4ServerOptions(opts...), options.WithMux(icmpTestRouter(t))))
			var clientErrors errorRecorder
			cc, err := dtls.Dial(relay.frontA.String(), v4ClientOptions(opts...), options.WithErrors(clientErrors.record))
			require.NoError(t, err)
			require.IsType(t, &piondtlsv4.Conn{}, cc.NetConn())
			testClientSurvivesICMPPortUnreachable(t, relay, cc, &clientErrors)
		})
	}
}

func testClientSurvivesICMPPortUnreachable(t *testing.T, relay *udpRelay, cc *client.Conn, clientErrors *errorRecorder) {
	defer func() {
		_ = cc.Close()
		<-cc.Done()
	}()

	get := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		resp, errG := cc.Get(ctx, "/a")
		if errG != nil {
			return errG
		}
		if resp.Code() != codes.Content {
			return errors.New("unexpected response code " + resp.Code().String())
		}
		return nil
	}
	require.NoError(t, get(Timeout))

	relay.closeFront(t)
	require.Error(t, get(300*time.Millisecond))
	require.Eventually(t, func() bool {
		clientErrors.mutex.Lock()
		defer clientErrors.mutex.Unlock()
		for _, e := range clientErrors.errors {
			if coapNet.IsPeerUnreachableError(e) {
				return true
			}
		}
		return false
	}, Timeout, time.Millisecond, "the ICMP port unreachable was not reported")
	select {
	case <-cc.Done():
		t.Fatal("client session ended after an ICMP port unreachable")
	default:
	}

	relay.reopenFront(t)
	require.NoError(t, get(Timeout))
}
