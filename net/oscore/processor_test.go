package oscore

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

func TestProcessingErrorCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{name: "unknown context", err: ErrNoSecurityContext, want: codes.Unauthorized},
		{name: "ambiguous context", err: ErrAmbiguousContext, want: codes.Unauthorized},
		{name: "replay", err: ErrReplay, want: codes.Unauthorized},
		{name: "replay recovery", err: ErrReplayRecoveryRequired, want: codes.Unauthorized},
		{name: "malformed option", err: fmt.Errorf("%w: malformed", ErrInvalidOSCOREOption), want: codes.BadOption},
		{name: "decrypt failure", err: errors.New("authentication failed"), want: codes.BadRequest},
		{name: "internal persistence failure", err: fmt.Errorf("%w: storage unavailable", ErrInternalProcessing), want: codes.InternalServerError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ProcessingErrorCode(test.err); got != test.want {
				t.Fatalf("ProcessingErrorCode(%v) = %v, want %v", test.err, got, test.want)
			}
			if IsInternalProcessingError(test.err) {
				if IsUnprotectedProcessingErrorCode(test.want) {
					t.Fatalf("internal processing error code %v must not be sent as an unprotected OSCORE error", test.want)
				}
			} else if !IsUnprotectedProcessingErrorCode(test.want) {
				t.Fatalf("response code %v is not recognized as an unprotected processing error", test.want)
			}
		})
	}
}

func TestIsUnprotectedProxyErrorCode(t *testing.T) {
	for _, test := range []struct {
		code codes.Code
		want bool
	}{
		{code: codes.BadRequest},
		{code: codes.Unauthorized},
		{code: codes.BadOption},
		{code: codes.Forbidden, want: true},
		{code: codes.TooManyRequests, want: true},
		{code: codes.BadGateway, want: true},
		{code: codes.InternalServerError, want: true},
		{code: codes.Content},
	} {
		if got := IsUnprotectedProxyErrorCode(test.code); got != test.want {
			t.Errorf("IsUnprotectedProxyErrorCode(%v) = %t, want %t", test.code, got, test.want)
		}
	}
}

func newEchoRecoveryContext(t *testing.T, senderID, recipientID []byte, requireEcho bool) *Context {
	t.Helper()
	cfg := ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 []byte("Echo replay recovery"),
		SenderID:                     senderID,
		RecipientID:                  recipientID,
		RequireEchoRecovery:          requireEcho,
		AcceptReplayStateLoss:        !requireEcho,
	}
	context, err := NewContext(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return context
}

func requireReplayRecoveryChallenge(
	t *testing.T,
	processor *Processor,
	client *Context,
	oldRequest message.Message,
	clientExchange Exchange,
) []byte {
	t.Helper()
	plaintext, _, _, processErr := processor.ProcessIncomingRequest(oldRequest)
	if !errors.Is(processErr, ErrReplayRecoveryRequired) ||
		plaintext.Code != codes.Empty {
		t.Fatalf("post-restart request = %+v, error %v; want challenge and no dispatch", plaintext, processErr)
	}
	challenge, ok := ReplayRecoveryEcho(processErr)
	if !ok || len(challenge) == 0 {
		t.Fatalf("replay recovery challenge = %x, present=%t", challenge, ok)
	}
	if got := ProcessingErrorCode(processErr); got != codes.Unauthorized {
		t.Fatalf("replay recovery response code = %v, want Unauthorized", got)
	}
	protectedChallenge, ok, err := ProtectReplayRecoveryResponse(processErr, message.Message{
		Type: message.Acknowledgement, MessageID: oldRequest.MessageID, Token: oldRequest.Token,
	})
	if err != nil || !ok {
		t.Fatalf("protect replay recovery challenge: response=%+v, handled=%t, error=%v", protectedChallenge, ok, err)
	}
	if !protectedChallenge.Options.HasOption(message.OSCORE) ||
		protectedChallenge.Options.HasOption(message.Echo) {
		t.Fatalf("replay recovery response is not protected with Inner Echo: %+v", protectedChallenge)
	}
	oscoreOption, err := protectedChallenge.Options.GetBytes(message.OSCORE)
	if err != nil {
		t.Fatalf("get protected replay recovery OSCORE option: %v", err)
	}
	option, err := UnmarshalOption(oscoreOption)
	if err != nil || len(option.PartialIV) == 0 {
		t.Fatalf("replay recovery response Partial IV = %x, error %v", option.PartialIV, err)
	}
	openedChallenge, err := client.UnprotectResponse(protectedChallenge, clientExchange)
	if err != nil {
		t.Fatalf("unprotect replay recovery challenge: %v", err)
	}
	if !openedChallenge.Options.HasOption(message.Echo) {
		t.Fatalf("replay recovery challenge Echo is not in the decrypted options: %+v", openedChallenge.Options)
	}
	openedEcho, err := openedChallenge.Options.GetBytes(message.Echo)
	if err != nil || string(openedEcho) != string(challenge) {
		t.Fatalf("protected challenge Echo = %x, error %v; want %x", openedEcho, err, challenge)
	}
	if openedChallenge.Code != codes.Unauthorized {
		t.Fatalf("opened replay recovery code = %v, want Unauthorized", openedChallenge.Code)
	}
	return challenge
}

