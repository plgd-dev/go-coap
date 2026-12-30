// Package identityfuzz drives a server connection with random requests of two
// OSCORE identities that use one token, and with random responses of the
// application, and checks that every message of the connection is protected for
// the identity that it was written for.
package identityfuzz

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

const (
	// Token is that of all requests.
	Token = "shared"
	// NoObserve is the Observe value of a message without the option.
	NoObserve = -1

	// maxDepth bounds how deep an action runs within another one.
	maxDepth = 3
	// nobody is the content of a response that belongs to no identity.
	nobody = '-'
)

// Response is a response of the application.
type Response struct {
	Code    codes.Code
	Observe int
	Body    io.ReadSeeker
}

// Conn is the tested connection of the server.
type Conn interface {
	// Receive lets the connection handle a protected request.
	Receive(request message.Message)
	// Write writes a response with Token and the context ctx.
	Write(ctx context.Context, response Response) error
	// Context is that of the connection.
	Context() context.Context
	// Owners returns the Recipient IDs of the clients whose observation, and
	// whose waiting request, the token is, or empty strings, and whether that
	// request is a registration.
	Owners() (observer, waiting string, registers bool)
	// CancelObservation cancels the observation as the application does.
	CancelObservation()
	// Reset lets the client reject a message that was sent.
	Reset()
	// FailNextWrite makes the transport not send the next message.
	FailNextWrite()
}

type client struct {
	id       string
	requests []request
}

// request is a request before it is protected with the Partial IV sequence.
type request struct {
	message  message.Message
	sequence uint64
}

// protect protects r with a new context, which has seen no response: they are
// not sent in the order in which they were protected.
func (c *client) protect(t testing.TB, r request) (*oscore.Context, message.Message, oscore.Exchange) {
	t.Helper()
	securityContext := newContext(t, c.id, "server", r.sequence)
	protected, exchange, err := securityContext.ProtectRequest(r.message)
	require.NoError(t, err)
	return securityContext, protected, exchange
}

// Fuzzer takes random actions on a Conn. The connection calls Handle for a
// request, and Sent for a message before it writes it.
type Fuzzer struct {
	t      testing.TB
	random *rand.Rand
	conn   Conn
	// qBlock is the value of Q-Block2 in a request, or nil.
	qBlock []byte

	// acting is held while an action runs, which guards the fields below. A
	// message sent by another goroutine then is between two payloads.
	acting   sync.Mutex
	depth    int
	contexts []context.Context

	mu      sync.Mutex
	clients [2]*client
	result  Result
}

// Result counts what happened.
type Result struct {
	// Sent is the number of messages sent, Within that of actions taken while
	// a request was handled or a body was read, and Between that of actions
	// taken between two payloads of a body.
	Sent, Within, Between int
}

// Add adds other to r.
func (r *Result) Add(other Result) {
	r.Sent += other.Sent
	r.Within += other.Within
	r.Between += other.Between
}

// clientOf returns the Recipient ID of the client whose request has the context
// ctx, and whether the request is protected.
func clientOf(ctx context.Context) (string, bool) {
	info, _ := oscore.RequestInfoFromContext(ctx)
	return string(info.RecipientID), info.Protected
}

// newContext returns the security context of sender for the peer recipient,
// which protects its next message with the Partial IV sequence.
func newContext(t testing.TB, sender, recipient string, sequence uint64) *oscore.Context {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("identities " + min(sender, recipient)),
		SenderID:                     []byte(sender),
		RecipientID:                  []byte(recipient),
		SenderSequenceNumber:         sequence,
	})
	require.NoError(t, err)
	return securityContext
}

// Processor returns that of the server.
func Processor(t testing.TB) *oscore.Processor {
	t.Helper()
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{newContext(t, "server", "a", 0), newContext(t, "server", "b", 0)},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	return processor
}

// New returns a Fuzzer. qBlock is the value of the Q-Block2 option, NUM 0, for
// a connection that has Q-Block, or nil.
func New(t testing.TB, seed int64, qBlock []byte) *Fuzzer {
	t.Helper()
	return &Fuzzer{
		t: t, qBlock: qBlock,
		// A seed gives the same actions again.
		random:  rand.New(rand.NewSource(seed)), //nolint:gosec
		clients: [2]*client{{id: "a"}, {id: "b"}},
	}
}

