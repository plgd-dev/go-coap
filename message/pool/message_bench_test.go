package pool_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	udpCoder "github.com/plgd-dev/go-coap/v3/udp/coder"
)

func benchmarkWire(b *testing.B, encoder pool.Encoder, payloadSize int) []byte {
	b.Helper()
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.POST)
	msg.SetType(message.Confirmable)
	msg.SetMessageID(1)
	msg.SetToken(message.Token("abcd"))
	if err := msg.SetPath("/a/b/c"); err != nil {
		b.Fatal(err)
	}
	if err := msg.AddQuery("x=1"); err != nil {
		b.Fatal(err)
	}
	msg.SetContentFormat(message.AppJSON)
	if payloadSize > 0 {
		msg.SetBody(bytes.NewReader(make([]byte, payloadSize)))
	}
	wire, err := msg.MarshalWithEncoder(encoder)
	if err != nil {
		b.Fatal(err)
	}
	return append([]byte(nil), wire...)
}

// BenchmarkMessageDecodeReset decodes a received message into a pooled message
// and resets it, as a connection does for every message it reads.
func BenchmarkMessageDecodeReset(b *testing.B) {
	for _, c := range testCodecs {
		for _, payload := range []struct {
			name string
			size int
		}{{"NoPayload", 0}, {"Payload64", 64}, {"Payload1024", 1024}} {
			b.Run(c.name+"/"+payload.name, func(b *testing.B) {
				wire := benchmarkWire(b, c.encoder, payload.size)
				msg := pool.NewMessage(context.Background())
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := msg.UnmarshalWithDecoder(c.decoder, wire); err != nil {
						b.Fatal(err)
					}
					msg.Reset()
				}
			})
		}
	}
}

// BenchmarkMessageBuildReset builds and marshals a request in a pooled message
// and resets it, as a client does for every request it sends.
func BenchmarkMessageBuildReset(b *testing.B) {
	msg := pool.NewMessage(context.Background())
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		msg.SetCode(codes.GET)
		msg.SetType(message.Confirmable)
		msg.SetMessageID(1)
		msg.SetToken(message.Token("abcd"))
		if err := msg.SetPath("/a/b/c"); err != nil {
			b.Fatal(err)
		}
		if err := msg.AddQuery("x=1"); err != nil {
			b.Fatal(err)
		}
		msg.SetContentFormat(message.AppJSON)
		msg.SetObserve(0)
		if _, err := msg.MarshalWithEncoder(udpCoder.DefaultCoder); err != nil {
			b.Fatal(err)
		}
		msg.Reset()
	}
}