func requireRejectedEchoRecovery(t *testing.T, processor *Processor, client *Context) {
	t.Helper()
	wrongEchoRequest, _, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
		Options: message.Options{{ID: message.Echo, Value: []byte("wrong challenge")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongPlaintext, wrongContext, wrongExchange, processErr := processor.ProcessIncomingRequest(wrongEchoRequest)
	if !errors.Is(processErr, ErrReplayRecoveryRequired) {
		t.Fatalf("invalid recovery attempt error = %v, want ErrReplayRecoveryRequired", processErr)
	}
	if wrongPlaintext.Code != codes.Empty || wrongContext != nil || len(wrongExchange.RequestPartialIVBytes()) != 0 {
		t.Fatalf("invalid recovery attempt was dispatched: %+v, context %p, exchange %+v",
			wrongPlaintext, wrongContext, wrongExchange)
	}
}

func TestProcessorRequiresEchoRecoveryAfterVolatileReplayStateLoss(t *testing.T) {
	client := newEchoRecoveryContext(t, []byte("client"), []byte("server"), false)
	oldServer := newEchoRecoveryContext(t, []byte("server"), []byte("client"), false)
	oldProcessor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{oldServer}})
	if err != nil {
		t.Fatal(err)
	}
	oldRequest, clientExchange, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldPlaintext, oldContext, oldExchange, processErr := oldProcessor.ProcessIncomingRequest(oldRequest)
	if processErr != nil {
		t.Fatalf("accept request before simulated restart: %v", processErr)
	}
	if oldPlaintext.Code != codes.GET || oldContext != oldServer || len(oldExchange.RequestPartialIVBytes()) == 0 {
		t.Fatalf("pre-restart request result = %+v, context %p, exchange %+v", oldPlaintext, oldContext, oldExchange)
	}
	for sequence := range 5 {
		request, _, protectErr := client.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{byte(sequence + 2)},
		})
		if protectErr != nil {
			t.Fatalf("protect request %d before simulated restart: %v", sequence, protectErr)
		}
		if requestPlaintext, _, _, requestErr := oldProcessor.ProcessIncomingRequest(request); requestErr != nil ||
			requestPlaintext.Code != codes.GET {
			t.Fatalf("accept request %d before simulated restart = %+v, %v", sequence, requestPlaintext, requestErr)
		}
	}

	restartedServer := newEchoRecoveryContext(t, []byte("server"), []byte("client"), true)
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{restartedServer}})
	if err != nil {
		t.Fatal(err)
	}
	challenge := requireReplayRecoveryChallenge(t, processor, client, oldRequest, clientExchange)
	requireRejectedEchoRecovery(t, processor, client)

	recoveryRequest, _, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
		Options: message.Options{{ID: message.Echo, Value: challenge}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if recoveryPlaintext, _, _, recoveryErr := processor.ProcessIncomingRequest(recoveryRequest); recoveryErr != nil ||
		recoveryPlaintext.Code != codes.GET || !recoveryPlaintext.Options.HasOption(message.Echo) {
		t.Fatalf("authenticated recovery request = %+v, error %v", recoveryPlaintext, recoveryErr)
	}
	if _, _, _, oldRequestErr := processor.ProcessIncomingRequest(oldRequest); !errors.Is(oldRequestErr, ErrReplay) {
		t.Fatalf("previously accepted request after recovery error = %v, want ErrReplay", oldRequestErr)
	}
	if _, _, _, repeatedRecoveryErr := processor.ProcessIncomingRequest(recoveryRequest); !errors.Is(repeatedRecoveryErr, ErrReplay) {
		t.Fatalf("repeated recovery request error = %v, want ErrReplay", repeatedRecoveryErr)
	}
	reusedEchoRequest, _, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{2},
		Options: message.Options{{ID: message.Echo, Value: challenge}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plaintext, _, _, err := processor.ProcessIncomingRequest(reusedEchoRequest); err != nil ||
		plaintext.Code != codes.GET {
		t.Fatalf("fresh request reusing recovery Echo = %+v, error %v; want authenticated fresh request accepted",
			plaintext, err)
	}
	if _, _, _, err := processor.ProcessIncomingRequest(message.Message{Code: codes.GET}); !errors.Is(err, ErrPlaintextDisabled) {
		t.Fatalf("plaintext after failed recovery error = %v, want ErrPlaintextDisabled", err)
	}
}

// Echo is elective and must not repeat: only its first occurrence counts.
func TestUnprotectRequestIgnoresSupernumeraryEcho(t *testing.T) {
	client := newEchoRecoveryContext(t, []byte("client"), []byte("server"), false)
	process := func(server *Context, echos ...[]byte) error {
		t.Helper()
		options := make(message.Options, 0, len(echos))
		for _, echo := range echos {
			options = append(options, message.Option{ID: message.Echo, Value: echo})
		}
		request, _, err := client.ProtectRequest(message.Message{
			Code: codes.POST, Token: message.Token{1}, Options: options,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = server.UnprotectRequest(request)
		return err
	}

	server := newEchoRecoveryContext(t, []byte("server"), []byte("client"), false)
	if err := process(server, []byte("a"), []byte("b")); err != nil {
		t.Fatalf("two Echo options, no recovery pending: %v", err)
	}

	server = newEchoRecoveryContext(t, []byte("server"), []byte("client"), true)
	challenge, ok := ReplayRecoveryEcho(process(server, []byte("a"), []byte("b")))
	if !ok {
		t.Fatal("two Echo options while recovery is pending: no challenge returned")
	}
	if err := process(server, []byte("a"), challenge); !errors.Is(err, ErrReplayRecoveryRequired) {
		t.Fatalf("challenge only in the second Echo: error = %v, want ErrReplayRecoveryRequired", err)
	}
	if err := process(server, challenge, []byte("b")); err != nil {
		t.Fatalf("challenge in the first Echo, followed by another: %v", err)
	}
	if err := process(server, []byte("a"), []byte("b")); err != nil {
		t.Fatalf("two Echo options after recovery: %v", err)
	}
}

// echoRecovery is a server context that waits for the Echo recovery, and the
// requests of its client.
type echoRecovery struct {
	t              *testing.T
	client, server *Context
}

func newEchoRecovery(t *testing.T) echoRecovery {
	t.Helper()
	return echoRecovery{
		t:      t,
		client: newEchoRecoveryContext(t, []byte("client"), []byte("server"), false),
		server: newEchoRecoveryContext(t, []byte("server"), []byte("client"), true),
	}
}

// request returns the next request of the client, with the right Echo or none.
func (r echoRecovery) request(withEcho bool) message.Message {
	r.t.Helper()
	request := message.Message{Code: codes.POST, Token: message.Token{1}}
	if withEcho {
		request.Options = message.Options{{ID: message.Echo, Value: r.server.replayRecoveryEcho}}
	}
	protected, _, err := r.client.ProtectRequest(request)
	if err != nil {
		r.t.Fatal(err)
	}
	return protected
}

// receive lets the server verify request and checks the error.
func (r echoRecovery) receive(request message.Message, want error) {
	r.t.Helper()
	if _, _, err := r.server.UnprotectRequest(request); !errors.Is(err, want) {
		r.t.Fatalf("UnprotectRequest error = %v, want %v", err, want)
	}
}

// refuse lets the server verify request, which needs a challenge, and returns
// the error to build it from.
func (r echoRecovery) refuse(request message.Message) error {
	r.t.Helper()
	_, _, err := r.server.UnprotectRequest(request)
	if !errors.Is(err, ErrReplayRecoveryRequired) {
		r.t.Fatalf("UnprotectRequest error = %v, want %v", err, ErrReplayRecoveryRequired)
	}
	return err
}

// challenge builds the response to a request that the server refused with err.
func (r echoRecovery) challenge(err, want error) {
	r.t.Helper()
	r.challengePeer("peer", err, want)
}

func (r echoRecovery) challengePeer(peer string, err, want error) {
	r.t.Helper()
	_, handled, challengeErr := ProtectReplayRecoveryResponseForPeer(err, message.Message{}, peer)
	if !handled || !errors.Is(challengeErr, want) {
		r.t.Fatalf("challenge: handled=%t, error = %v, want %v", handled, challengeErr, want)
	}
}

// A request answered with a challenge is not run, so it must not be accepted
// after the recovery either, also when it is newer than the request that
// recovered the context.
func TestEchoRecoveryRefusesChallengedRequest(t *testing.T) {
	r := newEchoRecovery(t)
	held, challenged, retry := r.request(true), r.request(false), r.request(true)
	for range 2 { // a copy is challenged again
		r.challenge(r.refuse(challenged), nil)
	}
	r.receive(held, nil)
	r.receive(retry, nil)
	r.receive(challenged, ErrReplay)
}

// A request that got no challenge can be accepted once after the recovery.
func TestEchoRecoveryAcceptsRequestWithoutChallenge(t *testing.T) {
	t.Run("over budget", func(t *testing.T) {
		r := newEchoRecovery(t)
		now := time.Unix(1_800_000_000, 0)
		r.server.replayRecoveryNow = func() time.Time { return now }
		for range replayRecoveryChallengeLimit {
			r.challenge(r.refuse(r.request(false)), nil)
		}
		held, refused := r.request(true), r.request(false)
		r.challenge(r.refuse(refused), ErrReplayRecoveryRateLimited)
		r.receive(held, nil)
		r.receive(refused, nil)
		r.receive(refused, ErrReplay)
	})
	t.Run("protection failed", func(t *testing.T) {
		r := newEchoRecovery(t)
		held, refused := r.request(true), r.request(false)
		err := r.refuse(refused)
		r.server.senderSequence.exhausted = true
		r.challenge(err, ErrSenderSequenceExhausted)
		r.receive(held, nil)
		r.receive(refused, nil)
		r.receive(refused, ErrReplay)
	})
}

// Another request completes the recovery before the challenge is built.
func TestEchoRecoveryCompletedBeforeChallenge(t *testing.T) {
	t.Run("by an older request", func(t *testing.T) {
		r := newEchoRecovery(t)
		held, challenged := r.request(true), r.request(false)
		err := r.refuse(challenged)
		r.receive(held, nil)
		r.challenge(err, nil)
		r.receive(challenged, ErrReplay)
	})
	t.Run("by a newer request", func(t *testing.T) {
		r := newEchoRecovery(t)
		challenged, newer := r.request(false), r.request(true)
		err := r.refuse(challenged)
		r.receive(newer, nil)
		r.challenge(err, nil)
		r.receive(challenged, ErrReplay)
	})
	t.Run("and a copy is accepted", func(t *testing.T) {
		r := newEchoRecovery(t)
		held, request := r.request(true), r.request(false)
		err := r.refuse(request)
		r.receive(held, nil)
		r.receive(request, nil)
		r.challenge(err, ErrReplay)
	})
}

// A request is either challenged or accepted, also when a copy of it arrives
// while its challenge is built.
func TestEchoRecoveryChallengeWithConcurrentCopy(t *testing.T) {
	for range 200 {
		r := newEchoRecovery(t)
		held, request := r.request(true), r.request(false)
		err := r.refuse(request)
		r.receive(held, nil)
		copyErr := make(chan error, 1)
		go func() {
			_, _, errC := r.server.UnprotectRequest(request)
			copyErr <- errC
		}()
		_, _, challengeErr := ProtectReplayRecoveryResponseForPeer(err, message.Message{}, "peer")
		if errC := <-copyErr; (errC == nil) == (challengeErr == nil) {
			t.Fatalf("copy error = %v, challenge error = %v, want exactly one ErrReplay", errC, challengeErr)
		}
	}
}

// Copies of a request get the challenge that was built for it, whatever their
// outer fields are, and leave the budget to the other requests.
func TestEchoRecoveryRepeatsChallenge(t *testing.T) {
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	request, exchange, err := r.client.ProtectRequest(message.Message{Code: codes.POST, Token: message.Token{1}})
	if err != nil {
		t.Fatal(err)
	}
	var opened message.Message
	for i := range 2 * replayRecoveryChallengeLimit {
		request.Token = message.Token{1, byte(i)}
		challenge, _, errC := ProtectReplayRecoveryResponseForPeer(r.refuse(request),
			message.Message{Type: message.NonConfirmable, MessageID: int32(i)}, "peer")
		if errC != nil {
			t.Fatalf("copy %d: %v", i, errC)
		}
		if challenge.Type != message.NonConfirmable || challenge.MessageID != int32(i) ||
			!bytes.Equal(challenge.Token, request.Token) {
			t.Fatalf("challenge of copy %d = %+v, want its message ID and token", i, challenge)
		}
		if i == 2*replayRecoveryChallengeLimit-1 {
			challenge.Token = message.Token{1}
			if opened, errC = r.client.UnprotectResponse(challenge, exchange); errC != nil {
				t.Fatalf("challenge of the last copy: %v", errC)
			}
		}
		// The caller may reuse the message it got.
		challenge.Payload[0]++
		challenge.Options[0].Value[0]++
	}
	if echo, errE := opened.Options.GetBytes(message.Echo); errE != nil || !bytes.Equal(echo, r.server.replayRecoveryEcho) {
		t.Fatalf("Echo of the last copy = %x, error = %v, want %x", echo, errE, r.server.replayRecoveryEcho)
	}
	if used := r.server.senderSequence.next; used != 1 {
		t.Fatalf("challenges used %d sender sequence numbers, want 1", used)
	}
	for range replayRecoveryChallengeLimit - 1 {
		r.challenge(r.refuse(r.request(false)), nil)
	}
	r.challenge(r.refuse(r.request(false)), ErrReplayRecoveryRateLimited)
	r.challenge(r.refuse(request), nil)

	r.receive(r.request(true), nil)
	if kept := len(r.server.replayRecoveryChallenges); kept != 0 {
		t.Fatalf("%d challenges are kept after the recovery, want none", kept)
	}
}

// So do copies that arrive at the same time.
func TestEchoRecoveryRepeatsChallengeOfConcurrentCopies(t *testing.T) {
	r := newEchoRecovery(t)
	r.server.replayRecoveryNow = func() time.Time {
		// The other copies arrive while this one is charged.
		time.Sleep(20 * time.Millisecond)
		return time.Now()
	}
	request := r.request(false)
	const copies = 2 * replayRecoveryChallengeLimit
	payloads := make(chan []byte, copies)
	start := make(chan struct{})
	for range copies {
		err := r.refuse(request)
		go func() {
			<-start
			challenge, _, errC := ProtectReplayRecoveryResponseForPeer(err, message.Message{}, "peer")
			if errC != nil {
				t.Errorf("challenge: %v", errC)
			}
			payloads <- challenge.Payload
		}()
	}
	close(start)
	first := <-payloads
	for range copies - 1 {
		if payload := <-payloads; !bytes.Equal(payload, first) {
			t.Errorf("challenge = %x, want that of the other copies %x", payload, first)
		}
	}
	if used := r.server.senderSequence.next; used != 1 {
		t.Fatalf("challenges used %d sender sequence numbers, want 1", used)
	}
}

// Requests of the client that did not arrive, sent again by others from the oldest
// to the newest, do not keep the client from getting its challenge.
func TestEchoRecoveryChallengesClientBesideRepeatedRequests(t *testing.T) {
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	for range 20 {
		for i := range 2 * replayRecoveryChallengeLimit {
			r.challengePeer(fmt.Sprintf("other-%d", i%2), r.refuse(r.request(false)), nil)
		}
		r.challengePeer("client", r.refuse(r.request(false)), nil)
		now = now.Add(replayRecoveryChallengeWindow)
	}
	r.receive(r.request(true), nil)
}

// A request that arrives after a newer one gets its challenge like any other.
func TestEchoRecoveryChallengesOlderRequest(t *testing.T) {
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	older := r.request(false)
	for i := range 2 * replayRecoveryChallengeLimit {
		r.challengePeer(fmt.Sprintf("other-%d", i%2), r.refuse(r.request(false)), nil)
	}
	r.challengePeer("client", r.refuse(older), nil)
}

// However many addresses requests come from, the challenges for them are limited,
// and the client gets one in the next window at the latest.
func TestEchoRecoveryLimitsChallengesOfAllPeers(t *testing.T) {
	const limit = replayRecoveryPeerLimit + replayRecoveryContextLimit
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	for i := range 2 * limit {
		want := error(nil)
		if i >= limit {
			want = ErrReplayRecoveryRateLimited
		}
		r.challengePeer(fmt.Sprintf("other-%d", i), r.refuse(r.request(false)), want)
	}
	if used := r.server.senderSequence.next; used != limit {
		t.Fatalf("challenges used %d sender sequence numbers, want %d", used, limit)
	}
	now = now.Add(replayRecoveryChallengeWindow)
	r.challengePeer("client", r.refuse(r.request(false)), nil)
	r.receive(r.request(true), nil)
}

// A few peers share the budget of the context after the first challenge of each.
func TestEchoRecoveryPeersShareBudgetOfContext(t *testing.T) {
	const peers = 4
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	for i := range peers * replayRecoveryChallengeLimit {
		want := error(nil)
		if i >= peers+replayRecoveryContextLimit {
			want = ErrReplayRecoveryRateLimited
		}
		r.challengePeer(fmt.Sprintf("peer-%d", i%peers), r.refuse(r.request(false)), want)
	}
}

// A request refused for the budget of its peer is not charged to all of them.
func TestEchoRecoveryPeerOverBudgetIsNotChargedToContext(t *testing.T) {
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	for i := range 2 * replayRecoveryContextLimit {
		want := error(nil)
		if i >= replayRecoveryChallengeLimit {
			want = ErrReplayRecoveryRateLimited
		}
		r.challenge(r.refuse(r.request(false)), want)
	}
	for range replayRecoveryChallengeLimit {
		r.challengePeer("other", r.refuse(r.request(false)), nil)
	}
}

// A request that is too old for the replay window gets no challenge, so that
// old ones cannot use up the budget of a new one again and again.
func TestEchoRecoveryIgnoresRequestsTooOldForWindow(t *testing.T) {
	r := newEchoRecovery(t)
	now := time.Unix(1_800_000_000, 0)
	r.server.replayRecoveryNow = func() time.Time { return now }
	window := int(r.server.replay.size)
	requests := make([]message.Message, window+replayRecoveryChallengeLimit)
	for i := range requests {
		requests[i] = r.request(false)
	}
	old, newest := requests[:replayRecoveryChallengeLimit], requests[len(requests)-1]
	for _, request := range old {
		r.challenge(r.refuse(request), nil)
	}
	r.challenge(r.refuse(newest), ErrReplayRecoveryRateLimited)
	now = now.Add(replayRecoveryChallengeWindow)
	for _, request := range old {
		r.challenge(r.refuse(request), ErrReplay)
	}
	if kept := len(r.server.replayRecoveryChallenges); kept != 0 {
		t.Fatalf("%d challenges of old requests are kept, want none", kept)
	}
	r.challenge(r.refuse(newest), nil)
	r.challenge(r.refuse(requests[len(requests)-window]), nil)
}

func TestProcessorLimitsReplayRecoveryChallengesPerContext(t *testing.T) {
	client := newEchoRecoveryContext(t, []byte("client"), []byte("server"), false)
	server := newEchoRecoveryContext(t, []byte("server"), []byte("client"), true)
	now := time.Unix(1_800_000_000, 0)
	server.replayRecoveryNow = func() time.Time { return now }
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{server}})
	if err != nil {
		t.Fatal(err)
	}

	for sequence := range replayRecoveryChallengeLimit + 1 {
		request, _, protectErr := client.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{byte(sequence + 1)},
		})
		if protectErr != nil {
			t.Fatal(protectErr)
		}
		_, securityContext, exchange, processErr := processor.ProcessIncomingRequest(request)
		if securityContext != nil || exchange.responseState != nil {
			t.Fatal("rate-limited challenge request unexpectedly produced an exchange")
		}
		if !errors.Is(processErr, ErrReplayRecoveryRequired) {
			t.Fatalf("request %d error = %v, want ErrReplayRecoveryRequired", sequence, processErr)
		}
		_, handled, challengeErr := ProtectReplayRecoveryResponse(processErr, message.Message{
			Type: message.Acknowledgement, MessageID: request.MessageID, Token: request.Token,
		})
		if sequence < replayRecoveryChallengeLimit {
			if challengeErr != nil || !handled {
				t.Fatalf("challenge %d: handled=%t, error=%v", sequence, handled, challengeErr)
			}
			continue
		}
		if !handled || !errors.Is(challengeErr, ErrReplayRecoveryRateLimited) {
			t.Fatalf("challenge over limit: handled=%t, error=%v", handled, challengeErr)
		}
	}
	now = now.Add(replayRecoveryChallengeWindow)
	request, _, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{byte(replayRecoveryChallengeLimit + 2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, securityContext, exchange, processErr := processor.ProcessIncomingRequest(request)
	if securityContext != nil || exchange.responseState != nil {
		t.Fatal("request after challenge window unexpectedly produced an exchange")
	}
	if !errors.Is(processErr, ErrReplayRecoveryRequired) {
		t.Fatalf("request after challenge window error = %v, want ErrReplayRecoveryRequired", processErr)
	}
	_, handled, challengeErr := ProtectReplayRecoveryResponse(processErr, message.Message{
		Type: message.Acknowledgement, MessageID: request.MessageID, Token: request.Token,
	})
	if !handled || challengeErr != nil {
		t.Fatalf("challenge after window: handled=%t, error=%v; want allowed", handled, challengeErr)
	}
}

func TestProcessorReplayRecoveryEchoIsContextSpecific(t *testing.T) {
	newPair := func(idContext []byte, requireEcho bool) (*Context, *Context) {
		t.Helper()
		client, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !requireEcho,
			RequireEchoRecovery:          requireEcho,
			MasterSecret:                 []byte("context-specific Echo recovery"),
			IDContext:                    idContext,
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		if err != nil {
			t.Fatal(err)
		}
		server, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !requireEcho,
			RequireEchoRecovery:          requireEcho,
			MasterSecret:                 []byte("context-specific Echo recovery"),
			IDContext:                    idContext,
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		if err != nil {
			t.Fatal(err)
		}
		return client, server
	}
	clientA, serverA := newPair([]byte("A"), true)
	clientB, serverB := newPair([]byte("B"), true)
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{serverA, serverB}})
	if err != nil {
		t.Fatal(err)
	}

	challengeRequest, _, err := clientA.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	challengePlaintext, challengeContext, challengeExchange, processErr := processor.ProcessIncomingRequest(challengeRequest)
	challengeA, ok := ReplayRecoveryEcho(processErr)
	if !ok {
		t.Fatalf("context A challenge error = %v", processErr)
	}
	if challengePlaintext.Code != codes.Empty || challengeContext != nil || len(challengeExchange.RequestPartialIVBytes()) != 0 {
		t.Fatalf("context A challenge dispatched request: %+v, context %p, exchange %+v",
			challengePlaintext, challengeContext, challengeExchange)
	}

	wrongContextRequest, _, err := clientB.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{2},
		Options: message.Options{{ID: message.Echo, Value: challengeA}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongContextPlaintext, wrongContext, wrongContextExchange, processErr := processor.ProcessIncomingRequest(wrongContextRequest)
	challengeB, ok := ReplayRecoveryEcho(processErr)
	if !ok {
		t.Fatalf("context B accepted or did not challenge context A's Echo: %v", processErr)
	}
	if wrongContextPlaintext.Code != codes.Empty || wrongContext != nil ||
		len(wrongContextExchange.RequestPartialIVBytes()) != 0 {
		t.Fatalf("context B dispatched request with context A's Echo: %+v, context %p, exchange %+v",
			wrongContextPlaintext, wrongContext, wrongContextExchange)
	}
	if string(challengeA) == string(challengeB) {
		t.Fatal("independent contexts generated the same replay recovery Echo")
	}

	validContextRequest, _, err := clientB.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{2},
		Options: message.Options{{ID: message.Echo, Value: challengeB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := processor.ProcessIncomingRequest(validContextRequest); err != nil {
		t.Fatalf("recover context B with its own Echo: %v", err)
	}
}

func TestProcessorProcessingErrorClassification(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{server}})
	if err != nil {
		t.Fatal(err)
	}

	malformed := message.Message{
		Code:    codes.GET,
		Options: message.Options{{ID: message.OSCORE, Value: []byte{0x09}}},
	}
	if _, _, _, processErr := processor.ProcessIncomingRequest(malformed); !errors.Is(processErr, ErrInvalidOSCOREOption) ||
		ProcessingErrorCode(processErr) != codes.BadOption {
		t.Fatalf("malformed OSCORE option classification error = %v, code = %v", processErr, ProcessingErrorCode(processErr))
	}

	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
	if err != nil {
		t.Fatal(err)
	}
	invalidCiphertext := protected
	invalidCiphertext.Payload = append([]byte(nil), protected.Payload...)
	invalidCiphertext.Payload[len(invalidCiphertext.Payload)-1] ^= 0xff
	if _, _, _, processErr := processor.ProcessIncomingRequest(invalidCiphertext); processErr == nil ||
		ProcessingErrorCode(processErr) != codes.BadRequest {
		t.Fatalf("invalid ciphertext classification error = %v, code = %v", processErr, ProcessingErrorCode(processErr))
	}

	if _, _, _, processErr := processor.ProcessIncomingRequest(protected); processErr != nil {
		t.Fatalf("process valid request: %v", processErr)
	}
	if _, _, _, processErr := processor.ProcessIncomingRequest(protected); !errors.Is(processErr, ErrReplay) ||
		ProcessingErrorCode(processErr) != codes.Unauthorized {
		t.Fatalf("replayed request classification error = %v, code = %v", processErr, ProcessingErrorCode(processErr))
	}
}

