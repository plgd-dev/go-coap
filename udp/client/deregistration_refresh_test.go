package client_test

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

const (
	registeredBody      = "registered"
	refreshNotification = "refreshed"
	deregisteredBody    = "deregistered"
	// refreshedRest is the rest of a response in blocks.
	refreshedRest = "bbbbb"
)

// refreshAnswer describes a piggybacked response of refreshPeer.
type refreshAnswer struct {
	code codes.Code
	// observe is the value of Observe, or negative for none.
	observe int
	body    string
	// block is the block option in which the body is the first block, or 0,
	// and more tells that more blocks follow.
	block message.OptionID
	more  bool
	// num is the number of the block.
	num int64
}

func (a refreshAnswer) message(t *testing.T, req *pool.Message) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(a.code)
	msg.SetType(message.Acknowledgement)
	msg.SetMessageID(req.MessageID())
	msg.SetToken(req.Token())
	if a.observe >= 0 {
		msg.SetObserve(uint32(a.observe))
	}
	if a.block != 0 {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, a.num, a.more)
		if err != nil {
			t.Errorf("cannot encode a block option: %v", err)
		}
		msg.SetOptionUint32(a.block, value)
		if a.block == message.QBlock2 {
			msg.SetOptionUint32(message.Size2, uint32(len(a.body)))
		}
		msg.SetOptionBytes(message.ETag, []byte(a.body)[:4])
	}
	if a.body != "" {
		msg.SetContentFormat(message.TextPlain)
		msg.SetBody(bytes.NewReader([]byte(a.body)))
	}
	return msg
}

// refreshScript is what refreshPeer answers.
type refreshScript struct {
	registration, refresh, final refreshAnswer
	// rest answers the request for the next block of a response. With
	// restLate it is a separate response sent once the deregistration arrived.
	rest     *refreshAnswer
	restLate bool
	// restHeld holds the response to that request.
	restHeld bool
	// notification is sent on the token of the observation once the
	// deregistration arrived.
	notification *refreshAnswer
}

// refreshPeer is a server that answers a registration, its refresh and its
// deregistration. The client dispatches the held response, the one to the
// refresh or else that sent once the deregistration arrived, only after the
// deregistration arrived here, and the deregistration is answered only once
// the held response was dispatched.
type refreshPeer struct {
	refreshScript
	conn *net.UDPConn

	heldID         atomic.Int32
	restAsked      chan struct{}
	deregistration chan struct{}
	dispatched     chan struct{}
	// unexpected counts the other requests, such as one for a further block.
	unexpected atomic.Int32
	done       chan struct{}
}

const (
	// holdRefresh, as refreshPeer.heldID, holds the response to the refresh.
	holdRefresh = -1
	// holdNothing, as refreshPeer.heldID, holds no response yet.
	holdNothing = -2
)

func newRefreshPeer(t *testing.T, script refreshScript) *refreshPeer {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	p := &refreshPeer{
		refreshScript: script, conn: conn, restAsked: make(chan struct{}),
		deregistration: make(chan struct{}), dispatched: make(chan struct{}), done: make(chan struct{}),
	}
	p.heldID.Store(holdRefresh)
	if script.restLate || script.restHeld || script.notification != nil {
		p.heldID.Store(holdNothing)
	}
	go p.serve(t)
	t.Cleanup(func() {
		_ = conn.Close()
		<-p.done
	})
	return p
}

func emptyAnswer(typ message.Type, req *pool.Message) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetType(typ)
	msg.SetMessageID(req.MessageID())
	return msg
}

