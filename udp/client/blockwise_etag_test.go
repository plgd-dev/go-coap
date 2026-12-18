package client_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

var (
	etaglessFirst = bytes.Repeat([]byte{1}, 16)
	etaglessLast  = []byte{2, 3}
)

// serveBlock2WithoutETag answers each GET with the block it asks for of a 2.05
// response sent in two blocks without an ETag, piggybacked or as a separate
// Confirmable response, and sends anything else it receives to received.
func serveBlock2WithoutETag(server net.PacketConn, typ message.Type, received chan<- message.Message) {
	buf := make([]byte, 2048)
	for {
		n, addr, err := server.ReadFrom(buf)
		if err != nil {
			return
		}
		req := message.Message{Options: make(message.Options, 0, 16)}
		if _, err = coder.DefaultCoder.Decode(buf[:n], &req); err != nil {
			continue
		}
		if req.Code != codes.GET {
			received <- req
			continue
		}
		var num int64
		if value, errB := req.Options.GetUint32(message.Block2); errB == nil {
			if _, num, _, errB = blockwise.DecodeBlockOption(value); errB != nil {
				return
			}
		}
		payload, more := etaglessFirst, true
		if num > 0 {
			payload, more = etaglessLast, false
		}
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		if err != nil {
			return
		}
		var encoded [4]byte
		size, err := message.EncodeUint32(encoded[:], value)
		if err != nil {
			return
		}
		resp := message.Message{
			Code: codes.Content, Type: typ, MessageID: req.MessageID, Token: req.Token,
			Options: message.Options{{ID: message.Block2, Value: encoded[:size]}},
			Payload: payload,
		}
		out := make([]byte, 2048)
		if typ == message.Confirmable {
			ack := message.Message{Type: message.Acknowledgement, MessageID: req.MessageID}
			k, errE := coder.DefaultCoder.Encode(ack, out)
			if errE != nil {
				return
			}
			_, _ = server.WriteTo(out[:k], addr)
			resp.MessageID = (req.MessageID + 1000) & 0xffff
		}
		k, err := coder.DefaultCoder.Encode(resp, out)
		if err != nil {
			return
		}
		_, _ = server.WriteTo(out[:k], addr)
	}
}

// A Get whose 2.05 response comes in blocks without an ETag gets the body by
// default. With WithBlockwiseRequireBlock2ETag, it returns
// ErrBlock2ETagMismatch at once rather than waiting for its context, and a
// Confirmable block is rejected with a Reset rather than retransmitted.
func TestGetBlock2ResponseWithoutETag(t *testing.T) {
	for _, strict := range []bool{false, true} {
		for _, typ := range []message.Type{message.Acknowledgement, message.Confirmable} {
			t.Run(fmt.Sprintf("strict=%v/%v", strict, typ), func(t *testing.T) {
				server, err := net.ListenPacket("udp", "127.0.0.1:0")
				require.NoError(t, err)
				defer server.Close()
				received := make(chan message.Message, 8)
				go serveBlock2WithoutETag(server, typ, received)
				cc, err := udp.Dial(server.LocalAddr().String(),
					options.WithBlockwise(true, blockwise.SZX16, time.Minute),
					options.WithBlockwiseRequireBlock2ETag(strict))
				require.NoError(t, err)
				defer cc.Close()

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				start := time.Now()
				resp, err := cc.Get(ctx, "/resource")
				if !strict {
					require.NoError(t, err)
					defer cc.ReleaseMessage(resp)
					body, errR := resp.ReadBody()
					require.NoError(t, errR)
					require.Equal(t, append(append([]byte{}, etaglessFirst...), etaglessLast...), body)
					return
				}
				require.Nil(t, resp)
				require.ErrorIs(t, err, blockwise.ErrBlock2ETagMismatch)
				require.Less(t, time.Since(start), 5*time.Second, "Get must not wait for its context")
				if typ == message.Confirmable {
					select {
					case reply := <-received:
						require.Equal(t, message.Reset, reply.Type)
						require.Equal(t, codes.Empty, reply.Code)
					case <-ctx.Done():
						t.Fatal("the rejected Confirmable response was not answered")
					}
				}
			})
		}
	}
}