// Run takes count actions on conn, and calls settle after each one.
func (f *Fuzzer) Run(conn Conn, count int, settle func()) Result {
	f.conn = conn
	// A response with a token that no request had may be sent in plaintext.
	f.acting.Lock()
	f.request()
	f.acting.Unlock()
	for range count {
		if f.t.Failed() {
			break
		}
		f.acting.Lock()
		f.act()
		f.acting.Unlock()
		settle()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result
}

// chance reports true once in n times. acting must be held.
func (f *Fuzzer) chance(n int) bool {
	return f.random.Intn(n) == 0
}

func (f *Fuzzer) act() {
	if f.depth >= maxDepth {
		return
	}
	f.depth++
	defer func() { f.depth-- }()
	switch f.random.Intn(12) {
	case 0, 1, 2, 3:
		f.request()
	case 4:
		f.conn.CancelObservation()
	case 5:
		f.conn.Reset()
	case 6:
		f.conn.FailNextWrite()
	default:
		f.write()
	}
}

// actWithin takes an action while another one goes on.
func (f *Fuzzer) actWithin() {
	f.mu.Lock()
	f.result.Within++
	f.mu.Unlock()
	f.act()
}

func (f *Fuzzer) request() {
	from := f.clients[f.random.Intn(len(f.clients))]
	msg := message.Message{Code: codes.GET, Token: message.Token(Token)}
	if f.chance(2) {
		msg.Code = codes.FETCH
	}
	if observe := f.random.Intn(5); observe < 4 {
		// A registration more often than a deregistration.
		msg.Options = append(msg.Options, message.Option{ID: message.Observe, Value: [][]byte{nil, {1}}[observe/3]})
	}
	msg.Options = append(msg.Options, message.Option{ID: message.URIPath, Value: []byte("observe")})
	switch f.random.Intn(6) {
	case 0:
		// The next block of a response.
		msg.Options = append(msg.Options, message.Option{ID: message.Block2, Value: []byte{0x10}})
	case 1, 2, 3:
		if f.qBlock != nil {
			msg.Options = append(msg.Options, message.Option{ID: message.QBlock2, Value: f.qBlock})
		}
	}
	f.mu.Lock()
	next := request{message: msg}
	if last := len(from.requests); last > 0 {
		next.sequence = from.requests[last-1].sequence + 1
	}
	from.requests = append(from.requests, next)
	_, protected, _ := from.protect(f.t, next)
	f.mu.Unlock()
	f.conn.Receive(protected)
}

// body returns content for the client, which takes an action while it is read,
// at times.
func (f *Fuzzer) body(client byte) io.ReadSeeker {
	sizes := []int{7, 7, 40, 100, 200}
	body := &hookedBody{ReadSeeker: bytes.NewReader(bytes.Repeat([]byte{client}, sizes[f.random.Intn(len(sizes))]))}
	if f.chance(2) {
		body.left, body.hook = f.random.Intn(4), f.actWithin
	}
	return body
}

// Handle handles a request with the context ctx, which respond answers.
func (f *Fuzzer) Handle(ctx context.Context, respond func(Response)) {
	client, protected := clientOf(ctx)
	require.True(f.t, protected)
	f.contexts = append(f.contexts, context.WithoutCancel(ctx))
	if f.chance(4) {
		f.actWithin()
	}
	switch f.random.Intn(8) {
	case 0, 1, 2, 3:
		respond(Response{Code: codes.Content, Observe: 1, Body: f.body(client[0])})
	case 4:
		respond(Response{Code: codes.Content, Observe: NoObserve, Body: f.body(client[0])})
	case 5:
		respond(Response{Code: codes.Forbidden, Observe: NoObserve, Body: f.body(client[0])})
	default:
		// The answer is left to a separate response, or to none.
	}
}

// write writes a response with the context of any request, or of none.
func (f *Fuzzer) write() {
	observe := NoObserve
	if !f.chance(4) {
		observe = 2 + f.random.Intn(1000)
	}
	ctx, client := f.conn.Context(), f.recipient(observe != NoObserve)
	if len(f.contexts) > 0 && !f.chance(3) {
		// Rather one of the last requests.
		last := f.contexts[max(0, len(f.contexts)-6):]
		ctx = last[f.random.Intn(len(last))]
		client, _ = clientOf(ctx)
	}
	response := Response{Code: codes.Content, Observe: observe, Body: f.body(client[0])}
	// Whether it is sent does not matter, but for whom.
	_ = f.conn.Write(ctx, response)
}

// recipient returns the client for which a response without the context of its
// request is now.
func (f *Fuzzer) recipient(notification bool) string {
	observer, waiting, registers := f.conn.Owners()
	if notification && !registers {
		waiting = ""
	}
	switch {
	case observer == "" && waiting == "" || observer != "" && waiting != "" && observer != waiting:
		return string(nobody)
	case observer != "":
		return observer
	}
	return waiting
}

// Sent checks msg, which the connection is about to write, and takes an action
// at times.
func (f *Fuzzer) Sent(msg message.Message) {
	if !codes.IsResponseClassCode(msg.Code) {
		return
	}
	f.check(msg)
	// Not when the message belongs to a running action.
	if !f.acting.TryLock() {
		return
	}
	defer f.acting.Unlock()
	if !f.chance(3) {
		f.mu.Lock()
		f.result.Between++
		f.mu.Unlock()
		f.act()
	}
}

func (f *Fuzzer) check(msg message.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result.Sent++
	if !msg.Options.HasOption(message.OSCORE) {
		f.t.Errorf("a response with code %v is not protected", msg.Code)
		return
	}
	for _, client := range f.clients {
		for i := len(client.requests) - 1; i >= 0; i-- {
			securityContext, _, exchange := client.protect(f.t, client.requests[i])
			plain, err := securityContext.UnprotectResponse(msg, exchange)
			if err != nil {
				continue
			}
			if len(plain.Payload) > 0 && plain.Payload[0] != client.id[0] {
				f.t.Errorf("content for %q is sent to %q", plain.Payload[0], client.id)
			}
			return
		}
	}
	f.t.Error("no client can read a response")
}

// hookedBody calls hook once, after left other uses.
type hookedBody struct {
	io.ReadSeeker
	left int
	hook func()
}

func (b *hookedBody) use() {
	if b.hook == nil {
		return
	}
	if b.left > 0 {
		b.left--
		return
	}
	hook := b.hook
	b.hook = nil
	hook()
}

func (b *hookedBody) Read(p []byte) (int, error) {
	b.use()
	return b.ReadSeeker.Read(p)
}

func (b *hookedBody) Seek(offset int64, whence int) (int64, error) {
	b.use()
	return b.ReadSeeker.Seek(offset, whence)
}

// roundsVariable names the environment variable with the number of rounds of a
// long run.
const roundsVariable = "GOCOAP_IDENTITY_FUZZ_ROUNDS"

// Rounds returns the number of rounds to run: count, unless the environment
// asks for a long run.
func Rounds(t testing.TB, count int) int {
	t.Helper()
	value := os.Getenv(roundsVariable)
	if value == "" {
		return count
	}
	rounds, err := strconv.Atoi(value)
	require.NoError(t, err)
	return rounds
}