func (p *refreshPeer) serve(t *testing.T) {
	defer close(p.done)
	buf := make([]byte, 1500)
	registrations := 0
	var restToken message.Token
	for {
		n, addr, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		req := pool.NewMessage(context.Background())
		if _, err = req.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err != nil {
			t.Errorf("cannot decode a request: %v", err)
			return
		}
		observe, observeErr := req.Observe()
		var answer *pool.Message
		switch {
		case req.Code() == codes.Empty && req.Type() == message.Confirmable:
			// A ping.
			answer = emptyAnswer(message.Reset, req)
		case observeErr == nil && observe == 0 && registrations == 0:
			registrations++
			answer = p.registration.message(t, req)
		case observeErr == nil && observe == 0 && registrations == 1:
			registrations++
			p.heldID.CompareAndSwap(holdRefresh, req.MessageID())
			answer = p.refresh.message(t, req)
		case observeErr == nil && observe == 1:
			close(p.deregistration)
			if p.restLate && !p.writeLate(t, p.rest, restToken, req.MessageID(), addr) ||
				p.notification != nil && !p.writeLate(t, p.notification, req.Token(), req.MessageID(), addr) {
				return
			}
			<-p.dispatched
			answer = p.final.message(t, req)
		case p.rest != nil && restToken == nil && req.HasOption(message.Block2):
			restToken = req.Token()
			answer = p.rest.message(t, req)
			if p.restHeld {
				p.heldID.Store(req.MessageID())
			}
			if p.restLate {
				answer = emptyAnswer(message.Acknowledgement, req)
			}
			close(p.restAsked)
		default:
			p.unexpected.Add(1)
			continue
		}
		if !p.write(t, answer, addr) {
			return
		}
	}
}

func (p *refreshPeer) write(t *testing.T, msg *pool.Message, addr *net.UDPAddr) bool {
	data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		t.Errorf("cannot encode a response: %v", err)
		return false
	}
	_, err = p.conn.WriteToUDP(data, addr)
	return err == nil
}

// writeLate sends answer as a non-confirmable message with token, and holds it.
// Its message ID is far from that of the deregistration, so that no request of
// the client has it.
func (p *refreshPeer) writeLate(
	t *testing.T, answer *refreshAnswer, token message.Token, deregistrationID int32, addr *net.UDPAddr,
) bool {
	lateID := deregistrationID ^ 0x8000
	p.heldID.Store(lateID)
	req := pool.NewMessage(context.Background())
	req.SetToken(token)
	req.SetMessageID(lateID)
	msg := answer.message(t, req)
	msg.SetType(message.NonConfirmable)
	return p.write(t, msg, addr)
}

