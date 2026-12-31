package blockwise

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// testACK is an ACK with one block option.
type testACK struct {
	messageID int32
	// matched tells whether it matches an outstanding message.
	matched bool
	code    codes.Code
	option  message.OptionID
	num     int64
	more    bool
	body    []byte
	// edit, when set, changes the message before it is handled.
	edit func(*pool.Message)
}

// handleACK handles ack at sender, and returns the request sent next, or nil,
// and the response the application got, or nil.
func handleACK(t *testing.T, sender *BlockWise[*testClient], ack testACK) (*pool.Message, []byte) {
	t.Helper()
	resp := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(resp)
	resp.SetCode(ack.code)
	resp.SetToken(message.Token{7, 7})
	resp.SetType(message.Acknowledgement)
	resp.SetMessageID(ack.messageID)
	resp.SetMatchedByMessageID(ack.matched)
	block, err := EncodeBlockOption(SZX16, ack.num, ack.more)
	require.NoError(t, err)
	resp.SetOptionUint32(ack.option, block)
	if ack.body != nil {
		resp.SetBody(bytes.NewReader(ack.body))
	}
	if ack.edit != nil {
		ack.edit(resp)
	}
	w := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
	orig := w.Message()
	var got []byte
	sender.Handle(w, resp, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		var errR error
		got, errR = r.ReadBody()
		require.NoError(t, errR)
	})
	if w.Message() == orig {
		return nil, got
	}
	return w.Message(), got
}

// Messages may be handled concurrently, so a duplicate ACK, which matches no
// outstanding message, may be handled before the ACK that it repeats. The
// latter then sends no block again, and does not start the transfer again.
func TestDuplicateACKHandledBeforeMatchedACK(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Errorf("unexpected error: %v", err) }, nil)
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{7, 7})
	require.NoError(t, req.SetPath("/a"))
	req.SetBody(bytes.NewReader(make([]byte, 32)))
	_, err := sender.Do(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) (*pool.Message, error) {
		// requireOnce checks that only the first of the two copies gets a
		// request, for the block num, or the application a response.
		requireOnce := func(ack testACK, next message.OptionID, response []byte) {
			msg, got := handleACK(t, sender, ack)
			require.Equal(t, response, got)
			if response == nil {
				require.NotNil(t, msg)
				value, errB := msg.GetOptionUint32(next)
				require.NoError(t, errB)
				_, nextNum, _, errB := DecodeBlockOption(value)
				require.NoError(t, errB)
				require.Equal(t, ack.num+1, nextNum)
			}
			ack.matched = true
			msg, got = handleACK(t, sender, ack)
			require.Nil(t, msg, "ACK %d was handled twice", ack.messageID)
			require.Nil(t, got)
		}
		first, last := bytes.Repeat([]byte{'a'}, 16), bytes.Repeat([]byte{'b'}, 16)
		requireOnce(testACK{messageID: 1, code: codes.Continue, option: message.Block1, more: true}, message.Block1, nil)
		requireOnce(testACK{messageID: 2, code: codes.Changed, option: message.Block2, more: true, body: first}, message.Block2, nil)
		requireOnce(testACK{messageID: 3, code: codes.Changed, option: message.Block2, num: 1, body: last}, message.Block2, append(first, last...))
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

// doGet runs handle while a GET sent with Do waits for its response.
func doGet(t *testing.T, sender *BlockWise[*testClient], handle func()) {
	t.Helper()
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{7, 7})
	require.NoError(t, req.SetPath("/a"))
	_, err := sender.Do(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) (*pool.Message, error) {
		handle()
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

func newDuplicateACKSender(t *testing.T) *BlockWise[*testClient] {
	t.Helper()
	return New(newTestClient(), time.Minute, func(err error) { t.Errorf("unexpected error: %v", err) }, nil)
}

// An ACK may be handled after its duplicate and after the ACK of the next
// block: it is still known.
func TestDuplicateACKHandledBeforeLaterACK(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	doGet(t, sender, func() {
		for messageID := range int32(3) {
			next, _ := handleACK(t, sender, testACK{messageID: messageID, code: codes.Content, option: message.Block2, num: int64(messageID), more: true, body: body})
			require.NotNil(t, next)
		}
		for messageID := range int32(3) {
			next, _ := handleACK(t, sender, testACK{messageID: messageID, matched: true, code: codes.Content, option: message.Block2, num: int64(messageID), more: true, body: body})
			require.Nil(t, next, "ACK %d was handled twice", messageID)
		}
	})
}

// A copy of an ACK with a later block that is dropped, as there is no transfer
// any more, does not hide the ACK that it repeats: that one starts the transfer
// again, and nothing else would. A copy handled after it changes nothing.
func TestDroppedCopyDoesNotHideACKWithoutTransfer(t *testing.T) {
	sender := newDuplicateACKSender(t)
	doGet(t, sender, func() {
		ack := testACK{messageID: 1, code: codes.Content, option: message.Block2, num: 1, more: true, body: make([]byte, 16)}
		for _, matched := range []bool{false, true, false} {
			ack.matched = matched
			next, got := handleACK(t, sender, ack)
			require.Equal(t, matched, next != nil)
			require.Nil(t, got)
		}
	})
}

// The same when both are handled at once: exactly one of them starts the
// transfer again.
func TestDroppedCopyHandledWithACKWithoutTransfer(t *testing.T) {
	for range 200 {
		sender := newDuplicateACKSender(t)
		doGet(t, sender, func() {
			var wg sync.WaitGroup
			var requests atomic.Int32
			for _, matched := range []bool{false, true} {
				wg.Go(func() {
					ack := testACK{messageID: 1, matched: matched, code: codes.Content, option: message.Block2, num: 1, more: true, body: make([]byte, 16)}
					if next, _ := handleACK(t, sender, ack); next != nil {
						requests.Add(1)
					}
				})
			}
			wg.Wait()
			require.Equal(t, int32(1), requests.Load())
		})
	}
}

// A message ID that is used again belongs to another message: its ACK matches
// that one, as the ACK before matched its own, so it is no duplicate.
func TestACKWithReusedMessageIDIsHandled(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	for range 2 {
		doGet(t, sender, func() {
			next, _ := handleACK(t, sender, testACK{messageID: 1, matched: true, code: codes.Content, option: message.Block2, more: true, body: body})
			require.NotNil(t, next)
			next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body})
			require.Nil(t, next)
		})
	}
}

