package blockwise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// A request written by WriteMessage whose body does not fit one block is sent
// in Block1 blocks starting with block 0, and each 2.31 (Continue) gets the
// next one (RFC 7959 section 2.5). So is a FETCH Observe registration (RFC 8132
// sections 2.4 and 2.5): the receiver handles it once, with the whole body and
// the Observe option. Nothing of the transfer is left once the final response
// came, so the token can be used again, e.g. by the deregistration.
func TestWriteMessageSendsRequestBodyInBlocks(t *testing.T) {
	tests := []struct {
		name    string
		code    codes.Code
		observe bool
	}{
		{name: "FETCH Observe", code: codes.FETCH, observe: true},
		{name: "FETCH", code: codes.FETCH},
		{name: "POST", code: codes.POST},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			receiver := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			senderAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			receiverAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
			body := bytes.Repeat([]byte{'Q'}, 60)
			token := message.Token{1, 2, 3, 4}

			req := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(req)
			req.SetCode(tt.code)
			req.SetToken(token)
			req.SetType(message.Confirmable)
			require.NoError(t, req.SetPath("/obs"))
			if tt.observe {
				req.SetObserve(0)
			}
			req.SetBody(bytes.NewReader(body))

			var written []*pool.Message
			err := sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), receiverAddr, func(r *pool.Message) error {
				written = append(written, r)
				return nil
			})
			require.NoError(t, err)
			require.Len(t, written, 1)

			type handledRequest struct {
				body     []byte
				observe  bool
				hasBlock bool
			}
			var handled []handledRequest
			next := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				handled = append(handled, handledRequest{
					body: got, observe: r.HasOption(message.Observe),
					hasBlock: r.HasOption(message.Block1) || r.HasOption(message.RequestTag),
				})
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))))
			}

			msg := written[0]
			var nums []int64
			for range 16 {
				value, errB := msg.GetOptionUint32(message.Block1)
				require.NoError(t, errB)
				_, num, _, errD := DecodeBlockOption(value)
				require.NoError(t, errD)
				nums = append(nums, num)
				_, errS := msg.Body().Seek(0, io.SeekStart)
				require.NoError(t, errS)
				require.Equal(t, tt.observe, msg.HasOption(message.Observe))

				receiverResp := responsewriter.New(receiver.cc.AcquireMessage(context.Background()), receiver.cc)
				receiver.Handle(receiverResp, msg, SZX16, uint32(SZX1024.Size()), senderAddr, next)
				resp := receiverResp.Message()
				if resp.Code() != codes.Continue {
					require.Equal(t, codes.Content, resp.Code())
					// The connection sends a response with the token of its request.
					resp.SetToken(msg.Token())
					senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
					sender.Handle(senderResp, resp, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
					break
				}
				senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
				orig := senderResp.Message()
				sender.Handle(senderResp, resp, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
				require.NotSame(t, orig, senderResp.Message(), "2.31 Continue did not get the next block")
				msg = senderResp.Message()
			}
			require.Equal(t, []int64{0, 1, 2, 3}, nums)
			require.Equal(t, []handledRequest{{body: body, observe: tt.observe}}, handled)
			require.Nil(t, sender.sendingMessagesCache.Load(tokenExchangeKey(token)), "the transfer must be gone once the final response came")
		})
	}
}

// writtenUpload is a request written by WriteMessage whose body is sent in
// Block1 blocks, and the first block that was written.
type writtenUpload struct {
	sender *BlockWise[*testClient]
	token  message.Token
	first  *pool.Message
}

var uploadReceiverAddr = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}

// uploadBody returns a body of size bytes, in which a block read from a wrong
// offset differs: each 256 bytes differ from the others up to 64 KiB.
func uploadBody(size int) []byte {
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i) ^ byte(i>>8)
	}
	return body
}

// startWrittenUpload writes a FETCH Observe registration with a body of size
// bytes in blocks of szx, with the context ctx.
func startWrittenUpload(ctx context.Context, t *testing.T, szx SZX, size int) writtenUpload {
	t.Helper()
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	token := message.Token{5, 6, 7, 8}
	req := sender.cc.AcquireMessage(ctx)
	t.Cleanup(func() { sender.cc.ReleaseMessage(req) })
	req.SetCode(codes.FETCH)
	req.SetToken(token)
	req.SetType(message.Confirmable)
	require.NoError(t, req.SetPath("/obs"))
	req.SetObserve(0)
	req.SetBody(bytes.NewReader(uploadBody(size)))
	var first *pool.Message
	err := sender.WriteMessage(req, szx, uint32(SZX1024.Size()), uploadReceiverAddr, func(r *pool.Message) error {
		first = r
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, sender.sendingMessagesCache.Load(tokenExchangeKey(token)))
	return writtenUpload{sender: sender, token: token, first: first}
}

// respond delivers a response with code and options to the sender, and
// returns the block the sender writes next, or nil, and whether the
// application got the response.
func (u writtenUpload) respond(t *testing.T, code codes.Code, opts ...message.Option) (*pool.Message, bool) {
	t.Helper()
	return u.respondWithType(t, message.Acknowledgement, code, opts...)
}

// respondWithType is respond with a response of type typ: a separate response
// is not an ACK (RFC 7252 section 5.2.2).
func (u writtenUpload) respondWithType(t *testing.T, typ message.Type, code codes.Code, opts ...message.Option) (*pool.Message, bool) {
	t.Helper()
	return u.receiveResponse(t, typ, SZX1024, uint32(SZX1024.Size()), code, opts...)
}

// respondWithin is respond with the block and message size of the connection.
func (u writtenUpload) respondWithin(t *testing.T, maxSZX SZX, maxMessageSize uint32, code codes.Code, opts ...message.Option) (*pool.Message, bool) {
	t.Helper()
	return u.receiveResponse(t, message.Acknowledgement, maxSZX, maxMessageSize, code, opts...)
}

func (u writtenUpload) receiveResponse(t *testing.T, typ message.Type, maxSZX SZX, maxMessageSize uint32, code codes.Code, opts ...message.Option) (*pool.Message, bool) {
	t.Helper()
	resp := u.sender.cc.AcquireMessage(context.Background())
	defer u.sender.cc.ReleaseMessage(resp)
	resp.SetCode(code)
	resp.SetToken(u.token)
	resp.SetType(typ)
	for _, opt := range opts {
		resp.AddOptionBytes(opt.ID, opt.Value)
	}
	handled := false
	w := responsewriter.New(u.sender.cc.AcquireMessage(context.Background()), u.sender.cc)
	orig := w.Message()
	u.sender.Handle(w, resp, maxSZX, maxMessageSize, uploadReceiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		handled = true
	})
	if w.Message() == orig {
		return nil, handled
	}
	return w.Message(), handled
}

