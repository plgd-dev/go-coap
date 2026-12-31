// Package identityfuzz drives a server connection with random requests of two
// OSCORE identities for two resources that use one token, and with random
// responses of the application, and checks that every message of the connection
// is protected for a request of the identity and for the resource that it was
// written for.
package identityfuzz

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

const (
	// Token is that of all requests.
	Token = "shared"
	// NoObserve is the Observe value of a message without the option.
	NoObserve = -1

	// changedToken is that of requests that make the application notify, and
	// changed is the content of the responses to them.
	changedToken = "changed"
	changed      = '!'
	// blockSize is the size of the blocks of a payload.
	blockSize = 16

	// maxDepth bounds how deep an action runs within another one.
	maxDepth = 3
	// nobody is the content of a response that belongs to no request.
	nobody = '-'
)

// paths are the resources.
var paths = [2]string{"observe", "other"}

// payloadOf returns the payload that names the resource at path. It has two
// blocks, and the last ones of all payloads are the same.
func payloadOf(path string) []byte {
	return fmt.Appendf(nil, "%-*slast", blockSize, path)
}

// PathOf returns the path that names the resource of request, or path when it is
// not known. same reports whether request has the payload.
func PathOf(path string, same func(payload *observationidentity.Payload) bool) string {
	for _, named := range paths {
		if same(observationidentity.NewPayload(message.Message{Code: codes.FETCH, Payload: payloadOf(named)})) {
			return named
		}
	}
	return path
}

// contentOf returns the content of the resource at path for the client with
// the Recipient ID client, or nobody.
func contentOf(client, path string) byte {
	switch {
	case client == "":
		return nobody
	case path == paths[1]:
		return client[0] - 'a' + 'A'
	}
	return client[0]
}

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
	// Waiting returns the request with the token that waits for its answer.
	Waiting() WaitingRequest
	// Observed reports whether the token has an observation.
	Observed() bool
	// CancelObservation cancels the observation as the application does.
	CancelObservation()
	// Reset lets the client reject a message that was sent.
	Reset()
	// FailNextWrite makes the transport not send the next message.
	FailNextWrite()
}

// WaitingRequest is a request with the token that waits for its answer.
type WaitingRequest struct {
	// Client is the Recipient ID of its client, or empty if there is none.
	Client string
	// Path is its path, and Registers tells whether it is a registration.
	Path      string
	Registers bool
	// Unknown tells that the application did not get it yet.
	Unknown bool
	// Ended tells that the token had an observation that ended.
	Ended bool
}

type client struct {
	id       string
	requests []request
	// tag is the Request-Tag of the last payload sent in blocks. One sent in
	// Block1 may have the tag again once the last one is sent.
	tag byte
	// taggedQBlock1 tells that the payload was sent in Q-Block1, which names it
	// by the tag for as long as it is answered again.
	taggedQBlock1 bool
	// upload is the payload of which one block is sent, if any.
	upload *upload
	// finished is the last payload sent as a whole in Q-Block1, if any: a block of
	// it may be sent again.
	finished *upload
	// sending tells that a block is on its way: the next one is sent once it is
	// handled, and the tag is not used again before.
	sending bool
}

// upload is a payload sent in two blocks.
type upload struct {
	message message.Message
	// option is that of the blocks, Block1 or Q-Block1.
	option  message.OptionID
	content byte
	// tag is its Request-Tag.
	tag byte
}

// request is a request before it is protected with the Partial IV sequence.
type request struct {
	message  message.Message
	sequence uint64
	// content is what a response to it has.
	content byte
}

// handled is a request that the application got.
type handled struct {
	// write writes a response with the context of the request.
	write   func(Response) error
	content byte
	code    codes.Code
	observe int
	// changes tells of a request with another token, which made the application
	// notify.
	changes bool
}

// observer is an observer that the application notifies.
type observer struct {
	content byte
	code    codes.Code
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
	// byPayload lets the payload of a FETCH name the resource, not its path.
	byPayload bool
	// refreshing makes all requests registrations of one client for one
	// resource.
	refreshing bool

	// acting is held while an action runs, which guards the fields below. A
	// message sent by another goroutine then is between two payloads.
	acting   sync.Mutex
	depth    int
	requests []handled
	// observers are those that the application was not told have ended.
	observers map[observer]struct{}

	mu      sync.Mutex
	clients [2]*client
	result  Result
}

// Result counts what happened.
type Result struct {
	// Sent is the number of messages sent, Within that of actions taken while
	// a request was handled or a body was read, and Between that of actions
	// taken between two payloads of a body. Arriving is the number of actions
	// taken before the application got a request, and Uploads that of the
	// payloads that arrived in blocks.
	Sent, Within, Between, Arriving, Uploads int
}