func TestProcessorSupportsProtectedAndPlaintextRequests(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:        []*Context{server},
		PlaintextPolicy: PlaintextAllowed,
	})
	if err != nil {
		t.Fatal(err)
	}

	plaintext := message.Message{Code: codes.GET, Token: message.Token{1}}
	gotPlaintext, context, exchange, err := processor.ProcessIncomingRequest(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if context != nil || len(exchange.RequestPartialIVBytes()) != 0 || gotPlaintext.Code != plaintext.Code {
		t.Fatalf("plaintext result = %+v, context %p, exchange %+v", gotPlaintext, context, exchange)
	}

	protected, clientExchange, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	gotProtected, context, exchange, err := processor.ProcessIncomingRequest(protected)
	if err != nil {
		t.Fatal(err)
	}
	if context != server || gotProtected.Code != codes.GET || len(exchange.RequestPartialIVBytes()) == 0 ||
		string(exchange.RequestPartialIVBytes()) != string(clientExchange.RequestPartialIVBytes()) {
		t.Fatalf("protected result = %+v, context %p, exchange %+v", gotProtected, context, exchange)
	}
}

func TestProcessorRequiresOSCOREOrRejectsPlaintext(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	for _, cfg := range []ProcessorConfig{
		{Contexts: []*Context{server}, PlaintextPolicy: PlaintextDisabled},
	} {
		processor, err := NewProcessor(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = processor.ProcessIncomingRequest(message.Message{Code: codes.GET})
		if !errors.Is(err, ErrPlaintextDisabled) {
			t.Fatalf("strict-policy plaintext error = %v", err)
		}
	}
	if _, err := NewProcessor(ProcessorConfig{PlaintextPolicy: PlaintextDisabled}); err == nil {
		t.Fatal("expected required OSCORE without contexts to fail")
	}
}

func TestProcessorNeverFallsBackAfterOSCOREFailure(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:        []*Context{server},
		PlaintextPolicy: PlaintextAllowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	plaintext, _, _, err := processor.ProcessIncomingRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
	})
	if err != nil || plaintext.Code != codes.GET {
		t.Fatalf("mixed-mode plaintext request = %+v, error %v", plaintext, err)
	}
	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	protected.Payload = append([]byte(nil), protected.Payload...)
	protected.Payload[len(protected.Payload)-1] ^= 0x01
	if plaintext, context, exchange, err := processor.ProcessIncomingRequest(protected); err == nil ||
		plaintext.Code != codes.Empty || context != nil || len(exchange.RequestPartialIVBytes()) != 0 {
		t.Fatal("expected authentication failure")
	}
}