func (u writtenUpload) stored() bool {
	return u.sender.sendingMessagesCache.Load(tokenExchangeKey(u.token)) != nil
}

func block1Option(t *testing.T, szx SZX, num int64, more bool) message.Option {
	t.Helper()
	value, err := EncodeBlockOption(szx, num, more)
	require.NoError(t, err)
	buf := make([]byte, 4)
	n, err := message.EncodeUint32(buf, value)
	require.NoError(t, err)
	return message.Option{ID: message.Block1, Value: buf[:n]}
}

func decodedBlock1(t *testing.T, m *pool.Message) (SZX, int64, bool) {
	t.Helper()
	value, err := m.GetOptionUint32(message.Block1)
	require.NoError(t, err)
	szx, num, more, err := DecodeBlockOption(value)
	require.NoError(t, err)
	return szx, num, more
}

// A final response to a block before the last one ends the Block1 transfer of
// a request written by WriteMessage (RFC 7959 section 2.3): the application
// gets it, the sender sends no more blocks, and the token is free again. A
// notification with the same token does not end it.
func TestWriteMessageDropsRequestTransferEndedByFinalResponse(t *testing.T) {
	for _, code := range []codes.Code{codes.RequestEntityIncomplete, codes.RequestEntityTooLarge, codes.ServiceUnavailable, codes.Changed} {
		t.Run(code.String(), func(t *testing.T) {
			u := startWrittenUpload(context.Background(), t, SZX16, 60)

			// A notification of the observation that the registration
			// refreshes with the same token (RFC 7641 section 3.3.1) does
			// not end the upload.
			_, _ = u.respond(t, codes.Content, message.Option{ID: message.Observe, Value: []byte{7}})
			require.True(t, u.stored(), "a notification must not end the upload")

			next, handled := u.respond(t, code)
			require.Nil(t, next)
			require.True(t, handled, "the final response must reach the application")
			require.False(t, u.stored(), "the transfer must be gone once a final response ended it")

			// A late 2.31 Continue gets no more blocks, and is not passed on:
			// it is never a final response (RFC 7959 section 2.3).
			next, handled = u.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
			require.Nil(t, next)
			require.False(t, handled, "a late 2.31 must not reach the application")
		})
	}
}

// A 2.xx response with the Block1 option of a block before the last one comes
// from a peer that processes the blocks one by one (RFC 7959 section 2.3): the
// sender sends the next block, as on a 2.31 Continue.
func TestWriteMessageContinuesOnSuccessWithBlock1(t *testing.T) {
	u := startWrittenUpload(context.Background(), t, SZX16, 60)
	next, handled := u.respond(t, codes.Changed, block1Option(t, SZX16, 0, false))
	require.NotNil(t, next, "the next block must be sent")
	require.False(t, handled)
	_, num, more := decodedBlock1(t, next)
	require.Equal(t, int64(1), num)
	require.True(t, more)
	require.True(t, u.stored())
}

// A 2.31 Continue that asks for smaller blocks is followed by the block after
// the bytes already sent (RFC 7959 section 2.3): 0/1/128 acknowledged with
// 0/1/32 is followed by 4/1/32. A repeated acknowledgement gets the same block
// again, an acknowledgement of an earlier block gets none, and one asking for
// larger blocks again gets blocks of the smaller size.
func TestWriteMessageContinuesWithSmallerBlocks(t *testing.T) {
	u := startWrittenUpload(context.Background(), t, SZX128, 300)
	szx, num, more := decodedBlock1(t, u.first)
	require.Equal(t, SZX128, szx)
	require.Equal(t, int64(0), num)
	require.True(t, more)

	next, _ := u.respond(t, codes.Continue, block1Option(t, SZX32, 0, true))
	require.NotNil(t, next)
	szx, num, more = decodedBlock1(t, next)
	require.Equal(t, SZX32, szx)
	require.Equal(t, int64(4), num)
	require.True(t, more)
	got, err := next.ReadBody()
	require.NoError(t, err)
	want := make([]byte, 32)
	for i := range want {
		want[i] = byte(128 + i)
	}
	require.Equal(t, want, got)

	// A repeated acknowledgement in a separate response, e.g. after the block
	// was lost, gets it again.
	next, _ = u.respondWithType(t, message.Confirmable, codes.Continue, block1Option(t, SZX32, 0, true))
	require.NotNil(t, next)
	szx, num, _ = decodedBlock1(t, next)
	require.Equal(t, SZX32, szx)
	require.Equal(t, int64(4), num)
	got, err = next.ReadBody()
	require.NoError(t, err)
	require.Equal(t, want, got)

	next, _ = u.respond(t, codes.Continue, block1Option(t, SZX32, 4, true))
	require.NotNil(t, next)
	_, num, _ = decodedBlock1(t, next)
	require.Equal(t, int64(5), num)
	next, _ = u.respondWithType(t, message.Confirmable, codes.Continue, block1Option(t, SZX32, 4, true))
	require.NotNil(t, next)
	_, num, _ = decodedBlock1(t, next)
	require.Equal(t, int64(5), num)

	// An acknowledgement of an earlier block gets none.
	next, _ = u.respond(t, codes.Continue, block1Option(t, SZX32, 0, true))
	require.Nil(t, next)

	// The blocks do not grow again.
	next, _ = u.respond(t, codes.Continue, block1Option(t, SZX64, 5, true))
	require.NotNil(t, next)
	szx, num, _ = decodedBlock1(t, next)
	require.Equal(t, SZX32, szx)
	require.Equal(t, int64(6), num)
}

