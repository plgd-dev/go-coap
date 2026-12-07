package server

import (
	"context"
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

type closeDuringInactivityMonitor struct {
	started chan struct{}
}

func (*closeDuringInactivityMonitor) Notify() {}

func (m *closeDuringInactivityMonitor) CheckInactivity(_ time.Time, cc *client.Conn) {
	close(m.started)
	_ = cc.Close()
}

func newTestServerConn(t *testing.T, s *Server, listener *coapNet.UDPConn) (*client.Conn, *Session) {
	t.Helper()
	localAddr := listener.LocalAddr().(*net.UDPAddr)
	remoteAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	cc, _, err := s.getOrCreateConn(listener, remoteAddr, localAddr)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	return cc, session
}

func TestServerStopWaitsForWritesWithoutHoldingConnectionMutex(t *testing.T) {
	s := New()
	defer s.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	require.NoError(t, s.checkAndSetListener(listener))

	cc, session := newTestServerConn(t, s, listener)
	session.writeMu.RLock()
	writeLocked := true
	defer func() {
		if writeLocked {
			session.writeMu.RUnlock()
		}
	}()

	stopDone := make(chan struct{})
	go func() {
		s.Stop()
		close(stopDone)
	}()
	select {
	case <-s.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("server stop did not cancel its context")
	}

	deadline := time.After(time.Second)
	for {
		connsChecked := make(chan int, 1)
		go func() {
			s.connsMutex.Lock()
			defer s.connsMutex.Unlock()
			connsChecked <- len(s.conns)
		}()
		select {
		case count := <-connsChecked:
			if count == 0 {
				goto sessionsDrained
			}
		case <-deadline:
			t.Fatal("server stop held the connection mutex while draining writes")
		}
		select {
		case <-deadline:
			t.Fatal("server stop did not remove sessions before draining writes")
		case <-time.After(time.Millisecond):
		}
	}

sessionsDrained:
	select {
	case <-stopDone:
		t.Fatal("server stop returned before the in-flight write drained")
	default:
	}
	session.writeMu.RUnlock()
	writeLocked = false
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("server stop did not finish after the write drained")
	}
	require.ErrorIs(t, cc.Context().Err(), context.Canceled)
}

func TestInactivityCloseWaitsForWritesWithoutHoldingConnectionMutex(t *testing.T) {
	s := New()
	defer s.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	monitor := &closeDuringInactivityMonitor{started: make(chan struct{})}
	s.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }

	cc, session := newTestServerConn(t, s, listener)
	session.writeMu.RLock()
	writeLocked := true
	defer func() {
		if writeLocked {
			session.writeMu.RUnlock()
		}
	}()

	monitorDone := make(chan struct{})
	go func() {
		s.handleInactivityMonitors(time.Now())
		close(monitorDone)
	}()
	select {
	case <-monitor.started:
	case <-time.After(time.Second):
		t.Fatal("inactivity monitor did not start closing the session")
	}

	mutexChecked := make(chan int, 1)
	go func() {
		s.connsMutex.Lock()
		count := len(s.conns)
		s.connsMutex.Unlock()
		mutexChecked <- count
	}()
	select {
	case count := <-mutexChecked:
		// The canceled connection may already be unpublished by its server-side
		// close; what matters is that the mutex is free while writes drain.
		require.LessOrEqual(t, count, 1)
	case <-time.After(time.Second):
		t.Fatal("inactivity monitor held the connection mutex while draining writes")
	}
	select {
	case <-monitorDone:
		t.Fatal("inactivity close returned before the in-flight write drained")
	default:
	}
	session.writeMu.RUnlock()
	writeLocked = false
	select {
	case <-monitorDone:
	case <-time.After(time.Second):
		t.Fatal("inactivity monitor did not finish after the write drained")
	}
	require.ErrorIs(t, cc.Context().Err(), context.Canceled)
	<-getClose(cc)()
}