func TestProcessorSelectsContextByKIDAndIDContext(t *testing.T) {
	masterSecret := []byte{1, 2, 3}
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		IDContext:                    []byte{0xa1},
		SenderID:                     []byte{0x10},
		RecipientID:                  []byte{0x20},
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		IDContext:                    []byte{0xa1},
		SenderID:                     []byte{0x20},
		RecipientID:                  []byte{0x10},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherServer, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		IDContext:                    []byte{0xa2},
		SenderID:                     []byte{0x20},
		RecipientID:                  []byte{0x10},
	})
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:        []*Context{server, otherServer},
		PlaintextPolicy: PlaintextAllowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	_, selected, _, err := processor.ProcessIncomingRequest(protected)
	if err != nil {
		t.Fatal(err)
	}
	if selected != server {
		t.Fatalf("selected context %p, want %p", selected, server)
	}

	kidOnlyRequest, _, err := client.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	kidOnlyRequest.Options = CloneOptions(kidOnlyRequest.Options)
	optionIndex, _, err := kidOnlyRequest.Options.Find(message.OSCORE)
	if err != nil {
		t.Fatal(err)
	}
	option, err := UnmarshalOption(kidOnlyRequest.Options[optionIndex].Value)
	if err != nil {
		t.Fatal(err)
	}
	option.IDContext = nil
	option.IDContextSet = false
	kidOnlyValue, err := option.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	kidOnlyRequest.Options[optionIndex].Value = kidOnlyValue

	singleContextProcessor, err := NewProcessor(ProcessorConfig{
		Contexts:        []*Context{server},
		PlaintextPolicy: PlaintextAllowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	plaintext, selected, _, err := singleContextProcessor.ProcessIncomingRequest(kidOnlyRequest)
	if err != nil {
		t.Fatalf("process request with omitted ID Context: %v", err)
	}
	if selected != server {
		t.Fatalf("selected context for KID-only request %p, want %p", selected, server)
	}
	if plaintext.Code != codes.GET {
		t.Fatalf("decrypted KID-only request code = %v, want %v", plaintext.Code, codes.GET)
	}
	if _, _, _, lookupErr := processor.ProcessIncomingRequest(kidOnlyRequest); !errors.Is(lookupErr, ErrAmbiguousContext) {
		t.Fatalf("ambiguous KID-only lookup error = %v, want ErrAmbiguousContext", lookupErr)
	}

	wrongContext, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		IDContext:                    []byte{0xa3},
		SenderID:                     []byte{0x20},
		RecipientID:                  []byte{0x10},
	})
	if err != nil {
		t.Fatal(err)
	}
	noMatch, err := NewProcessor(ProcessorConfig{Contexts: []*Context{wrongContext}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := noMatch.ProcessIncomingRequest(protected); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("context mismatch error = %v, want ErrNoSecurityContext", err)
	}
}