// Once the context of a request written by WriteMessage is done, its transfer
// is removed, and a later 2.31 Continue gets no more blocks and is not passed
// on.
func TestWriteMessageDropsRequestTransferWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	u := startWrittenUpload(ctx, t, SZX16, 60)
	cancel()
	require.Eventually(t, func() bool { return !u.stored() }, time.Second, time.Millisecond)
	next, handled := u.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
	require.Nil(t, next)
	require.False(t, handled)
}

// A 2.31 Continue that races with the end of the context of the request
// either gets the next block before the transfer goes, or none.
func TestWriteMessageContextEndRacesWithContinue(t *testing.T) {
	for range 50 {
		ctx, cancel := context.WithCancel(context.Background())
		u := startWrittenUpload(ctx, t, SZX16, 60)
		var wg sync.WaitGroup
		wg.Add(2)
		var continued *pool.Message
		ack := block1Option(t, SZX16, 0, true)
		go func() {
			defer wg.Done()
			continued, _ = u.respond(t, codes.Continue, ack)
		}()
		go func() {
			defer wg.Done()
			cancel()
		}()
		wg.Wait()
		if continued != nil {
			_, num, _ := decodedBlock1(t, continued)
			require.Equal(t, int64(1), num)
		}
		require.Eventually(t, func() bool { return !u.stored() }, time.Second, time.Millisecond)
	}
}

// A 2.31 Continue that races with a final response ending the upload either
// gets its block before the transfer goes, or no block.
func TestWriteMessageFinalResponseRacesWithContinue(t *testing.T) {
	for range 50 {
		u := startWrittenUpload(context.Background(), t, SZX16, 60)
		ack := block1Option(t, SZX16, 0, true)
		var wg sync.WaitGroup
		wg.Add(2)
		var continued *pool.Message
		go func() {
			defer wg.Done()
			continued, _ = u.respond(t, codes.Continue, ack)
		}()
		go func() {
			defer wg.Done()
			_, _ = u.respond(t, codes.RequestEntityTooLarge)
		}()
		wg.Wait()
		if continued != nil {
			_, num, more := decodedBlock1(t, continued)
			require.Equal(t, int64(1), num)
			require.True(t, more)
		}
		require.False(t, u.stored())
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, 1, true))
		require.Nil(t, next)
	}
}