// dial returns a client that dispatches the held response as
// refreshPeer describes.
func (p *refreshPeer) dial(t *testing.T, opts ...udp.Option) *client.Conn {
	opts = append(opts, options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		if req.MessageID() != p.heldID.Load() {
			cc.ProcessReceivedMessageWithHandler(req, handler)
			return
		}
		select {
		case <-p.deregistration:
		case <-cc.Done():
		}
		cc.ProcessReceivedMessageWithHandler(req, handler)
		close(p.dispatched)
	}))
	cc, err := udp.Dial(p.conn.LocalAddr().String(), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// observeAndRefresh registers an observation, calls registered, and refreshes
// the registration. It returns once the refresh is acknowledged.
func observeAndRefresh(ctx context.Context, t *testing.T, cc *client.Conn, observeFunc func(*pool.Message), registered func()) (netClient.Observation, message.Token) {
	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	obs, err := cc.DoObserve(req, observeFunc)
	require.NoError(t, err)
	registered()

	refresh, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(refresh)
	refresh.SetType(message.Confirmable)
	refresh.SetObserve(0)
	refresh.SetToken(req.Token())
	require.NoError(t, cc.WriteMessage(refresh))
	return obs, req.Token()
}

// TestCancelSkipsResponseToRefresh covers a refresh of a registration whose
// piggybacked response is dispatched only while Cancel waits for the response
// to its deregistration. The message ID of that response is the one of the
// refresh, so Cancel does not take it, with or without Observe, and returns
// the result of the deregistration.
func TestCancelSkipsResponseToRefresh(t *testing.T) {
	block := string(bytes.Repeat([]byte("b"), int(blockwise.SZX16.Size())))
	content := refreshAnswer{code: codes.Content, observe: 1, body: registeredBody}
	qContent := refreshAnswer{code: codes.Content, observe: 1, body: registeredBody, block: message.QBlock2}
	// The responses to the deregistration keep Observe, as some servers do.
	accepted := refreshAnswer{code: codes.Content, observe: 3, body: deregisteredBody}
	qAccepted := refreshAnswer{code: codes.Content, observe: 3, body: deregisteredBody, block: message.QBlock2}
	refused := refreshAnswer{code: codes.NotFound, observe: -1}
	notification := refreshAnswer{code: codes.Content, observe: 2, body: refreshNotification}

	plain := []udp.Option{options.WithBlockwise(false, blockwise.SZX16, time.Second)}
	blocks := []udp.Option{options.WithBlockwise(true, blockwise.SZX16, 5*time.Second)}
	qBlocks := []udp.Option{
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
		options.WithQBlockwise(options.QBlockwiseOnly),
	}
	for _, tt := range []struct {
		name                         string
		opts                         []udp.Option
		registration, refresh, final refreshAnswer
	}{
		{name: "plain/notification", opts: plain, registration: content, refresh: notification, final: refused},
		{name: "plain/refresh refused", opts: plain, registration: content, refresh: refused, final: accepted},
		{name: "block-wise/notification", opts: blocks, registration: content, refresh: notification, final: refused},
		{
			name: "block-wise/first block of a notification", opts: blocks, registration: content,
			refresh: refreshAnswer{code: codes.Content, observe: 2, body: block, block: message.Block2, more: true}, final: refused,
		},
		{
			name: "block-wise/first block without Observe", opts: blocks, registration: content,
			refresh: refreshAnswer{code: codes.Content, observe: -1, body: block, block: message.Block2, more: true}, final: refused,
		},
		{name: "block-wise/refresh refused", opts: blocks, registration: content, refresh: refused, final: accepted},
		{name: "Q-Block/notification", opts: qBlocks, registration: qContent, refresh: notification, final: qAccepted},
		{name: "Q-Block/refresh refused", opts: qBlocks, registration: qContent, refresh: refused, final: qAccepted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peer := newRefreshPeer(t, refreshScript{registration: tt.registration, refresh: tt.refresh, final: tt.final})
			cc := peer.dial(t, tt.opts...)
			obs, _ := observeAndRefresh(ctx, t, cc, func(*pool.Message) {}, func() {})

			err := obs.Cancel(ctx)
			if tt.final.code == codes.Content {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.final.code.String())
			}
			// The peer reads what the client sent before in order.
			require.NoError(t, cc.Ping(ctx))
			require.Zero(t, peer.unexpected.Load(), "the client asked for more blocks")
		})
	}
}

// requireDeregisteredWithDo sends the deregistration with Do, which leaves the
// observation active at the client, and requires the response to it.
func requireDeregisteredWithDo(ctx context.Context, t *testing.T, cc *client.Conn, token message.Token) {
	req, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetObserve(1)
	req.SetToken(token)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, deregisteredBody, string(body))
}

// lateObservation is an observation of refreshPeer that was refreshed.
type lateObservation struct {
	peer          *refreshPeer
	cc            *client.Conn
	obs           netClient.Observation
	token         message.Token
	notifications chan string
}

func newLateObservation(ctx context.Context, t *testing.T, script refreshScript, blockwiseEnabled bool) lateObservation {
	script.registration = refreshAnswer{code: codes.Content, observe: 1, body: registeredBody}
	peer := newRefreshPeer(t, script)
	cc := peer.dial(t, options.WithBlockwise(blockwiseEnabled, blockwise.SZX16, 5*time.Second),
		// The client may ask for a block while the deregistration is not
		// acknowledged.
		options.WithTransmission(4, 2*time.Second, 4))
	o := lateObservation{peer: peer, cc: cc, notifications: make(chan string, 4)}
	o.obs, o.token = observeAndRefresh(ctx, t, cc, func(r *pool.Message) {
		body, err := r.ReadBody()
		if err != nil {
			t.Error(err)
		}
		o.notifications <- string(body)
	}, func() {
		// The observation may skip a notification once a newer one arrived.
		o.requireNotification(ctx, t, registeredBody)
	})
	return o
}

func (o lateObservation) requireNotification(ctx context.Context, t *testing.T, want string) {
	select {
	case got := <-o.notifications:
		require.Equal(t, want, got)
	case <-ctx.Done():
		require.Fail(t, "the observation got no notification")
	}
}