func TestProcessorRejectsInvalidConfiguration(t *testing.T) {
	if _, err := NewProcessor(ProcessorConfig{PlaintextPolicy: PlaintextPolicy(99)}); err == nil {
		t.Fatal("expected invalid plaintext policy to fail")
	}
}

func TestProcessorExplicitPlaintextPolicies(t *testing.T) {
	plaintext := message.Message{Code: codes.GET}
	for _, test := range []struct {
		name         string
		policy       PlaintextPolicy
		plaintextErr error
		protectedErr error
	}{
		{name: "disabled", policy: PlaintextDisabled, plaintextErr: ErrPlaintextDisabled},
		{name: "allowed", policy: PlaintextAllowed},
		{name: "only", policy: PlaintextOnly, protectedErr: ErrOSCOREDisabled},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, server := pairedContexts(t, 0, 0)
			protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET})
			if err != nil {
				t.Fatal(err)
			}
			processor, err := NewProcessor(ProcessorConfig{
				Contexts: []*Context{server}, PlaintextPolicy: test.policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, plaintextErr := processor.ProcessIncomingRequest(plaintext)
			if !errors.Is(plaintextErr, test.plaintextErr) {
				t.Fatalf("plaintext error = %v, want %v", plaintextErr, test.plaintextErr)
			}
			_, _, _, protectedErr := processor.ProcessIncomingRequest(protected)
			if !errors.Is(protectedErr, test.protectedErr) {
				t.Fatalf("protected error = %v, want %v", protectedErr, test.protectedErr)
			}
		})
	}
}