// A BERT block 0 that holds the whole body of a request does not announce
// more blocks (RFC 7959 section 2.2, RFC 8323 section 6), so the receiver
// handles it at once instead of rejecting a block with M set whose size is not
// a multiple of 1024. No transfer of it is kept.
func TestWriteMessageSendsWholeBodyInOneBERTBlock(t *testing.T) {
	const maxMessageSize = 2048
	for _, viaDo := range []bool{false, true} {
		name := "WriteMessage"
		if viaDo {
			name = "Do"
		}
		t.Run(name, func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			receiver := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			senderAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			receiverAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
			body := bytes.Repeat([]byte{'B'}, 1500)

			req := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetToken(message.Token{9, 9, 9, 9})
			require.NoError(t, req.SetPath("/bert"))
			req.SetBody(bytes.NewReader(body))

			var first *pool.Message
			capture := func(r *pool.Message) {
				first = sender.cc.AcquireMessage(context.Background())
				first.SetCode(r.Code())
				first.SetToken(r.Token())
				first.ResetOptionsTo(r.Options())
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				first.SetBody(bytes.NewReader(got))
			}
			if viaDo {
				_, err := sender.Do(req, SZXBERT, maxMessageSize, receiverAddr, func(r *pool.Message) (*pool.Message, error) {
					capture(r)
					return nil, context.Canceled
				})
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, sender.WriteMessage(req, SZXBERT, maxMessageSize, receiverAddr, func(r *pool.Message) error {
					capture(r)
					return nil
				}))
			}
			require.NotNil(t, first)
			defer sender.cc.ReleaseMessage(first)
			value, err := first.GetOptionUint32(message.Block1)
			require.NoError(t, err)
			_, num, more, err := DecodeBlockOption(value)
			require.NoError(t, err)
			require.Equal(t, int64(0), num)
			require.False(t, more, "a block holding the whole body must not set M")

			var handled [][]byte
			receiverResp := responsewriter.New(receiver.cc.AcquireMessage(context.Background()), receiver.cc)
			receiver.Handle(receiverResp, first, SZXBERT, maxMessageSize, senderAddr, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				handled = append(handled, got)
				require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok"))))
			})
			require.Equal(t, [][]byte{body}, handled)
			require.Equal(t, codes.Changed, receiverResp.Message().Code())

			// Nothing more is sent, so no transfer keeps the token, whatever
			// the response, e.g. one with Observe: a request with the same
			// token, such as the deregistration of an observation, is sent.
			require.Nil(t, sender.sendingMessagesCache.Load(tokenExchangeKey(first.Token())))
			_, err = sender.Do(req, SZXBERT, maxMessageSize, receiverAddr, func(*pool.Message) (*pool.Message, error) {
				return nil, context.Canceled
			})
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

// A request sent with Do continues with smaller blocks as one written by
// WriteMessage does.
func TestDoContinuesWithSmallerBlocks(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{7, 7})
	require.NoError(t, req.SetPath("/do"))
	req.SetBody(bytes.NewReader(make([]byte, 300)))
	_, err := sender.Do(req, SZX128, uint32(SZX1024.Size()), uploadReceiverAddr, func(first *pool.Message) (*pool.Message, error) {
		szx, num, _ := decodedBlock1(t, first)
		require.Equal(t, SZX128, szx)
		require.Equal(t, int64(0), num)
		resp := sender.cc.AcquireMessage(context.Background())
		defer sender.cc.ReleaseMessage(resp)
		resp.SetCode(codes.Continue)
		resp.SetToken(first.Token())
		resp.SetType(message.Acknowledgement)
		opt := block1Option(t, SZX32, 0, true)
		resp.AddOptionBytes(opt.ID, opt.Value)
		w := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
		orig := w.Message()
		sender.Handle(w, resp, SZX1024, uint32(SZX1024.Size()), uploadReceiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
		require.NotSame(t, orig, w.Message())
		szx, num, _ = decodedBlock1(t, w.Message())
		require.Equal(t, SZX32, szx)
		require.Equal(t, int64(4), num)
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

// failingOnceReader is a body whose next read fails once fail is set, and
// whose next seek fails once failSeek is set.
type failingOnceReader struct {
	*bytes.Reader
	fail     bool
	failSeek bool
}

func (r *failingOnceReader) Read(p []byte) (int, error) {
	if r.fail {
		r.fail = false
		return 0, errors.New("read failed")
	}
	return r.Reader.Read(p)
}

func (r *failingOnceReader) Seek(offset int64, whence int) (int64, error) {
	if r.failSeek {
		r.failSeek = false
		return 0, errors.New("seek failed")
	}
	return r.Reader.Seek(offset, whence)
}

// When the block after an acknowledged one cannot be prepared, the
// acknowledgement may be repeated to get it.
func TestWriteMessageRetriesBlockAfterFailedPreparation(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	body := &failingOnceReader{Reader: bytes.NewReader(make([]byte, 60))}
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{5, 6, 7, 8})
	require.NoError(t, req.SetPath("/retry"))
	req.SetBody(body)
	require.NoError(t, sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) error {
		return nil
	}))
	u := writtenUpload{sender: sender, token: req.Token()}

	body.fail = true
	next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
	require.Nil(t, next)
	next, _ = u.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
	require.NotNil(t, next, "a repeated acknowledgement must get the block that could not be prepared")
	_, num, _ := decodedBlock1(t, next)
	require.Equal(t, int64(1), num)
}

// When the size of the body is not known, a 2.xx response with Block1 does
// not end the upload: a repeated acknowledgement continues it.
func TestWriteMessageKeepsUploadWhenBodySizeFails(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	body := &failingOnceReader{Reader: bytes.NewReader(make([]byte, 60))}
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{5, 6, 7, 8})
	require.NoError(t, req.SetPath("/size"))
	req.SetBody(body)
	require.NoError(t, sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) error {
		return nil
	}))
	u := writtenUpload{sender: sender, token: req.Token()}

	body.failSeek = true
	next, _ := u.respond(t, codes.Changed, block1Option(t, SZX16, 0, false))
	require.Nil(t, next)
	require.True(t, u.stored(), "the upload must be kept when the body size is not known")
	next, _ = u.respond(t, codes.Changed, block1Option(t, SZX16, 0, false))
	require.NotNil(t, next)
	_, num, _ := decodedBlock1(t, next)
	require.Equal(t, int64(1), num)
}

// A transfer removed before its context is bound registers no function for
// its context, so it is not kept until the context ends.
func TestWriteMessageBindsNoContextToRemovedTransfer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	u := startWrittenUpload(ctx, t, SZX16, 60)
	el := u.sender.sendingMessagesCache.Load(tokenExchangeKey(u.token))
	require.NotNil(t, el)
	require.NotNil(t, el.Data().stopContext.Load())
	u.sender.deleteSendingMessage(tokenExchangeKey(u.token))
	require.Same(t, stopContextRemoved, el.Data().stopContext.Load())
	u.sender.bindWrittenRequest(tokenExchangeKey(u.token), el)
	require.Same(t, stopContextRemoved, el.Data().stopContext.Load())
}

