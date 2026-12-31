// Package lossyrelay provides a UDP relay that loses what a client sends.
package lossyrelay

import (
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Relay forwards datagrams between one client and a server.
type Relay struct {
	front net.PacketConn
	back  net.Conn

	mu     sync.Mutex
	client net.Addr
	lossy  bool
	passed int
}

// New returns a relay to the server at addr that loses nothing yet.
func New(t *testing.T, addr string) *Relay {
	front, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	back, err := net.Dial("udp4", addr)
	require.NoError(t, err)
	r := &Relay{front: front, back: back}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.fromClient()
	}()
	go func() {
		defer wg.Done()
		r.fromServer()
	}()
	t.Cleanup(func() {
		_ = front.Close()
		_ = back.Close()
		wg.Wait()
	})
	return r
}

// Addr returns the address that the client dials.
func (r *Relay) Addr() string {
	return r.front.LocalAddr().String()
}

// LoseAfter makes the relay lose all datagrams of the client but the next
// passed ones.
func (r *Relay) LoseAfter(passed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lossy, r.passed = true, passed
}

// Restore makes the relay lose nothing again.
func (r *Relay) Restore() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lossy = false
}

func (r *Relay) fromClient() {
	buf := make([]byte, 64*1024)
	for {
		n, addr, err := r.front.ReadFrom(buf)
		if err != nil {
			return
		}
		if r.passes(addr) {
			_, _ = r.back.Write(buf[:n])
		}
	}
}

func (r *Relay) passes(client net.Addr) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client = client
	if !r.lossy {
		return true
	}
	r.passed--
	return r.passed >= 0
}

func (r *Relay) fromServer() {
	buf := make([]byte, 64*1024)
	for {
		n, err := r.back.Read(buf)
		if err != nil {
			return
		}
		r.mu.Lock()
		client := r.client
		r.mu.Unlock()
		_, _ = r.front.WriteTo(buf[:n], client)
	}
}
