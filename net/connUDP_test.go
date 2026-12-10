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
}