// doUpload sends a POST with uploadBody(size) in blocks
// of szx with Do, and runs steps with the upload while Do waits.
func doUpload(t *testing.T, szx SZX, size int, maxMessageSize uint32, steps func(u writtenUpload)) {
	t.Helper()
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{7, 7})
	require.NoError(t, req.SetPath("/do"))
	req.SetBody(bytes.NewReader(uploadBody(size)))
	_, err := sender.Do(req, szx, maxMessageSize, uploadReceiverAddr, func(first *pool.Message) (*pool.Message, error) {
		steps(writtenUpload{sender: sender, token: first.Token(), first: first})
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

// uploadWith runs steps with an upload of size bytes in blocks of szx, written
// with WriteMessage and sent with Do.
func uploadWith(t *testing.T, szx SZX, size int, maxMessageSize uint32, steps func(t *testing.T, u writtenUpload)) {
	t.Run("WriteMessage", func(t *testing.T) {
		sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
		req := sender.cc.AcquireMessage(context.Background())
		defer sender.cc.ReleaseMessage(req)
		req.SetCode(codes.POST)
		req.SetToken(message.Token{5, 6, 7, 8})
		require.NoError(t, req.SetPath("/w"))
		req.SetBody(bytes.NewReader(uploadBody(size)))
		var first *pool.Message
		require.NoError(t, sender.WriteMessage(req, szx, maxMessageSize, uploadReceiverAddr, func(r *pool.Message) error {
			first = r
			return nil
		}))
		steps(t, writtenUpload{sender: sender, token: req.Token(), first: first})
	})
	t.Run("Do", func(t *testing.T) {
		doUpload(t, szx, size, maxMessageSize, func(u writtenUpload) { steps(t, u) })
	})
}

// An acknowledgement of a block not sent yet gets no block and leaves the
// upload where it is: the next block follows the bytes actually sent.
func TestUploadIgnoresAcknowledgementOfBlockNotSent(t *testing.T) {
	uploadWith(t, SZX16, 60, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, 2, true))
		require.Nil(t, next)
		next, handled := u.respond(t, codes.Changed, block1Option(t, SZX16, 2, true))
		require.Nil(t, next)
		require.False(t, handled)
		require.True(t, u.stored())
		next, _ = u.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
		require.NotNil(t, next)
		_, num, _ := decodedBlock1(t, next)
		require.Equal(t, int64(1), num)
	})
}

// A 2.xx response with the Block1 option of a block before the last one asks
// for the next block, also of a request sent with Do, and is not passed on.
func TestDoContinuesOnSuccessWithBlock1(t *testing.T) {
	doUpload(t, SZX16, 60, uint32(SZX1024.Size()), func(u writtenUpload) {
		next, handled := u.respond(t, codes.Changed, block1Option(t, SZX16, 0, false))
		require.NotNil(t, next, "the next block must be sent")
		require.False(t, handled)
		_, num, more := decodedBlock1(t, next)
		require.Equal(t, int64(1), num)
		require.True(t, more)
		// The response to the last block is the final one.
		_, _ = u.respond(t, codes.Continue, block1Option(t, SZX16, 1, true))
		_, _ = u.respond(t, codes.Continue, block1Option(t, SZX16, 2, true))
		next, handled = u.respond(t, codes.Changed, block1Option(t, SZX16, 3, false))
		require.Nil(t, next)
		require.True(t, handled)
	})
}

// A BERT block holds the bytes that fitted in a message when it was sent; the
// next block follows them also when the message size, or the block size,
// became smaller since (RFC 8323 section 5.3.1).
func TestUploadContinuesAfterBERTBlock(t *testing.T) {
	const (
		firstBlock     = 2048
		maxMessageSize = firstBlock + 128
	)
	for _, tt := range []struct {
		name    string
		ack     SZX
		wantSZX SZX
		wantNum int64
	}{
		{name: "BERT", ack: SZXBERT, wantSZX: SZX1024, wantNum: 2},
		{name: "512", ack: SZX512, wantSZX: SZX512, wantNum: 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			uploadWith(t, SZXBERT, 5000, maxMessageSize, func(t *testing.T, u writtenUpload) {
				got, err := u.first.ReadBody()
				require.NoError(t, err)
				require.Len(t, got, firstBlock)
				// respond handles the acknowledgement with a message size of
				// 1024.
				next, _ := u.respond(t, codes.Continue, block1Option(t, tt.ack, 0, true))
				require.NotNil(t, next)
				szx, num, more := decodedBlock1(t, next)
				require.Equal(t, tt.wantSZX, szx)
				require.Equal(t, tt.wantNum, num)
				require.True(t, more)
				got, err = next.ReadBody()
				require.NoError(t, err)
				require.Equal(t, uploadBody(5000)[firstBlock:firstBlock+int(tt.wantSZX.Size())], got)
			})
		})
	}
}

// BERT blocks leave room for the header, the token and the options, also those
// that block-wise adds, so no message is larger than the message size (RFC 8323
// section 5.3.1).
func TestBERTBlocksFitInMessageSize(t *testing.T) {
	const maxMessageSize = 2048
	for _, size := range []int{1500, 1950, 2020, 2024, 2048, 3000, 5000} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			uploadWith(t, SZXBERT, size, maxMessageSize, func(t *testing.T, u writtenUpload) {
				var got []byte
				for block := u.first; ; {
					encoded, err := block.MarshalWithEncoder(coder.DefaultCoder)
					require.NoError(t, err)
					require.LessOrEqual(t, len(encoded)+addedProtectionOverhead, maxMessageSize)
					body, err := block.ReadBody()
					require.NoError(t, err)
					if !block.HasOption(message.Block1) {
						got = body
						break
					}
					_, num, more := decodedBlock1(t, block)
					require.Equal(t, int64(len(got)), num*SZXBERT.Size())
					got = append(got, body...)
					if !more {
						break
					}
					block, _ = u.respondWithin(t, SZXBERT, maxMessageSize, codes.Continue, block1Option(t, SZXBERT, num, true))
					require.NotNil(t, block)
				}
				require.Len(t, got, size)
				require.True(t, bytes.Equal(uploadBody(size), got))
			})
		})
	}
}