func TestProcessorRemoveContextPreservesInFlightExchange(t *testing.T) {
	clientContext, serverContext := pairedContexts(t, 0, 0)
	clientProcessor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{clientContext}, PlaintextPolicy: PlaintextDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	serverProcessor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{serverContext}, PlaintextPolicy: PlaintextDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	protectedRequest, exchange, err := clientProcessor.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _, serverExchange, err := serverProcessor.ProcessIncomingRequest(protectedRequest)
	if err != nil {
		t.Fatal(err)
	}
	removeErr := clientProcessor.RemoveContext(clientContext.RecipientID(), nil)
	if removeErr != nil {
		t.Fatal(removeErr)
	}
	removeErr = clientProcessor.RemoveContext(clientContext.RecipientID(), nil)
	if !errors.Is(removeErr, ErrNoSecurityContext) {
		t.Fatalf("duplicate removal error = %v, want ErrNoSecurityContext", removeErr)
	}
	_, _, protectErr := clientProcessor.ProtectRequest(message.Message{Code: codes.GET})
	if !errors.Is(protectErr, ErrNoSecurityContext) {
		t.Fatalf("outgoing request after removal error = %v, want ErrNoSecurityContext", protectErr)
	}

	protectedResponse, err := serverContext.ProtectResponse(message.Message{
		Code: codes.Content, Token: request.Token, Payload: []byte("in flight"),
	}, serverExchange)
	if err != nil {
		t.Fatal(err)
	}
	response, err := clientProcessor.UnprotectResponse(protectedResponse, clientContext, exchange)
	if err != nil {
		t.Fatalf("in-flight response after removal failed: %v", err)
	}
	if string(response.Payload) != "in flight" {
		t.Fatalf("response payload = %q, want in flight", response.Payload)
	}

	removeErr = serverProcessor.RemoveContext(serverContext.RecipientID(), nil)
	if removeErr != nil {
		t.Fatal(removeErr)
	}
	_, selectedContext, receivedExchange, processErr := serverProcessor.ProcessIncomingRequest(protectedRequest)
	if !errors.Is(processErr, ErrNoSecurityContext) {
		t.Fatalf("incoming request after removal error = %v, want ErrNoSecurityContext", processErr)
	}
	if selectedContext != nil || receivedExchange.responseState != nil {
		t.Fatal("request after context removal returned authenticated state")
	}
}

func TestProcessorRemoveContextClearsOutgoingBackingArray(t *testing.T) {
	context := newTestContext(t, []byte{0x10}, []byte{0x20})
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{context}})
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.RemoveContext(context.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	if len(processor.outgoingContexts) != 0 {
		t.Fatalf("outgoing context count = %d, want 0", len(processor.outgoingContexts))
	}
	backing := processor.outgoingContexts[:cap(processor.outgoingContexts)]
	if len(backing) != 0 && backing[0] != nil {
		t.Fatal("removed context remains in outgoingContexts backing array")
	}
}

func TestProcessorRemoveContextIsScopedToIDContext(t *testing.T) {
	newContext := func(senderID, recipientID, idContext byte) *Context {
		t.Helper()
		context, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("context removal scope"),
			IDContext:                    []byte{idContext},
			SenderID:                     []byte{senderID},
			RecipientID:                  []byte{recipientID},
		})
		if err != nil {
			t.Fatal(err)
		}
		return context
	}
	clientA, serverA := newContext(1, 2, 0xa1), newContext(2, 1, 0xa1)
	clientB, serverB := newContext(1, 2, 0xa2), newContext(2, 1, 0xa2)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{serverA, serverB}, PlaintextPolicy: PlaintextDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestA, _, err := clientA.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	requestB, _, err := clientB.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.RemoveContext(serverA.RecipientID(), []byte{0xa1}); err != nil {
		t.Fatal(err)
	}
	_, selectedA, exchangeA, processErr := processor.ProcessIncomingRequest(requestA)
	if !errors.Is(processErr, ErrNoSecurityContext) {
		t.Fatalf("removed context request error = %v, want ErrNoSecurityContext", processErr)
	}
	if selectedA != nil || exchangeA.responseState != nil {
		t.Fatal("removed context returned authenticated state")
	}
	_, selectedB, _, processErr := processor.ProcessIncomingRequest(requestB)
	if processErr != nil || selectedB != serverB {
		t.Fatalf("other context after removal = %p, error %v; want %p, nil", selectedB, processErr, serverB)
	}
}

func TestProcessorContextLifecycleConcurrentWithProcessing(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{server}, PlaintextPolicy: PlaintextDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := make([]message.Message, 32)
	for i := range requests {
		protected, _, protectErr := client.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{byte(i + 1)},
		})
		if protectErr != nil {
			t.Fatal(protectErr)
		}
		requests[i] = protected
	}

	errs := make(chan error, len(requests)+128)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		processRequestsDuringContextLifecycle(processor, server, requests, errs)
	}()
	go func() {
		defer wg.Done()
		mutateContextDuringProcessing(processor, server, errs)
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent context lifecycle error: %v", err)
	}
}

func processRequestsDuringContextLifecycle(
	processor *Processor,
	server *Context,
	requests []message.Message,
	errs chan<- error,
) {
	for _, request := range requests {
		plaintext, selectedContext, exchange, err := processor.ProcessIncomingRequest(request)
		switch {
		case err != nil && !errors.Is(err, ErrNoSecurityContext):
			errs <- err
		case err == nil &&
			(plaintext.Code != codes.GET || selectedContext != server || len(exchange.RequestPartialIVBytes()) == 0):
			errs <- ErrInvalidContext
		}
	}
}

func mutateContextDuringProcessing(processor *Processor, server *Context, errs chan<- error) {
	for range 64 {
		if err := processor.AddContext(server); err != nil && !errors.Is(err, ErrInvalidContext) {
			errs <- err
		}
		if err := processor.RemoveContext(server.RecipientID(), nil); err != nil &&
			!errors.Is(err, ErrNoSecurityContext) {
			errs <- err
		}
	}
}