// TestLateNotificationReachesObservation covers a deregistration sent with Do,
// which leaves the observation active at the client: a response dispatched
// while Do waits, the one to the refresh or a late notification, goes to the
// observation, whole or not at all.
func TestLateNotificationReachesObservation(t *testing.T) {
	first, rest := string(bytes.Repeat([]byte("b"), int(blockwise.SZX16.Size()))), refreshedRest
	whole := refreshAnswer{code: codes.Content, observe: 2, body: refreshNotification}
	inOneBlock := refreshAnswer{code: codes.Content, observe: 2, body: refreshNotification, block: message.Block2}
	firstBlock := refreshAnswer{code: codes.Content, observe: 3, body: first, block: message.Block2, more: true}
	lastBlock := refreshAnswer{code: codes.Content, observe: -1, body: rest, block: message.Block2, num: 1}
	lastBlockWithObserve := refreshAnswer{code: codes.Content, observe: 3, body: rest, block: message.Block2, num: 1}
	for _, tt := range []struct {
		name  string
		plain bool
		refreshScript
		// want are the notifications after that of the registration.
		want []string
	}{
		{name: "response to a refresh", plain: true, refreshScript: refreshScript{refresh: whole}, want: []string{refreshNotification}},
		{name: "response to a refresh, block-wise", refreshScript: refreshScript{refresh: whole}, want: []string{refreshNotification}},
		{name: "response to a refresh in one block", refreshScript: refreshScript{refresh: inOneBlock}, want: []string{refreshNotification}},
		{name: "response to a refresh in blocks", refreshScript: refreshScript{refresh: firstBlock, rest: &lastBlock}, want: []string{first + rest}},
		{
			name:          "notification in blocks",
			refreshScript: refreshScript{refresh: whole, notification: &firstBlock, rest: &lastBlock},
			want:          []string{refreshNotification, first + rest},
		},
		{
			name:          "block of a notification other than the first",
			refreshScript: refreshScript{refresh: whole, notification: &lastBlockWithObserve},
			want:          []string{refreshNotification},
		},
		{
			name: "first block without Observe",
			refreshScript: refreshScript{refresh: refreshAnswer{
				code: codes.Content, observe: -1, body: first, block: message.Block2, more: true,
			}},
		},
		{
			name: "response without Observe in one block",
			refreshScript: refreshScript{refresh: refreshAnswer{
				code: codes.Content, observe: -1, body: refreshNotification, block: message.Block2,
			}},
			want: []string{refreshNotification},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tt.final = refreshAnswer{code: codes.Content, observe: 9, body: deregisteredBody}
			o := newLateObservation(ctx, t, tt.refreshScript, !tt.plain)
			want := tt.want
			if tt.notification != nil {
				// The response to the refresh is not held. The late notification
				// must not make the observation skip it.
				o.requireNotification(ctx, t, want[0])
				want = want[1:]
			}
			requireDeregisteredWithDo(ctx, t, o.cc, o.token)
			for _, want := range want {
				o.requireNotification(ctx, t, want)
			}
			require.NoError(t, o.cc.Ping(ctx))
			require.Zero(t, o.peer.unexpected.Load(), "the client asked for more blocks")
			require.Empty(t, o.notifications)
		})
	}
}

// TestRestOfResponseToRefreshIsNotTakenForDeregistration covers a refresh
// answered with the first block of a notification before the deregistration is
// sent, while the rest, fetched with a token of its own, arrives after it. The
// request for the rest belongs to the observation, so the representation goes to
// the observation only, or is dropped once the observation ended.
func TestRestOfResponseToRefreshIsNotTakenForDeregistration(t *testing.T) {
	first, rest := string(bytes.Repeat([]byte("b"), int(blockwise.SZX16.Size()))), refreshedRest
	start := func(ctx context.Context, t *testing.T, final refreshAnswer) lateObservation {
		o := newLateObservation(ctx, t, refreshScript{
			refresh:  refreshAnswer{code: codes.Content, observe: 2, body: first, block: message.Block2, more: true},
			rest:     &refreshAnswer{code: codes.Content, observe: -1, body: rest, block: message.Block2, num: 1},
			restLate: true,
			final:    final,
		}, true)
		select {
		case <-o.peer.restAsked:
		case <-ctx.Done():
			require.Fail(t, "the client did not ask for the rest")
		}
		return o
	}
	t.Run("Cancel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := start(ctx, t, refreshAnswer{code: codes.NotFound, observe: -1})
		require.ErrorContains(t, o.obs.Cancel(ctx), codes.NotFound.String())
		require.Empty(t, o.notifications)
	})
	t.Run("Do", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := start(ctx, t, refreshAnswer{code: codes.Content, observe: 3, body: deregisteredBody})
		requireDeregisteredWithDo(ctx, t, o.cc, o.token)
		o.requireNotification(ctx, t, first+rest)
	})
}