// A response that OSCORE has not verified yet does not make the authentic one
// with the same message ID a duplicate, and a copy of the latter is one.
func TestUnverifiedACKDoesNotHideAuthenticOne(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { require.ErrorIs(t, err, ErrRequestEntityTooLarge) }, nil)
	sender.SetMaxReceiveResponseBodySize(1024)
	body := make([]byte, 16)
	unverified := func(r *pool.Message) { r.SetContext(unverifiedresponse.With(r.Context())) }
	doGet(t, sender, func() {
		next, _ := handleACK(t, sender, testACK{messageID: 1, matched: true, code: codes.Content, option: message.Block2, more: true, body: body, edit: func(r *pool.Message) {
			unverified(r)
			r.SetOptionUint32(message.Size2, 4096)
		}})
		require.Nil(t, next)
		next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: unverified})
		require.NotNil(t, next, "the authentic response was dropped")
		next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: unverified})
		require.Nil(t, next)
		// Another payload is another message.
		other := bytes.Repeat([]byte{1}, 16)
		require.False(t, repeats(sender, message.Token{7, 7}, message.Block2, other, unverified))
		require.True(t, repeats(sender, message.Token{7, 7}, message.Block2, body, unverified))
	})
}

// An ACK whose block is not stored, as the receive cache is full, requests no
// block. A copy of it that comes once there is room does, and only once.
func TestCopyOfACKNotStoredIsHandled(t *testing.T) {
	for name, edit := range map[string]func(*pool.Message){
		"verified":   func(*pool.Message) {},
		"unverified": func(r *pool.Message) { r.SetContext(unverifiedresponse.With(r.Context())) },
		"notification": func(r *pool.Message) {
			r.SetObserve(1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			full := 0
			sender := New(newTestClient(), time.Minute, func(err error) {
				require.ErrorIs(t, err, errReceivingMessagesCacheFull)
				full++
			}, nil)
			sender.SetReceivingMessagesCacheMaxEntries(1)
			other := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(other)
			other.SetToken(message.Token{1})
			key := tokenExchangeKey(other.Token())
			_, closeFn, err := sender.getCachedReceivedMessage(nil, other, receivedBlock{exchangeKey: key}, time.Now().Add(time.Hour))
			require.NoError(t, err)
			closeFn()

			body := make([]byte, 16)
			doGet(t, sender, func() {
				next, _ := handleACK(t, sender, testACK{messageID: 1, matched: true, code: codes.Content, option: message.Block2, more: true, body: body, edit: edit})
				require.Nil(t, next)
				require.Equal(t, 1, full)
				sender.receivingMessagesCache.Delete(key)
				next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: edit})
				require.NotNil(t, next, "the copy was dropped")
				next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: edit})
				require.Nil(t, next, "the second copy requested a block")
			})
			require.Equal(t, 1, full)
		})
	}
}