func TestProcessorRejectsDuplicateSenderSecurityContext(t *testing.T) {
	newContext := func(recipientID, masterSalt, idContext []byte) *Context {
		t.Helper()
		context, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("duplicate sender context test"),
			MasterSalt:                   masterSalt,
			IDContext:                    idContext,
			SenderID:                     []byte{1},
			RecipientID:                  recipientID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return context
	}

	first := newContext([]byte{2}, []byte{3}, []byte{4})
	duplicate := newContext([]byte{5}, []byte{3}, []byte{4})
	if _, err := NewProcessor(ProcessorConfig{Contexts: []*Context{first, duplicate}}); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("duplicate sender security context error = %v, want %v", err, ErrInvalidContext)
	}

	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{first}})
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.AddContext(duplicate); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("AddContext duplicate sender security context error = %v, want %v", err, ErrInvalidContext)
	}
	idContext, idContextSet := first.IDContext()
	if !idContextSet {
		t.Fatal("test context has no ID Context")
	}
	if err := processor.RemoveContext(first.RecipientID(), idContext); err != nil {
		t.Fatal(err)
	}
	if err := processor.AddContext(duplicate); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("AddContext retired sender security context error = %v, want %v", err, ErrInvalidContext)
	}
	if err := processor.AddContext(first); err != nil {
		t.Fatalf("re-add exact Context instance: %v", err)
	}

	differentSalt := newContext([]byte{6}, []byte{7}, []byte{4})
	if err := processor.AddContext(differentSalt); err != nil {
		t.Fatalf("AddContext context with different Master Salt: %v", err)
	}
	differentIDContext := newContext([]byte{8}, []byte{3}, []byte{9})
	if err := processor.AddContext(differentIDContext); err != nil {
		t.Fatalf("AddContext context with different ID Context: %v", err)
	}
}

func TestContextShallowCopySharesSenderSequenceState(t *testing.T) {
	original, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shallow copy sender sequence test"),
		MasterSalt:                   []byte{1, 2, 3},
		SenderID:                     []byte{1},
		RecipientID:                  []byte{2},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Exercise a shallow copy without bypassing go vet's copylocks check.
	copiedValue := reflect.New(reflect.TypeOf(original).Elem())
	copiedValue.Elem().Set(reflect.ValueOf(original).Elem())
	copied := copiedValue.Interface().(*Context)

	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{original}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := original.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, encodePartialIV(0)) {
		t.Fatalf("original Partial IV = %x, want 00", first)
	}
	idContext, _ := original.IDContext()
	if removeErr := processor.RemoveContext(original.RecipientID(), idContext); removeErr != nil {
		t.Fatal(removeErr)
	}
	if addErr := processor.AddContext(copied); addErr != nil {
		t.Fatalf("register shallow copy sharing sender state: %v", addErr)
	}
	second, err := copied.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(second, encodePartialIV(1)) {
		t.Fatalf("copied Context Partial IV = %x, want 01", second)
	}
	if removeErr := processor.RemoveContext(copied.RecipientID(), idContext); removeErr != nil {
		t.Fatal(removeErr)
	}
	if addErr := processor.AddContext(original); addErr != nil {
		t.Fatalf("re-register original Context: %v", addErr)
	}
	third, err := original.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(third, encodePartialIV(2)) {
		t.Fatalf("re-registered original Partial IV = %x, want 02", third)
	}
}

func TestProcessorSelectsOutgoingContext(t *testing.T) {
	clientA := newTestContext(t, []byte{0x10}, []byte{0x20})
	serverA := newTestContext(t, []byte{0x20}, []byte{0x10})
	clientB := newTestContext(t, []byte{0x11}, []byte{0x21})
	serverB := newTestContext(t, []byte{0x21}, []byte{0x11})
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:                []*Context{clientA, clientB},
		OutgoingContextSelector: outgoingContextSelector(t, clientA, clientB),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertOutgoingContextSelection(t, processor, "peer-a.example", clientA, serverA)
	assertOutgoingContextSelection(t, processor, "peer-b.example", clientB, serverB)
}

func newTestContext(t *testing.T, senderID, recipientID []byte) *Context {
	t.Helper()
	context, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shared master secret"),
		SenderID:                     senderID,
		RecipientID:                  recipientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return context
}

func outgoingContextSelector(t *testing.T, clientA, clientB *Context) OutgoingContextSelector {
	t.Helper()
	return func(request message.Message, contexts []*Context) (*Context, error) {
		if len(contexts) != 2 {
			t.Fatalf("selector received %d contexts, want 2", len(contexts))
		}
		host, err := request.Options.GetString(message.URIHost)
		if err != nil {
			return nil, err
		}
		switch host {
		case "peer-a.example":
			request.Code = codes.PUT
			request.Options[0].Value[0] = 'x'
			request.Payload[0] = 'x'
			return clientA, nil
		case "peer-b.example":
			return clientB, nil
		default:
			return nil, ErrNoSecurityContext
		}
	}
}

func assertOutgoingContextSelection(t *testing.T, processor *Processor, host string, wantContext, server *Context) {
	t.Helper()
	t.Run(host, func(t *testing.T) {
		request := message.Message{
			Code: codes.GET,
			Options: message.Options{
				{ID: message.URIHost, Value: []byte(host)},
				{ID: message.URIPath, Value: []byte("resource")},
			},
			Payload: []byte("original"),
		}
		protected, selected, _, err := processor.ProtectRequestWithContext(request)
		if err != nil {
			t.Fatal(err)
		}
		if selected != wantContext {
			t.Fatalf("selected context %p, want %p", selected, wantContext)
		}
		if request.Code != codes.GET || string(request.Options[0].Value) != host ||
			string(request.Payload) != "original" {
			t.Fatalf("selector mutated caller request: %+v", request)
		}
		opened, _, err := server.UnprotectRequest(protected)
		if err != nil {
			t.Fatal(err)
		}
		if opened.Code != codes.GET {
			t.Fatalf("opened request code = %v, want GET", opened.Code)
		}
	})
}