// Add adds other to r.
func (r *Result) Add(other Result) {
	r.Sent += other.Sent
	r.Within += other.Within
	r.Between += other.Between
	r.Arriving += other.Arriving
	r.Uploads += other.Uploads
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
// With byPayload, the payload of a FETCH names the resource instead of its path.
func New(t testing.TB, seed int64, qBlock []byte, byPayload bool) *Fuzzer {
	t.Helper()
	return &Fuzzer{
		t: t, qBlock: qBlock, byPayload: byPayload, observers: make(map[observer]struct{}),
		// A seed gives the same actions again.
		random:  rand.New(rand.NewSource(seed)), //nolint:gosec
		clients: [2]*client{{id: "a"}, {id: "b"}},
	}
}

// NewRefreshing returns a Fuzzer whose requests are all the same registration,
// with a payload that is sent as a whole or in blocks, maybe only in part. It
// checks that no notification is refused as one that may be for another observer.
func NewRefreshing(t testing.TB, seed int64, qBlock []byte) *Fuzzer {
	t.Helper()
	f := New(t, seed, qBlock, true)
	f.refreshing = true
	return f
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
	action := f.random.Intn(13)
	if f.refreshing && action >= 4 {
		action = 12
	}
	switch action {
	case 0, 1, 2, 3:
		f.request()
	case 4:
		clear(f.observers)
		f.conn.CancelObservation()
	case 5:
		f.conn.Reset()
	case 6:
		f.conn.FailNextWrite()
	case 7:
		f.change()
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

// Arrived takes an action, at times, before a request that just arrived is
// handled: the application does not know it yet.
func (f *Fuzzer) Arrived() {
	if !f.chance(3) {
		return
	}
	f.mu.Lock()
	f.result.Arriving++
	f.mu.Unlock()
	f.act()
}

// change sends a request with another token, which makes the application notify.
func (f *Fuzzer) change() {
	from := f.clients[f.random.Intn(len(f.clients))]
	f.receive(from, message.Message{
		Code: codes.POST, Token: message.Token(changedToken),
		Options: message.Options{{ID: message.URIPath, Value: []byte(paths[0])}},
	}, changed)
}

// startUpload sends the first block of the payload of msg.
func (f *Fuzzer) startUpload(from *client, msg message.Message, content byte) {
	next := &upload{message: msg, option: message.Block1, content: content}
	if f.qBlock != nil && f.chance(2) {
		next.option = message.QBlock1
	}
	if from.upload != nil || from.tag == 0 || next.option == message.QBlock1 || from.taggedQBlock1 || f.chance(3) {
		from.tag++
	}
	next.tag = from.tag
	from.upload, from.taggedQBlock1 = next, next.option == message.QBlock1
	f.sendBlock(from, next, 0)
}

// completeUpload sends the last block of the upload of from.
func (f *Fuzzer) completeUpload(from *client) {
	sent := from.upload
	from.upload = nil
	f.mu.Lock()
	f.result.Uploads++
	f.mu.Unlock()
	f.sendBlock(from, sent, 1)
	if sent.option == message.QBlock1 {
		from.finished = sent
	}
}

// repeatBlock sends a block of the last finished upload of from again.
func (f *Fuzzer) repeatBlock(from *client) {
	num := byte(0)
	if f.chance(2) {
		num = 1
	}
	f.sendBlock(from, from.finished, num)
}

// sendBlock sends block num of sent, the upload of from.
func (f *Fuzzer) sendBlock(from *client, sent *upload, num byte) {
	msg := sent.message
	block := num << 4
	if num == 0 {
		msg.Payload = msg.Payload[:blockSize]
		block |= 0x08
	} else {
		msg.Payload = msg.Payload[blockSize:]
	}
	options := slices.Concat(msg.Options, message.Options{
		{ID: sent.option, Value: []byte{block}},
		{ID: message.RequestTag, Value: []byte{sent.tag}},
	})
	if sent.option == message.QBlock1 {
		options = append(options, message.Option{ID: message.Size1, Value: []byte{uint8(len(sent.message.Payload) & 0xff)}})
	}
	slices.SortStableFunc(options, func(a, b message.Option) int { return cmp.Compare(a.ID, b.ID) })
	msg.Options = options
	from.sending = true
	f.receive(from, msg, sent.content)
	from.sending = false
}

func (f *Fuzzer) request() {
	from := f.clients[f.random.Intn(len(f.clients))]
	if f.refreshing {
		from = f.clients[0]
	}
	if from.upload != nil && !from.sending && !f.chance(3) {
		f.completeUpload(from)
		return
	}
	if from.finished != nil && !from.sending && f.chance(6) {
		f.repeatBlock(from)
		return
	}
	msg, content := f.newRequest(from)
	if len(msg.Payload) > 0 && !from.sending && f.chance(2) {
		f.startUpload(from, msg, content)
		return
	}
	switch kind := f.random.Intn(6); {
	case kind == 0 && !f.refreshing:
		// The next block of a response.
		msg.Options = append(msg.Options, message.Option{ID: message.Block2, Value: []byte{0x10}})
	case kind <= 3 && f.qBlock != nil:
		msg.Options = append(msg.Options, message.Option{ID: message.QBlock2, Value: f.qBlock})
	}
	f.receive(from, msg, content)
}

// newRequest returns a request of from, without options for blocks, and the
// content of the response to it.
func (f *Fuzzer) newRequest(from *client) (message.Message, byte) {
	msg := message.Message{Code: codes.GET, Token: message.Token(Token)}
	path := paths[0]
	if f.random.Intn(len(paths)) != 0 {
		path = paths[1]
	}
	observe := f.random.Intn(5)
	if f.refreshing {
		path, observe = paths[0], 0
	}
	if f.refreshing || f.chance(2) {
		msg.Code = codes.FETCH
	}
	if observe < 4 {
		// A registration more often than a deregistration.
		msg.Options = append(msg.Options, message.Option{ID: message.Observe, Value: [][]byte{nil, {1}}[observe/3]})
	}
	name := path
	if f.byPayload && msg.Code == codes.FETCH {
		name, msg.Payload = paths[0], payloadOf(path)
	}
	msg.Options = append(msg.Options, message.Option{ID: message.URIPath, Value: []byte(name)})
	return msg, contentOf(from.id, path)
}

// receive protects msg of from, whose response has content, for the connection.
func (f *Fuzzer) receive(from *client, msg message.Message, content byte) {
	f.mu.Lock()
	next := request{message: msg, content: content}
	if last := len(from.requests); last > 0 {
		next.sequence = from.requests[last-1].sequence + 1
	}
	from.requests = append(from.requests, next)
	_, protected, _ := from.protect(f.t, next)
	f.mu.Unlock()
	f.conn.Receive(protected)
}

// body returns a body of content, which takes an action while it is read, at
// times.
func (f *Fuzzer) body(content byte) io.ReadSeeker {
	sizes := []int{7, 7, 40, 100, 200}
	body := &hookedBody{ReadSeeker: bytes.NewReader(bytes.Repeat([]byte{content}, sizes[f.random.Intn(len(sizes))]))}
	if f.chance(2) {
		body.left, body.hook = f.random.Intn(4), f.actWithin
	}
	return body
}

// Handle handles r, which respond answers.
func (f *Fuzzer) Handle(r *pool.Message, respond func(Response)) {
	if string(r.Token()) == changedToken {
		f.requests = append(f.requests, handled{write: f.writeWith(context.WithoutCancel(r.Context())), code: r.Code(), observe: NoObserve, changes: true})
		respond(Response{Code: codes.Changed, Observe: NoObserve, Body: bytes.NewReader([]byte{changed})})
		return
	}
	request := f.handledRequest(r)
	f.requests = append(f.requests, request)
	_, observed := f.observers[request.observer()]
	// The response to a request for a later block registers nothing.
	registers := request.observe == 0 && !r.HasOption(message.Block2)
	if registers {
		f.observers[request.observer()] = struct{}{}
	}
	if f.chance(4) {
		f.actWithin()
	}
	answer := f.answer()
	switch {
	case registers && !observed && answer != nil && answer.Observe == NoObserve:
		// The client does not become an observer.
		delete(f.observers, request.observer())
	case request.observe == 1 && answer != nil && answer.Code == codes.Content:
		delete(f.observers, request.observer())
	}
	if answer != nil {
		answer.Body = f.body(request.content)
		respond(*answer)
	}
}

// handledRequest returns what the application knows of r.
func (f *Fuzzer) handledRequest(r *pool.Message) handled {
	client, protected := clientOf(r.Context())
	require.True(f.t, protected)
	path, err := r.Path()
	require.NoError(f.t, err)
	path = path[1:]
	if f.byPayload && r.Code() == codes.FETCH {
		payload, errR := r.ReadBody()
		require.NoError(f.t, errR)
		path = strings.TrimSpace(string(payload[:blockSize]))
	}
	request := handled{write: f.writeWith(context.WithoutCancel(r.Context())), content: contentOf(client, path), code: r.Code(), observe: NoObserve}
	if observe, errO := r.Observe(); errO == nil {
		request.observe = int(observe)
	}
	return request
}

// answer returns the answer of a handler, without its body, or nil when it is
// left to a separate response, or to none.
func (f *Fuzzer) answer() *Response {
	kind := f.random.Intn(8)
	if f.refreshing {
		kind = 0
	}
	switch kind {
	case 0, 1, 2, 3:
		return &Response{Code: codes.Content, Observe: 1}
	case 4:
		return &Response{Code: codes.Content, Observe: NoObserve}
	case 5:
		return &Response{Code: codes.Forbidden, Observe: NoObserve}
	}
	return nil
}

// observer returns that of the registration or deregistration r.
func (r handled) observer() observer {
	return observer{content: r.content, code: r.code}
}

// anyObserver returns one of the observers of the application, if it has any.
func (f *Fuzzer) anyObserver() (observer, bool) {
	all := slices.SortedFunc(maps.Keys(f.observers), func(a, b observer) int {
		return cmp.Or(cmp.Compare(a.content, b.content), cmp.Compare(a.code, b.code))
	})
	if len(all) == 0 {
		return observer{}, false
	}
	return all[f.random.Intn(len(all))], true
}

// writeWith returns the function that writes a response with ctx.
func (f *Fuzzer) writeWith(ctx context.Context) func(Response) error {
	return func(response Response) error { return f.conn.Write(ctx, response) }
}

// write writes a response with the context of any request, or of none. Without
// the context of a registration, a notification is for any observer that the
// application still has.
func (f *Fuzzer) write() {
	observe := NoObserve
	if f.refreshing || !f.chance(4) {
		observe = 2 + f.random.Intn(1000)
	}
	request, observe, ok := f.exchangeToWrite(observe)
	if !ok {
		return
	}
	if observe == NoObserve && request.observe != NoObserve {
		// It ends the observation, or is the answer to the deregistration.
		delete(f.observers, request.observer())
	}
	response := Response{Code: codes.Content, Observe: observe, Body: f.body(request.content)}
	observed := f.conn.Observed()
	err := request.write(response)
	if f.refreshing && observed && (errors.Is(err, observationidentity.ErrAmbiguousToken) || errors.Is(err, oscore.ErrOSCORERequired)) {
		f.t.Errorf("a notification is refused: %v", err)
	}
	// Otherwise it does not matter whether it is sent, but for whom.
}

// exchangeToWrite returns the request or observer that a response with observe is
// for, with the context of the response, the Observe value to write, and whether
// the application has anything to write.
func (f *Fuzzer) exchangeToWrite(observe int) (handled, int, bool) {
	var request handled
	notified, hasObserver := f.anyObserver()
	if len(f.requests) > 0 && !f.chance(3) {
		// Rather one of the last requests.
		last := f.requests[max(0, len(f.requests)-6):]
		request = last[f.random.Intn(len(last))]
	}
	switch {
	case request.write == nil && !hasObserver:
		content, ok := f.waiting(observe != NoObserve)
		return handled{write: f.writeWith(f.conn.Context()), content: content, observe: NoObserve}, observe, ok
	case request.write == nil:
		request = handled{write: f.writeWith(f.conn.Context()), content: notified.content, code: notified.code}
	case request.changes && !hasObserver:
		return handled{}, observe, false
	case request.changes:
		request = handled{write: request.write, content: notified.content, code: notified.code}
	case observe != NoObserve && request.observe == NoObserve && hasObserver:
		// The request made the application notify the observer.
		request.content = notified.content
	case request.observe == NoObserve:
		observe = NoObserve
	}
	return request, observe, true
}

// waiting returns the content for the request that waits for its answer, when
// the application has no observer, and whether the application may write it.
func (f *Fuzzer) waiting(notification bool) (byte, bool) {
	waiting := f.conn.Waiting()
	if waiting.Unknown {
		// What it writes late for the observer it had is for nobody.
		return nobody, waiting.Ended && !f.conn.Observed()
	}
	content := waiting.contentFor(notification)
	// The application does not write if it has nothing to answer, or if it gave
	// up the observer but could not tell the connection.
	return content, content != nobody || !f.conn.Observed()
}

// contentFor returns the content of a response to w, or of a notification,
// when the application has no observer.
func (w WaitingRequest) contentFor(notification bool) byte {
	if notification && !w.Registers {
		return nobody
	}
	return contentOf(w.Client, w.Path)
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
			if len(plain.Payload) > 0 && plain.Payload[0] != client.requests[i].content {
				f.t.Errorf("content %q is sent as the response to a request for %q", plain.Payload[0], client.requests[i].content)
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