// The same when the continuation of a notification is not stored, as the
// sending cache is full. The notification is then dropped without an error.
func TestCopyOfACKOfDroppedNotificationIsHandled(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	observe := func(r *pool.Message) { r.SetObserve(1) }
	sender.SetSendingMessagesCacheMaxEntries(1)
	fillSendingMessagesCache(t, sender, testKey(1))
	doGet(t, sender, func() {
		next, _ := handleACK(t, sender, testACK{messageID: 1, matched: true, code: codes.Content, option: message.Block2, more: true, body: body, edit: observe})
		require.Nil(t, next)
		sender.SetSendingMessagesCacheMaxEntries(2)
		next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: observe})
		require.NotNil(t, next, "the copy was dropped")
		next, _ = handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, more: true, body: body, edit: observe})
		require.Nil(t, next, "the second copy requested a block")
	})
}

// repeats reports whether an ACK with message ID 1 and block 0 of blockType
// repeats one that sender handled.
func repeats(sender *BlockWise[*testClient], token message.Token, blockType message.OptionID, body []byte, edit ...func(*pool.Message)) bool {
	r := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(r)
	r.SetCode(codes.Content)
	r.SetType(message.Acknowledgement)
	r.SetMessageID(1)
	r.SetToken(token)
	block, err := EncodeBlockOption(SZX16, 0, true)
	if err != nil {
		return false
	}
	r.SetOptionUint32(message.Block2, block)
	r.SetBody(bytes.NewReader(body))
	for _, f := range edit {
		f(r)
	}
	received := receivedBlock{blockType: blockType}
	received.ack = sender.receivedACKOf(r, nil, received)
	return sender.repeatsHandledACK(r, received)
}

// The memory of handled ACKs is bounded. A late copy of one that it no longer
// holds matches no message and brings no new block, so it is dropped too, in
// the transfer and once that has ended.
func TestDuplicateOfForgottenACKIsDropped(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	const last = maxHandledLaterBlocks + 6
	doGet(t, sender, func() {
		for messageID := range int32(last) {
			next, _ := handleACK(t, sender, testACK{messageID: messageID, matched: true, code: codes.Content, option: message.Block2, num: int64(messageID), more: true, body: body})
			require.NotNil(t, next)
		}
		require.Len(t, sender.handledLaterBlocks.acks, maxHandledLaterBlocks)
		next, _ := handleACK(t, sender, testACK{messageID: 1, code: codes.Content, option: message.Block2, num: 1, more: true, body: body})
		require.Nil(t, next, "a late copy requested a block")
		next, got := handleACK(t, sender, testACK{messageID: last, matched: true, code: codes.Content, option: message.Block2, num: last, body: body})
		require.Nil(t, next)
		require.Len(t, got, 16*(last+1))
		next, _ = handleACK(t, sender, testACK{messageID: 2, code: codes.Content, option: message.Block2, num: 2, more: true, body: body})
		require.Nil(t, next, "a late copy started the ended transfer again")
	})
}

// The transfer may have started again for a newer representation that has fewer
// blocks so far than the number of the late copy: the copy, of the older one,
// does not end it.
func TestDuplicateOfForgottenACKKeepsNewerRepresentation(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	etag := func(value byte) func(*pool.Message) {
		return func(r *pool.Message) { require.NoError(t, r.SetETag([]byte{value})) }
	}
	const changed = maxHandledLaterBlocks + 6
	doGet(t, sender, func() {
		for messageID := range int32(changed) {
			next, _ := handleACK(t, sender, testACK{messageID: messageID, matched: true, code: codes.Content, option: message.Block2, num: int64(messageID), more: true, body: body, edit: etag(1)})
			require.NotNil(t, next)
		}
		next, _ := handleACK(t, sender, testACK{messageID: changed, matched: true, code: codes.Content, option: message.Block2, num: changed, more: true, body: body, edit: etag(2)})
		require.NotNil(t, next, "block 0 of the newer representation is requested")
		for num := range int32(2) {
			next, _ = handleACK(t, sender, testACK{messageID: changed + 1 + num, matched: true, code: codes.Content, option: message.Block2, num: int64(num), more: true, body: body, edit: etag(2)})
			require.NotNil(t, next)
		}
		next, _ = handleACK(t, sender, testACK{messageID: 4, code: codes.Content, option: message.Block2, num: 4, more: true, body: body, edit: etag(1)})
		require.Nil(t, next, "a late copy requested a block")
		_, got := handleACK(t, sender, testACK{messageID: changed + 3, matched: true, code: codes.Content, option: message.Block2, num: 2, body: body, edit: etag(2)})
		require.Len(t, got, 16*3)
	})
}

