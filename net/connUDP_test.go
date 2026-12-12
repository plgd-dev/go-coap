package net

import (
	"context"
	"fmt"
	stdnet "net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func BenchmarkUDPConnParallelWrites(b *testing.B) {
	for _, workers := range []int{1, 8, 64} {
		for _, timeout := range []bool{false, true} {
			b.Run(fmt.Sprintf("goroutines=%d/timeout=%t", workers, timeout), func(b *testing.B) {
				receiver, err := stdnet.ListenUDP("udp4", &stdnet.UDPAddr{IP: stdnet.IPv4(127, 0, 0, 1)})
				if err != nil {
					b.Fatal(err)
				}
				sender, err := NewListenUDP("udp4", "127.0.0.1:0")
				if err != nil {
					receiver.Close()
					b.Fatal(err)
				}
				readDone := make(chan struct{})
				go func() {
					defer close(readDone)
					buf := make([]byte, 2048)
					for {
						if _, _, readErr := receiver.ReadFromUDP(buf); readErr != nil {
							return
						}
					}
				}()
				defer func() {
					if err := sender.Close(); err != nil {
						b.Error(err)
					}
					if err := receiver.Close(); err != nil {
						b.Error(err)
					}
					<-readDone
				}()

				addr := receiver.LocalAddr().(*stdnet.UDPAddr)
				payload := []byte("coap benchmark payload")
				start := make(chan struct{})
				errs := make(chan error, workers)
				var wg sync.WaitGroup
				for i := 0; i < workers; i++ {
					count := b.N / workers
					if i < b.N%workers {
						count++
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						for range count {
							ctx := context.Background()
							var cancel context.CancelFunc
							if timeout {
								ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
							}
							writeErr := sender.WriteWithContext(ctx, addr, payload)
							if cancel != nil {
								cancel()
							}
							if writeErr != nil {
								errs <- writeErr
								return
							}
						}
					}()
				}
				b.SetBytes(int64(len(payload)))
				b.ResetTimer()
				close(start)
				wg.Wait()
				b.StopTimer()
				close(errs)
				for writeErr := range errs {
					b.Error(writeErr)
				}
			})
		}
	}
}

func TestControlMessageReplySource(t *testing.T) {
	var nilCM *ControlMessage
	require.False(t, nilCM.IsGroup())
	require.Nil(t, nilCM.ReplySource())
	unicast := &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 1).To4()}
	require.False(t, unicast.IsGroup())
	src := unicast.ReplySource()
	require.True(t, src.Equal(unicast.Dst))
	src[0] = 0
	require.Equal(t, byte(192), unicast.Dst[0], "the reply source is a copy")
	require.Nil(t, (&ControlMessage{Dst: stdnet.ParseIP("ff02::1")}).ReplySource())
	require.Nil(t, (&ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 255).To4(), Group: true}).ReplySource())
	require.Nil(t, (&ControlMessage{}).ReplySource())
	linkLocalBroadcast := &ControlMessage{Dst: stdnet.ParseIP("::ffff:169.254.255.255")}
	require.True(t, linkLocalBroadcast.IsGroup())
	require.Nil(t, linkLocalBroadcast.ReplySource(), "a reply never comes from the link-local broadcast address")
	require.False(t, (&ControlMessage{Dst: stdnet.IPv4(169, 254, 255, 254).To4()}).IsGroup())
	limited := &ControlMessage{Dst: stdnet.IPv4bcast}
	require.True(t, limited.IsGroup(), "the limited broadcast address is a group without the Group mark")
	require.Nil(t, limited.ReplySource())
}

func TestControlMessageReplyIfIndex(t *testing.T) {
	globalPeer := stdnet.IPv4(198, 51, 100, 7).To4()
	tests := []struct {
		name string
		cm   *ControlMessage
		peer stdnet.IP
		want int
	}{
		{name: "nil", cm: nil, peer: globalPeer, want: 0},
		{name: "unknown destination", cm: &ControlMessage{IfIndex: 3}, peer: globalPeer, want: 0},
		{name: "unknown destination from link-local peer", cm: &ControlMessage{IfIndex: 3}, peer: stdnet.IPv4(169, 254, 0, 7).To4(), want: 3},
		{name: "link-local broadcast from global peer", cm: &ControlMessage{Dst: stdnet.IPv4(169, 254, 255, 255).To4(), IfIndex: 3}, peer: globalPeer, want: 0},
		{name: "mapped link-local peer", cm: &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 1).To4(), IfIndex: 3}, peer: stdnet.ParseIP("::ffff:169.254.0.7"), want: 3},
		{name: "global unicast", cm: &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 1).To4(), IfIndex: 3}, peer: globalPeer, want: 0},
		{name: "global unicast ipv6", cm: &ControlMessage{Dst: stdnet.ParseIP("2001:db8::1"), IfIndex: 3}, peer: stdnet.ParseIP("2001:db8::7"), want: 0},
		{name: "multicast from global peer", cm: &ControlMessage{Dst: stdnet.IPv4(224, 0, 1, 187).To4(), IfIndex: 3}, peer: globalPeer, want: 0},
		{name: "broadcast from global peer", cm: &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 255).To4(), IfIndex: 3, Group: true}, peer: globalPeer, want: 0},
		{name: "link-local destination", cm: &ControlMessage{Dst: stdnet.IPv4(169, 254, 1, 1).To4(), IfIndex: 3}, peer: globalPeer, want: 3},
		{name: "link-local ipv6 destination", cm: &ControlMessage{Dst: stdnet.ParseIP("fe80::1"), IfIndex: 3}, peer: nil, want: 3},
		{name: "multicast from link-local peer", cm: &ControlMessage{Dst: stdnet.ParseIP("ff02::fd"), IfIndex: 3}, peer: stdnet.ParseIP("fe80::7"), want: 3},
		{name: "global destination from link-local peer", cm: &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 1).To4(), IfIndex: 3}, peer: stdnet.IPv4(169, 254, 0, 7).To4(), want: 3},
		{name: "unknown peer", cm: &ControlMessage{Dst: stdnet.IPv4(192, 0, 2, 1).To4(), IfIndex: 3}, peer: nil, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.cm.ReplyIfIndex(tt.peer))
		})
	}
}