// A Get whose separate response is rejected while the ACK of its request is
// lost returns ErrBlock2ETagMismatch at once rather than after the request is
// retransmitted and acknowledged.
func TestGetBlock2ResponseWithoutETagWhileACKIsLost(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, errR := server.ReadFrom(buf)
			if errR != nil {
				return
			}
			req := message.Message{Options: make(message.Options, 0, 16)}
			if _, errR = coder.DefaultCoder.Decode(buf[:n], &req); errR != nil || req.Code != codes.GET {
				continue
			}
			value, errR := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
			if errR != nil {
				return
			}
			var encoded [4]byte
			size, errR := message.EncodeUint32(encoded[:], value)
			if errR != nil {
				return
			}
			// No ACK: the separate response is all the client gets.
			resp := message.Message{
				Code: codes.Content, Type: message.NonConfirmable,
				MessageID: (req.MessageID + 1000) & 0xffff, Token: req.Token,
				Options: message.Options{{ID: message.Block2, Value: encoded[:size]}},
				Payload: etaglessFirst,
			}
			out := make([]byte, 2048)
			k, errR := coder.DefaultCoder.Encode(resp, out)
			if errR != nil {
				return
			}
			_, _ = server.WriteTo(out[:k], addr)
		}
	}()
	const ackTimeout = 5 * time.Second
	cc, err := udp.Dial(server.LocalAddr().String(),
		options.WithBlockwise(true, blockwise.SZX16, time.Minute),
		options.WithBlockwiseRequireBlock2ETag(true),
		options.WithTransmission(1, ackTimeout, 1))
	require.NoError(t, err)
	defer cc.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 4*ackTimeout)
	defer cancel()
	start := time.Now()
	resp, err := cc.Get(ctx, "/resource")
	require.Nil(t, resp)
	require.ErrorIs(t, err, blockwise.ErrBlock2ETagMismatch)
	require.Less(t, time.Since(start), ackTimeout/2, "Get must not wait for the ACK")
}

// serveChangingBlock2 answers a GET for block 0 first with block 0 of a
// representation sent in blocks with ETag "v1", a GET for block 1 with block 1
// of another one with ETag "v2", and a later GET for block 0 with a newer
// representation that fits in one block, without an ETag, as a go-coap server
// sends such a response: with a Block2 option when withBlock2 is set, as one
// that fills the block, and otherwise without one. The newer representation
// has the response code newerCode.
func serveChangingBlock2(server net.PacketConn, withBlock2 bool, newerCode codes.Code) {
	buf := make([]byte, 2048)
	block0Requests := 0
	for {
		n, addr, err := server.ReadFrom(buf)
		if err != nil {
			return
		}
		req := message.Message{Options: make(message.Options, 0, 16)}
		if _, err = coder.DefaultCoder.Decode(buf[:n], &req); err != nil || req.Code != codes.GET {
			continue
		}
		var num int64
		if value, errB := req.Options.GetUint32(message.Block2); errB == nil {
			if _, num, _, errB = blockwise.DecodeBlockOption(value); errB != nil {
				return
			}
		}
		var etag []byte
		payload, more, code := etaglessLast, false, newerCode
		switch {
		case num > 0:
			etag = []byte("v2")
			payload = bytes.Repeat([]byte{8}, 16)
			more, code = true, codes.Content
		case block0Requests == 0:
			etag = []byte("v1")
			payload, more, code = etaglessFirst, true, codes.Content
		}
		if num == 0 {
			block0Requests++
		}
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		if err != nil {
			return
		}
		var encoded [4]byte
		size, err := message.EncodeUint32(encoded[:], value)
		if err != nil {
			return
		}
		options := message.Options{{ID: message.Block2, Value: encoded[:size]}}
		if !withBlock2 && etag == nil {
			options = nil
		}
		if etag != nil {
			options = append(message.Options{{ID: message.ETag, Value: etag}}, options...)
		}
		resp := message.Message{
			Code: code, Type: message.Acknowledgement, MessageID: req.MessageID, Token: req.Token,
			Options: options, Payload: payload,
		}
		out := make([]byte, 2048)
		k, err := coder.DefaultCoder.Encode(resp, out)
		if err != nil {
			return
		}
		_, _ = server.WriteTo(out[:k], addr)
	}
}

// When the representation changes during a Get, the client starts again from
// block 0 and gets the newer representation, also when it fits in one block
// without an ETag or has another response code.
func TestGetBlock2ResponseRestartsToShorterRepresentation(t *testing.T) {
	for _, tt := range []struct {
		strict, withBlock2 bool
		code               codes.Code
	}{
		{false, true, codes.Content},
		{false, false, codes.Content},
		{true, true, codes.Content},
		{true, false, codes.Content},
		{false, true, codes.Valid},
		{true, false, codes.NotFound},
	} {
		strict := tt.strict
		t.Run(fmt.Sprintf("strict=%v/block2=%v/%v", strict, tt.withBlock2, tt.code), func(t *testing.T) {
			server, err := net.ListenPacket("udp", "127.0.0.1:0")
			require.NoError(t, err)
			defer server.Close()
			go serveChangingBlock2(server, tt.withBlock2, tt.code)
			cc, err := udp.Dial(server.LocalAddr().String(),
				options.WithBlockwise(true, blockwise.SZX16, time.Minute),
				options.WithBlockwiseRequireBlock2ETag(strict))
			require.NoError(t, err)
			defer cc.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/resource")
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			require.Equal(t, tt.code, resp.Code(), "the response code is that of the newer block 0")
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, etaglessLast, body, "only the newer representation is delivered")
		})
	}
}