// count returns how many of the ACKs that h holds have identity.
func (h *handledACKs) count(identity ackIdentity) int {
	n := 0
	for _, a := range h.acks {
		if a.identity == identity {
			n++
		}
	}
	return n
}

// Only a copy of an ACK that is still held is repeated, and a message ID is
// used again once two ACKs with it matched, also when a copy came first, or
// once EXCHANGE_LIFETIME has passed.
func TestHandledACKs(t *testing.T) {
	const limit = 4
	now := time.Now()
	id := func(messageID int32) ackIdentity { return ackIdentity{token: "a", messageID: messageID} }
	h := handledACKs{limit: limit}
	require.False(t, h.repeated(id(0), false, now))
	require.True(t, h.repeated(id(0), true, now), "the ACK that its copy came before")
	require.False(t, h.repeated(id(0), true, now), "the message ID used again")
	require.True(t, h.repeated(id(0), false, now.Add(handledACKLifetime-1)))
	require.False(t, h.repeated(id(0), false, now.Add(handledACKLifetime)), "expired")
	require.True(t, h.repeated(id(0), false, now.Add(handledACKLifetime)), "the one after the expired one")

	// The message that uses the message ID again is remembered for a lifetime
	// of its own, and is the newest one.
	h = handledACKs{limit: limit}
	reused := now.Add(handledACKLifetime - 1)
	for messageID := range int32(limit) {
		require.False(t, h.repeated(id(messageID), true, now))
	}
	require.False(t, h.repeated(id(1), true, reused))
	require.False(t, h.repeated(id(limit), true, reused))
	require.True(t, h.repeated(id(1), false, reused.Add(handledACKLifetime-1)), "a copy within the new lifetime")
	require.False(t, h.repeated(id(1), false, reused.Add(handledACKLifetime)), "expired")

	// The first ACK may match no message, as after an Empty ACK. One that
	// matches much later is that of a new message with the message ID.
	h = handledACKs{limit: limit}
	require.False(t, h.repeated(id(0), false, now))
	require.False(t, h.repeated(id(1), false, now))
	require.True(t, h.repeated(id(0), true, now.Add(overtakenACKLifetime-1)), "the ACK that its copy overtook")
	reused = now.Add(overtakenACKLifetime)
	require.False(t, h.repeated(id(1), true, reused), "a new message")
	require.Equal(t, 1, h.count(id(1)), "the new message replaces the one before")
	require.True(t, h.repeated(id(1), false, reused))
	require.True(t, h.repeated(id(1), false, reused.Add(handledACKLifetime-1)), "a copy within the new lifetime")

	// Only the forgotten one is handled again. Its place is used again as
	// that of any other ACK.
	h = handledACKs{limit: limit}
	for messageID := range int32(limit) {
		require.False(t, h.repeated(id(messageID), true, now))
	}
	h.forget(id(1))
	require.True(t, h.repeated(id(0), false, now))
	require.True(t, h.repeated(id(2), false, now))
	require.False(t, h.repeated(id(1), false, now), "forgotten")
	require.Len(t, h.acks, limit)

	// An ACK that matched no message is forgotten once it was dropped, unless
	// the one that it overtook came meanwhile.
	h = handledACKs{limit: limit}
	require.False(t, h.repeated(id(0), false, now))
	require.False(t, h.forgetUnmatched(id(0)))
	require.False(t, h.forgetUnmatched(id(0)), "no longer held")
	require.False(t, h.repeated(id(0), false, now), "forgotten")
	require.True(t, h.repeated(id(0), true, now))
	require.True(t, h.forgetUnmatched(id(0)))
	require.True(t, h.repeated(id(0), false, now), "still held")

	h = handledACKs{limit: limit}
	for messageID := range int32(limit + 2) {
		require.False(t, h.repeated(id(messageID), true, now))
	}
	require.Len(t, h.acks, limit)
	for messageID := range int32(limit) {
		require.True(t, h.repeated(id(messageID+2), false, now), "ACK %d is one of the last", messageID+2)
	}
	// The oldest ones were replaced.
	require.False(t, h.repeated(id(0), false, now))
	require.False(t, h.repeated(id(1), false, now))
}