// A request in one block gets no Request-Tag when it would be larger than the
// message size with it.
func TestRequestTagFitsInMessageSize(t *testing.T) {
	size := func(t *testing.T, r *pool.Message) int {
		encoded, err := r.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		return len(encoded)
	}
	for _, tt := range []struct {
		maxMessageSize uint32
		tagged         bool
	}{{1040, false}, {1060, false}, {1200, true}} {
		t.Run(strconv.Itoa(int(tt.maxMessageSize)), func(t *testing.T) {
			doUpload(t, SZX1024, 1024, tt.maxMessageSize, func(u writtenUpload) {
				require.False(t, u.first.HasOption(message.Block1))
				require.Equal(t, tt.tagged, u.first.HasOption(message.RequestTag))
				require.LessOrEqual(t, size(t, u.first), int(tt.maxMessageSize))
			})
		})
	}
}

// A request that carries the OSCORE option, as with outer block-wise, is
// ended by a protected final response or an unprotected OSCORE processing
// error, but not by another unprotected response. One without it is ended by
// any final response.
func TestUploadEndsOnFinalResponseByProtection(t *testing.T) {
	oscoreOption := func(value ...byte) message.Option {
		return message.Option{ID: message.OSCORE, Value: value}
	}
	tests := []struct {
		name      string
		protected bool
		code      codes.Code
		opts      []message.Option
		wantEnded bool
	}{
		{name: "protected upload, protected 2.04", protected: true, code: codes.Changed, opts: []message.Option{oscoreOption()}, wantEnded: true},
		{name: "protected upload, protected 4.13", protected: true, code: codes.RequestEntityTooLarge, opts: []message.Option{oscoreOption()}, wantEnded: true},
		{name: "protected upload, unprotected 4.13", protected: true, code: codes.RequestEntityTooLarge},
		{name: "protected upload, unprotected 2.04", protected: true, code: codes.Changed},
		{name: "protected upload, unprotected 4.01", protected: true, code: codes.Unauthorized, wantEnded: true},
		// The transport, which verifies responses after block-wise, refuses
		// these; an unprotected 4.08 or 4.13 of the block-wise layer of the
		// server thus leaves the upload until its context is done.
		{name: "protected upload, unprotected 4.04", protected: true, code: codes.NotFound},
		{name: "unprotected upload, unprotected 4.13", code: codes.RequestEntityTooLarge, wantEnded: true},
		{name: "unprotected upload, protected 4.13", code: codes.RequestEntityTooLarge, opts: []message.Option{oscoreOption()}, wantEnded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			req := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetToken(message.Token{5, 6, 7, 8})
			require.NoError(t, req.SetPath("/p"))
			if tt.protected {
				// The sender ID of the request, which its responses do not
				// carry (RFC 8613 section 6.1).
				req.AddOptionBytes(message.OSCORE, []byte{0x09, 0x01, 0x42})
			}
			req.SetBody(bytes.NewReader(make([]byte, 60)))
			require.NoError(t, sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) error {
				return nil
			}))
			u := writtenUpload{sender: sender, token: req.Token()}
			next, handled := u.respond(t, tt.code, tt.opts...)
			require.Nil(t, next)
			require.Equal(t, !tt.wantEnded, u.stored())
			// Whether the upload ends or not, the response is passed on, to
			// be verified by the transport.
			require.True(t, handled)
		})
	}
}

// A request whose body fits in one block is not uploaded in blocks.
func TestDoSingleBlockIsNotUploadedInBlocks(t *testing.T) {
	doUpload(t, SZX64, 60, uint32(SZX1024.Size()), func(u writtenUpload) {
		require.False(t, u.first.HasOption(message.Block1))
		el := u.sender.sendingMessagesCache.Load(tokenExchangeKey(u.token))
		require.NotNil(t, el)
		el.Data().mutex.Lock()
		defer el.Data().mutex.Unlock()
		require.False(t, el.Data().block1.set)
	})
}

// A BERT block that holds the whole body of a request sent with Do is no
// upload: the final response, with any Block1 option, reaches Do.
func TestDoBERTSingleBlockDeliversFinalResponse(t *testing.T) {
	for _, ack := range []struct {
		szx SZX
		num int64
	}{{SZXBERT, 0}, {SZXBERT, 1}, {SZX512, 0}, {SZX512, 2}} {
		t.Run(fmt.Sprintf("SZX%d/%d", ack.szx, ack.num), func(t *testing.T) {
			doUpload(t, SZXBERT, 1500, 2048, func(u writtenUpload) {
				_, _, more := decodedBlock1(t, u.first)
				require.False(t, more)
				next, handled := u.respond(t, codes.Changed, block1Option(t, ack.szx, ack.num, false))
				require.Nil(t, next)
				require.True(t, handled, "the final response must reach Do")
			})
		})
	}
}

// Once the last block was sent, a 2.xx response with Block1 is final whatever
// its number, e.g. a BERT peer numbers the last 1024 bytes it got.
func TestUploadEndsOnFinalResponseAfterLastBlock(t *testing.T) {
	uploadWith(t, SZX16, 60, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		for num := range int64(3) {
			next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, num, true))
			require.NotNil(t, next)
		}
		next, handled := u.respond(t, codes.Changed, block1Option(t, SZX16, 5, false))
		require.Nil(t, next)
		require.True(t, handled, "the final response must reach the application")
	})
}

// A peer that asks for smaller blocks may number the acknowledged block by
// its start in the smaller size: 2/1/128 acknowledged with 8/1/32 is followed
// by 12/1/32.
func TestUploadContinuesWhenSmallerAcknowledgementCountsStart(t *testing.T) {
	uploadWith(t, SZX128, 600, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		for num := range int64(2) {
			next, _ := u.respond(t, codes.Continue, block1Option(t, SZX128, num, true))
			require.NotNil(t, next)
		}
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX32, 8, true))
		require.NotNil(t, next)
		szx, num, _ := decodedBlock1(t, next)
		require.Equal(t, SZX32, szx)
		require.Equal(t, int64(12), num)
	})
}