// TestCancelSkipsRestOfResponseToRefresh covers a refresh answered without
// Observe in blocks, the first of which is dispatched before Cancel. The rest,
// requested with the token of the observation, is dispatched while Cancel waits
// for the response to its deregistration: whether it completes the response or
// refuses the request, Cancel returns the result of the deregistration.
func TestCancelSkipsRestOfResponseToRefresh(t *testing.T) {
	first := string(bytes.Repeat([]byte("b"), int(blockwise.SZX16.Size())))
	lastBlock := refreshAnswer{code: codes.Content, observe: -1, body: refreshedRest, block: message.Block2, num: 1}
	refused := refreshAnswer{code: codes.RequestEntityIncomplete, observe: -1}
	accepted := refreshAnswer{code: codes.Content, observe: -1, body: deregisteredBody}
	acceptedInOneBlock := refreshAnswer{code: codes.Content, observe: -1, body: deregisteredBody, block: message.Block2}
	notFound := refreshAnswer{code: codes.NotFound, observe: -1}
	for _, tt := range []struct {
		name        string
		rest, final refreshAnswer
	}{
		{name: "last block", rest: lastBlock, final: notFound},
		{name: "last block, response in one block", rest: lastBlock, final: acceptedInOneBlock},
		{name: "refusal", rest: refused, final: accepted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			o := newLateObservation(ctx, t, refreshScript{
				refresh:  refreshAnswer{code: codes.Content, observe: -1, body: first, block: message.Block2, more: true},
				rest:     &tt.rest,
				restHeld: true,
				final:    tt.final,
			}, true)
			select {
			case <-o.peer.restAsked:
			case <-ctx.Done():
				require.Fail(t, "the client did not ask for the rest")
			}
			err := o.obs.Cancel(ctx)
			if tt.final.code == codes.Content {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.final.code.String())
			}
			require.NoError(t, o.cc.Ping(ctx))
			require.Zero(t, o.peer.unexpected.Load(), "the client asked for more blocks")
			require.Empty(t, o.notifications)
		})
	}
}

// TestCancelWithContextOfRegistrationResponse covers an application that
// deregisters with the context of the response to its registration, as the
// callback got it: what the connection recorded on that response does not
// pass to the response to the deregistration.
func TestCancelWithContextOfRegistrationResponse(t *testing.T) {
	for _, qBlock := range []bool{false, true} {
		name, mode := "block-wise", options.QBlockwiseDisabled
		final := refreshAnswer{code: codes.Content, observe: -1, body: deregisteredBody}
		if qBlock {
			name, mode = "Q-Block", options.QBlockwiseOnly
			final.block = message.QBlock2
		}
		t.Run(name, func(t *testing.T) {
			peer := newRefreshPeer(t, refreshScript{
				// In one message, without Q-Block2.
				registration: refreshAnswer{code: codes.Content, observe: 1, body: registeredBody},
				final:        final,
			})
			// Nothing is held.
			close(peer.dispatched)
			cc := peer.dial(t, options.WithBlockwise(true, blockwise.SZX16, 5*time.Second), options.WithQBlockwise(mode))
			contexts := make(chan context.Context, 4)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := cc.NewObserveRequest(ctx, "/obs")
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			obs, err := cc.DoObserve(req, func(r *pool.Message) { contexts <- r.Context() })
			require.NoError(t, err)

			cancelCtx, cancelCancel := context.WithTimeout(<-contexts, 5*time.Second)
			defer cancelCancel()
			require.NoError(t, obs.Cancel(cancelCtx))
		})
	}
}