// The copy that came first finds its own record again, also next to an empty
// place, whose identity is that of an ACK without a token and with message ID
// 0, and next to an expired record of another message with the same ID.
func TestForgetUnmatchedFindsRecordOfCopy(t *testing.T) {
	now := time.Now()
	h := handledACKs{limit: 4}
	require.False(t, h.repeated(ackIdentity{messageID: 1}, true, now))
	h.forget(ackIdentity{messageID: 1})
	require.False(t, h.forgetUnmatched(ackIdentity{}), "only an empty place")
	require.False(t, h.repeated(ackIdentity{}, false, now), "the copy")
	require.True(t, h.repeated(ackIdentity{}, true, now), "the ACK that it overtook")
	require.True(t, h.forgetUnmatched(ackIdentity{}))

	h = handledACKs{limit: 4}
	require.False(t, h.repeated(ackIdentity{messageID: 1}, true, now))
	require.False(t, h.repeated(ackIdentity{messageID: 1}, false, now.Add(handledACKLifetime)), "expired")
	require.False(t, h.forgetUnmatched(ackIdentity{messageID: 1}), "no ACK came for this copy")
	require.False(t, h.repeated(ackIdentity{messageID: 1}, false, now.Add(handledACKLifetime)), "forgotten")
}

// A first response in an ACK after an Empty ACK matches no message. When its
// message ID and token are used again after EXCHANGE_LIFETIME, the ACK of the
// new request is not taken for the one that it repeats.
func TestACKWithMessageIDOfExpiredUnmatchedACKIsHandled(t *testing.T) {
	sender := newDuplicateACKSender(t)
	body := make([]byte, 16)
	for _, matched := range []bool{false, true} {
		doGet(t, sender, func() {
			next, _ := handleACK(t, sender, testACK{messageID: 1, matched: matched, code: codes.Content, option: message.Block2, more: true, body: body})
			require.NotNil(t, next)
			next, _ = handleACK(t, sender, testACK{messageID: 2, matched: matched, code: codes.Content, option: message.Block2, num: 1, more: true, body: body})
			require.NotNil(t, next)
		})
		for _, h := range []*handledACKs{&sender.handledFirstBlocks, &sender.handledLaterBlocks} {
			for i := range h.acks {
				h.acks[i].at = h.acks[i].at.Add(-handledACKLifetime)
			}
		}
	}
}

// A block that was sent again, as a repeated acknowledgement asked for it, is
// acknowledged by two ACKs with own message IDs. A copy of the second one
// does not get the last block again.
func TestDuplicateACKOfBlockSentAgain(t *testing.T) {
	sender := newDuplicateACKSender(t)
	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{7, 7})
	require.NoError(t, req.SetPath("/a"))
	req.SetBody(bytes.NewReader(make([]byte, 64)))
	_, err := sender.Do(req, SZX16, uint32(SZX1024.Size()), uploadReceiverAddr, func(*pool.Message) (*pool.Message, error) {
		for _, ack := range []struct {
			messageID int32
			matched   bool
			next      bool
		}{{1, true, true}, {2, true, true}, {2, false, false}, {1, false, false}} {
			next, _ := handleACK(t, sender, testACK{messageID: ack.messageID, matched: ack.matched, code: codes.Continue, option: message.Block1, more: true})
			require.Equal(t, ack.next, next != nil, "ACK %+v", ack)
		}
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
}

// Only an ACK with the same token and a Block2 block repeats another one.
func TestRepeatsHandledACK(t *testing.T) {
	sender := newDuplicateACKSender(t)
	require.False(t, repeats(sender, message.Token{1}, message.Block2, nil))
	require.True(t, repeats(sender, message.Token{1}, message.Block2, nil))
	require.False(t, repeats(sender, message.Token{1}, message.Block1, nil))
	require.False(t, repeats(sender, message.Token{2}, message.Block2, nil))

	// The ACKs with block 0 of many other transfers do not displace it.
	for messageID := range int32(1000) {
		require.False(t, repeats(sender, message.Token{3}, message.Block2, nil, func(r *pool.Message) { r.SetMessageID(messageID) }))
	}
	require.True(t, repeats(sender, message.Token{1}, message.Block2, nil))
}