func TestProcessorOutgoingSelectorRejectsInvalidSelection(t *testing.T) {
	clientA, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shared master secret"),
		SenderID:                     []byte{0x10},
		RecipientID:                  []byte{0x20},
	})
	if err != nil {
		t.Fatal(err)
	}
	clientB, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shared master secret"),
		SenderID:                     []byte{0x11},
		RecipientID:                  []byte{0x21},
	})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("foreign context"),
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	selectorErr := errors.New("no route for peer")
	tests := []struct {
		name     string
		selector OutgoingContextSelector
		wantErr  error
	}{
		{
			name: "selector error",
			selector: func(message.Message, []*Context) (*Context, error) {
				return nil, selectorErr
			},
			wantErr: selectorErr,
		},
		{
			name: "nil selection",
			selector: func(message.Message, []*Context) (*Context, error) {
				return nil, nil //nolint:nilnil // Verify that a nil successful selection maps to ErrNoSecurityContext.
			},
			wantErr: ErrNoSecurityContext,
		},
		{
			name: "unconfigured context",
			selector: func(message.Message, []*Context) (*Context, error) {
				return foreign, nil
			},
			wantErr: ErrNoSecurityContext,
		},
		{
			name: "mutated context snapshot",
			selector: func(_ message.Message, contexts []*Context) (*Context, error) {
				contexts[0] = foreign
				return foreign, nil
			},
			wantErr: ErrNoSecurityContext,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor, err := NewProcessor(ProcessorConfig{
				Contexts:                []*Context{clientA, clientB},
				OutgoingContextSelector: tt.selector,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := processor.ProtectRequest(message.Message{Code: codes.GET}); !errors.Is(err, tt.wantErr) {
				t.Fatalf("ProtectRequest error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestProcessorOutgoingSelectorConcurrentContextChanges(t *testing.T) {
	clientA := newTestContext(t, []byte{0x10}, []byte{0x20})
	clientB := newTestContext(t, []byte{0x11}, []byte{0x21})
	changing := newTestContext(t, []byte{0x12}, []byte{0x22})
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{clientA, clientB},
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) {
			if len(contexts) < 2 {
				return nil, ErrNoSecurityContext
			}
			for _, context := range contexts {
				if context == nil || len(context.SenderID()) == 0 {
					return nil, ErrInvalidContext
				}
			}
			return contexts[0], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	errs := make(chan error, 256)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 128 {
			_, _, protectErr := processor.ProtectRequest(message.Message{
				Code: codes.GET, Token: message.Token{byte(i + 1)},
			})
			if protectErr != nil {
				errs <- protectErr
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 128 {
			if addErr := processor.AddContext(changing); addErr != nil {
				errs <- addErr
				continue
			}
			if removeErr := processor.RemoveContext(changing.RecipientID(), nil); removeErr != nil {
				errs <- removeErr
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent selection/context change error: %v", err)
	}
}

func TestProcessorRequiresSelectorForMultipleOutgoingContexts(t *testing.T) {
	clientA, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shared master secret"),
		SenderID:                     []byte{0x10},
		RecipientID:                  []byte{0x20},
	})
	if err != nil {
		t.Fatal(err)
	}
	clientB, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("shared master secret"),
		SenderID:                     []byte{0x11},
		RecipientID:                  []byte{0x21},
	})
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{clientA, clientB}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := processor.ProtectRequest(message.Message{Code: codes.GET}); !errors.Is(err, ErrAmbiguousContext) {
		t.Fatalf("ProtectRequest error = %v, want ErrAmbiguousContext", err)
	}
}

// A message does not copy the contexts of the processor, except for the one copy
// that a selector gets.
func TestProcessorAllocationsPerMessage(t *testing.T) {
	const count = 10000
	contexts := make([]*Context, count)
	for i := range contexts {
		context, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("shared master secret"),
			SenderID:                     []byte{0x10},
			RecipientID:                  []byte{0x20},
			IDContext:                    fmt.Append(nil, i),
		})
		if err != nil {
			t.Fatal(err)
		}
		contexts[i] = context
	}
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: contexts,
		OutgoingContextSelector: func(message.Message, []*Context) (*Context, error) {
			return contexts[count-1], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Without an ID Context it matches all of them.
	incoming, _, err := newTestContext(t, []byte{0x20}, []byte{0x10}).ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	const copySize = count * 8
	for _, tt := range []struct {
		name string
		run  func() error
		max  uint64
	}{
		{name: "incoming request", max: copySize / 2, run: func() error {
			if _, _, _, err := processor.ProcessIncomingRequest(incoming); !errors.Is(err, ErrAmbiguousContext) {
				return fmt.Errorf("ProcessIncomingRequest error = %w, want ErrAmbiguousContext", err)
			}
			return nil
		}},
		{name: "limits", max: copySize / 2, run: func() error {
			processor.MaxRequestOverhead(1, false)
			return processor.ValidateQBlock2ObserveWindow(1)
		}},
		{name: "outgoing request", max: copySize * 3 / 2, run: func() error {
			_, _, err := processor.ProtectRequest(message.Message{Code: codes.GET})
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Other goroutines may allocate too, so the best round counts.
			allocated := ^uint64(0)
			for range 16 {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				if err := tt.run(); err != nil {
					t.Fatal(err)
				}
				runtime.ReadMemStats(&after)
				allocated = min(allocated, after.TotalAlloc-before.TotalAlloc)
			}
			if allocated > tt.max {
				t.Fatalf("allocated %d bytes, want at most %d", allocated, tt.max)
			}
		})
	}
}

// What the processor derives from its contexts follows their changes.
func TestProcessorLimitsFollowContextChanges(t *testing.T) {
	newContext := func(id byte, idContext []byte, window uint64) *Context {
		context, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("shared master secret"),
			SenderID:                     []byte{0x10, id},
			RecipientID:                  []byte{0x20, id},
			IDContext:                    idContext,
			QBlock2ObserveWindowSize:     window,
		})
		if err != nil {
			t.Fatal(err)
		}
		return context
	}
	kept := newContext(1, nil, 128)
	changing := newContext(2, []byte("context"), 64)
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{kept}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantOverhead uint32, wantWindow uint64) {
		t.Helper()
		if got := processor.MaxRequestOverhead(1, true); got != wantOverhead {
			t.Fatalf("MaxRequestOverhead = %d, want %d", got, wantOverhead)
		}
		if err := processor.ValidateQBlock2ObserveWindow(wantWindow); err != nil {
			t.Fatalf("ValidateQBlock2ObserveWindow(%d) error = %v", wantWindow, err)
		}
		if err := processor.ValidateQBlock2ObserveWindow(wantWindow + 1); !errors.Is(err, ErrInvalidContext) {
			t.Fatalf("ValidateQBlock2ObserveWindow(%d) error = %v, want ErrInvalidContext", wantWindow+1, err)
		}
	}
	// Marker and header 3, flags and Partial IV 6, Sender ID 2, code 1, tag 8,
	// Observe 5, and 2 for the option.
	const overhead = 3 + 6 + 2 + 1 + 8 + 5 + 2
	check(overhead, 128)
	if err := processor.AddContext(changing); err != nil {
		t.Fatal(err)
	}
	check(overhead+1+uint32(len("context")), 64)
	if err := processor.RemoveContext(changing.RecipientID(), []byte("context")); err != nil {
		t.Fatal(err)
	}
	check(overhead, 128)
}

// A request goes on with the contexts it was selected from: one removed
// meanwhile may protect it, one added meanwhile may not.
func TestProcessorOutgoingSelectorDuringContextChange(t *testing.T) {
	stays := newTestContext(t, []byte{0x10}, []byte{0x20})
	removed := newTestContext(t, []byte{0x11}, []byte{0x21})
	added := newTestContext(t, []byte{0x12}, []byte{0x22})
	for _, tt := range []struct {
		name     string
		change   func(*Processor) error
		selected *Context
		want     error
	}{
		{name: "removed", selected: removed, change: func(p *Processor) error { return p.RemoveContext(removed.RecipientID(), nil) }},
		{name: "added", selected: added, change: func(p *Processor) error { return p.AddContext(added) }, want: ErrNoSecurityContext},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var processor *Processor
			processor, err := NewProcessor(ProcessorConfig{
				Contexts: []*Context{stays, removed},
				OutgoingContextSelector: func(message.Message, []*Context) (*Context, error) {
					return tt.selected, tt.change(processor)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := processor.ProtectRequest(message.Message{Code: codes.GET}); !errors.Is(err, tt.want) {
				t.Fatalf("ProtectRequest error = %v, want %v", err, tt.want)
			}
		})
	}
}