// The transfer of a request written with WriteMessage stays after its last
// block was sent, so a repeated acknowledgement of the block before, e.g.
// after the last block was lost, gets it again. The final response, also one
// with Observe that answers a registration, ends it.
func TestWriteMessageKeepsTransferUntilFinalResponse(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(map[bool]string{false: "without Observe", true: "with Observe"}[observe], func(t *testing.T) {
			u := startWrittenUpload(context.Background(), t, SZX16, 60)
			for num := range int64(3) {
				next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, num, true))
				require.NotNil(t, next)
			}
			require.True(t, u.stored(), "the transfer must stay until the final response")
			next, _ := u.respondWithType(t, message.Confirmable, codes.Continue, block1Option(t, SZX16, 2, true))
			require.NotNil(t, next, "the lost last block must be sent again")
			_, num, more := decodedBlock1(t, next)
			require.Equal(t, int64(3), num)
			require.False(t, more)
			var opts []message.Option
			if observe {
				opts = append(opts, message.Option{ID: message.Observe, Value: []byte{2}})
			}
			_, handled := u.respond(t, codes.Content, opts...)
			require.True(t, handled)
			require.False(t, u.stored())
		})
	}
}

// A repeated acknowledgement of the block before the last one may ask for
// smaller blocks: the last block is sent again, in the smaller size.
func TestUploadResendsLastBlockOnSmallerRepeatedAcknowledgement(t *testing.T) {
	uploadWith(t, SZX128, 600, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX128, 0, true))
		require.NotNil(t, next)
		_, num, _ := decodedBlock1(t, next)
		require.Equal(t, int64(1), num)
		for _, ack := range []message.Option{
			block1Option(t, SZX32, 0, true), // numbered in the size sent
			block1Option(t, SZX32, 3, true), // by its last unit of 32 bytes
		} {
			next, _ = u.respondWithType(t, message.NonConfirmable, codes.Continue, ack)
			require.NotNil(t, next, "the last block must be sent again")
			szx, num, _ := decodedBlock1(t, next)
			require.Equal(t, SZX32, szx)
			require.Equal(t, int64(4), num)
			got, err := next.ReadBody()
			require.NoError(t, err)
			require.Equal(t, byte(128), got[0])
		}
	})
}

// A duplicate ACK message, which matches no outstanding message, sends
// nothing, also with a 2.xx response of a peer that processes the blocks one
// by one: the block after the one it acknowledges is Confirmable, so the
// transport retransmits it. The next ACK continues the upload.
func TestUploadIgnoresDuplicateACK(t *testing.T) {
	uploadWith(t, SZX128, 600, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		for num := range int64(4) {
			ack := block1Option(t, SZX128, num, true)
			next, _ := u.respond(t, codes.Continue, ack)
			require.NotNil(t, next)
			_, got, _ := decodedBlock1(t, next)
			require.Equal(t, num+1, got)
			for _, code := range []codes.Code{codes.Continue, codes.Changed} {
				next, handled := u.respond(t, code, ack)
				require.Nil(t, next, "a duplicate ACK must not send block %d again", num+1)
				require.False(t, handled)
			}
		}
	})
}

// A Block1 acknowledgement is of a whole block: one numbered by the start of
// the block in a smaller size, 2/1/32 for 1/1/64, acknowledges all of it, and
// the next block follows its 64 bytes.
func TestUploadAcknowledgementIsOfWholeBlock(t *testing.T) {
	uploadWith(t, SZX64, 300, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX64, 0, true))
		require.NotNil(t, next)
		next, _ = u.respond(t, codes.Continue, block1Option(t, SZX32, 2, true))
		require.NotNil(t, next)
		szx, num, _ := decodedBlock1(t, next)
		require.Equal(t, SZX32, szx)
		require.Equal(t, int64(4), num)
		got, err := next.ReadBody()
		require.NoError(t, err)
		require.Equal(t, byte(128), got[0])
	})
}

// Once the last block was sent, a 2.xx response with Block1 is final also
// when it numbers the block in a smaller size or by its last BERT unit.
func TestUploadEndsOnRenumberedFinalResponse(t *testing.T) {
	t.Run("smaller size", func(t *testing.T) {
		uploadWith(t, SZX128, 300, uint32(SZX1024.Size()), func(t *testing.T, u writtenUpload) {
			for num := range int64(2) {
				next, _ := u.respond(t, codes.Continue, block1Option(t, SZX128, num, true))
				require.NotNil(t, next)
			}
			// The last block, 2/0/128, numbered by its start in 32 bytes.
			next, handled := u.respond(t, codes.Changed, block1Option(t, SZX32, 8, false))
			require.Nil(t, next)
			require.True(t, handled, "the final response must reach the application")
		})
	})
	t.Run("BERT", func(t *testing.T) {
		uploadWith(t, SZXBERT, 3000, 2048+128, func(t *testing.T, u writtenUpload) {
			// respond handles the acknowledgement with a message size of
			// 1024: the last block holds the bytes [2048, 3000).
			next, _ := u.respond(t, codes.Continue, block1Option(t, SZXBERT, 0, true))
			require.NotNil(t, next)
			_, _, more := decodedBlock1(t, next)
			require.False(t, more)
			next, handled := u.respond(t, codes.Changed, block1Option(t, SZXBERT, 2, false))
			require.Nil(t, next)
			require.True(t, handled, "the final response must reach the application")
		})
	})
}

// A request written with WriteMessage replaces the transfer stored under its
// key of one whose last block was sent and that got no response: here both
// are written without a token, so their key is that of the peer. One still
// sending blocks is kept.
func TestWriteMessageReplacesFinishedUploadUnderSameKey(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	write := func() (writtenUpload, error) {
		req := sender.cc.AcquireMessage(context.Background())
		t.Cleanup(func() { sender.cc.ReleaseMessage(req) })
		req.SetCode(codes.POST)
		req.SetType(message.NonConfirmable)
		require.NoError(t, req.SetPath("/tokenless"))
		require.Empty(t, req.Token())
		req.SetBody(bytes.NewReader(make([]byte, 60)))
		err := sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) error {
			return nil
		})
		return writtenUpload{sender: sender}, err
	}
	u, err := write()
	require.NoError(t, err)
	_, err = write()
	require.Error(t, err, "an upload still sending blocks must be kept")
	for num := range int64(3) {
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, num, true))
		require.NotNil(t, next)
	}
	// The last block was sent, and no response comes.
	u2, err := write()
	require.NoError(t, err)
	next, _ := u2.respond(t, codes.Continue, block1Option(t, SZX16, 0, true))
	require.NotNil(t, next)
	_, num, _ := decodedBlock1(t, next)
	require.Equal(t, int64(1), num)
}

// A request sent with Do replaces the transfer of a request written with
// WriteMessage with the same token whose last block was sent, e.g. the
// deregistration of an observation whose registration got no response yet.
func TestDoReplacesFinishedWrittenUpload(t *testing.T) {
	u := startWrittenUpload(context.Background(), t, SZX16, 60)
	for num := range int64(3) {
		next, _ := u.respond(t, codes.Continue, block1Option(t, SZX16, num, true))
		require.NotNil(t, next)
	}
	req := u.sender.cc.AcquireMessage(context.Background())
	defer u.sender.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetToken(u.token)
	require.NoError(t, req.SetPath("/obs"))
	req.SetBody(bytes.NewReader(make([]byte, 60)))
	_, err := u.sender.Do(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) (*pool.Message, error) {
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

// A GET or DELETE whose body does not fit in one block is refused, by
// WriteMessage as by Do: Block1 is for methods with a body. One that fits is
// sent as it is.
func TestWriteMessageRefusesBodyInBlocksForMethodWithoutBody(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.DELETE} {
		t.Run(code.String(), func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			send := func(size int, viaDo bool) (*pool.Message, error) {
				req := sender.cc.AcquireMessage(context.Background())
				defer sender.cc.ReleaseMessage(req)
				req.SetCode(code)
				req.SetToken(message.Token{3, 3})
				require.NoError(t, req.SetPath("/m"))
				req.SetBody(bytes.NewReader(make([]byte, size)))
				var written *pool.Message
				if viaDo {
					_, err := sender.Do(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(r *pool.Message) (*pool.Message, error) {
						written = r
						return nil, context.Canceled
					})
					return written, err
				}
				err := sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(r *pool.Message) error {
					written = r
					return nil
				})
				return written, err
			}
			for _, viaDo := range []bool{false, true} {
				written, err := send(60, viaDo)
				require.ErrorContains(t, err, "unsupported command")
				require.Nil(t, written)
				written, err = send(16, viaDo)
				if viaDo {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
				}
				require.NotNil(t, written)
				require.False(t, written.HasOption(message.Block1))
				require.False(t, written.HasOption(message.Block2))
			}
			require.Nil(t, sender.sendingMessagesCache.Load(tokenExchangeKey(message.Token{3, 3})))
		})
	}
}

// A GET or DELETE whose body fits in one BERT message is sent as it is, by
// WriteMessage as by Do; one that does not is refused by both.
func TestMethodWithoutBodyFitsInOneBERTMessage(t *testing.T) {
	const maxMessageSize = 2048
	for _, code := range []codes.Code{codes.GET, codes.DELETE} {
		for _, viaDo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/Do=%v", code, viaDo), func(t *testing.T) {
				sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
				// send returns the size of the body sent and whether it was
				// sent in blocks, or the error.
				send := func(size int) (int64, bool, error) {
					req := sender.cc.AcquireMessage(context.Background())
					defer sender.cc.ReleaseMessage(req)
					req.SetCode(code)
					req.SetToken(message.Token{4, 4})
					require.NoError(t, req.SetPath("/m"))
					req.SetBody(bytes.NewReader(make([]byte, size)))
					sent, inBlocks := int64(-1), false
					capture := func(r *pool.Message) {
						var err error
						sent, err = r.BodySize()
						require.NoError(t, err)
						inBlocks = r.HasOption(message.Block1) || r.HasOption(message.Block2)
					}
					if viaDo {
						_, err := sender.Do(req, SZXBERT, maxMessageSize, uploadReceiverAddr, func(r *pool.Message) (*pool.Message, error) {
							capture(r)
							return nil, context.Canceled
						})
						if errors.Is(err, context.Canceled) {
							err = nil
						}
						return sent, inBlocks, err
					}
					err := sender.WriteMessage(req, SZXBERT, maxMessageSize, uploadReceiverAddr, func(r *pool.Message) error {
						capture(r)
						return nil
					})
					return sent, inBlocks, err
				}
				sent, inBlocks, err := send(1500)
				require.NoError(t, err)
				require.Equal(t, int64(1500), sent)
				require.False(t, inBlocks)
				sent, _, err = send(3000)
				require.ErrorContains(t, err, "unsupported command")
				require.Equal(t, int64(-1), sent, "nothing must be sent")
			})
		}
	}
}
