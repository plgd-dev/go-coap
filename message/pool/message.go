package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/plgd-dev/go-coap/v3/internal/responseprotection"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/pkg/math"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type Encoder interface {
	Size(m message.Message) (int, error)
	Encode(m message.Message, buf []byte) (int, error)
}

type Decoder interface {
	Decode(buf []byte, m *message.Message) (int, error)
}

type Message struct {
	// The low bit marks release; the remaining bits identify the acquisition.
	// Keep the 64-bit atomic first for alignment on 32-bit platforms.
	lifetime atomic.Uint64
	// Context context of request.
	ctx            context.Context
	msg            message.Message
	controlMessage *net.ControlMessage // control message for UDP
	hijacked       atomic.Bool
	isModified     bool
	// valueBuffer is the unused tail of the buffer that holds the option values
	// written by the setters, and valueBufferSize the size it was allocated
	// with. Reset drops it, like the option table and the decoded buffer, so a
	// value retained from an earlier message is never overwritten.
	valueBuffer     []byte
	valueBufferSize int
	// valueBytes counts the option value bytes the setters wrote since Reset.
	valueBytes int
	// valueBufferHint and optionsHint are the option value bytes and the number
	// of options of the previous message, kept by Reset so that the next one
	// allocates its value buffer and option table at once. They retain no data.
	valueBufferHint int
	optionsHint     int
	// setterOptions reports that the setters allocated the option table, so
	// that Reset learns optionsHint only from messages built by them.
	setterOptions      bool
	body               io.ReadSeeker
	sequence           uint64
	matchedByMessageID bool
	responseProtection responseprotection.State
	receivedCtx        context.Context
	// answersRegistration is set and cleared as matchedByMessageID is.
	answersRegistration bool

	// local vars
	bufferUnmarshal []byte
	bufferMarshal   []byte
	// decodeOptions is the option table the decoder fills. It is never handed
	// out: the decoded options are copied to a table of their exact size, so
	// it can be kept across Reset.
	decodeOptions message.Options
}

const (
	// minValueBufferSize and maxValueBufferSize bound the size of a new option
	// value buffer, which doubles from the minimum, unless a single value needs
	// more.
	minValueBufferSize = 16
	maxValueBufferSize = 256
	// minOptionsCapacity and maxOptionsCapacity bound the initial size of the
	// option table of the setters.
	minOptionsCapacity = 4
	maxOptionsCapacity = 16
	// decodeOptionsCapacity is the initial size of decodeOptions, and
	// maxDecodeOptionsCapacity the largest one Reset keeps.
	decodeOptionsCapacity    = 16
	maxDecodeOptionsCapacity = 64
)

// emptyValueBuffer is the value buffer of a message that has not written an
// option value yet. Its length and capacity are zero, so nothing is ever
// written through it, but a zero-length value taken from it is not nil.
var emptyValueBuffer = []byte{}

// NewMessage creates a message. The option table, the option value buffer, the
// decode buffer and the marshal buffer are allocated on first use.
func NewMessage(ctx context.Context) *Message {
	return &Message{
		ctx: ctx,
		msg: message.Message{
			MessageID: -1,
			Type:      message.Unset,
		},
	}
}

// prepareOptions gives a message whose option table or value buffer Reset
// dropped new ones, so that adding options does not grow the table one element
// at a time and an empty value is not nil. It allocates no value buffer: the
// first value that needs bytes does.
func (r *Message) prepareOptions() {
	if r.msg.Options == nil {
		r.msg.Options = make(message.Options, 0, max(r.optionsHint, minOptionsCapacity))
		r.setterOptions = true
	}
	if r.valueBuffer == nil {
		r.valueBuffer = emptyValueBuffer
	}
}

// growValueBuffer makes room for n bytes of option values. It allocates a new
// buffer instead of extending the current one, so option values already
// handed out keep their bytes. The first buffer of a message has room for the
// option values of the previous message; each next one doubles.
func (r *Message) growValueBuffer(n int) {
	if len(r.valueBuffer) >= n {
		return
	}
	size := 2 * r.valueBufferSize
	if r.valueBufferSize == 0 {
		size = r.valueBufferHint
	}
	size = max(min(max(size, minValueBufferSize), maxValueBufferSize), n)
	r.valueBuffer = make([]byte, size)
	r.valueBufferSize = size
}

// useValueBuffer marks the first n bytes of the value buffer as used by option
// values.
func (r *Message) useValueBuffer(n int) {
	r.valueBuffer = r.valueBuffer[n:]
	r.valueBytes += n
}

func (r *Message) Context() context.Context {
	return r.ctx
}

// Generation identifies the current acquisition of this message from a pool.
// Capture it before transferring ownership to a handler.
func (r *Message) Generation() uint64 {
	return r.lifetime.Load() >> 1
}

func (r *Message) SetContext(ctx context.Context) {
	r.ctx = ctx
}

// SetMessage replaces the message with msg. It copies the option table but not
// the option values, the token or the payload: the message refers to the
// caller's bytes, which must not change while the message uses them. Each
// option value is capped at its length, so appending to it allocates.
// The sequence number the transport gave the message on receipt is kept, so
// a message that is replaced in place, such as an OSCORE request or response
// replaced by its plaintext, keeps its place in the order of receipt. So is its
// ResponseProtection: what replaces a plaintext response is not protected
// either.
func (r *Message) SetMessage(msg message.Message) {
	// copy options to avoid sharing the same underlying array
	msg.Options = append([]message.Option(nil), msg.Options...)
	// Cap each value at its length, so that appending to one of them cannot
	// write over a neighbouring value from the same caller buffer.
	for i, opt := range msg.Options {
		msg.Options[i].Value = opt.Value[:len(opt.Value):len(opt.Value)]
	}
	sequence, protection, receivedCtx := r.sequence, r.responseProtection, r.receivedCtx
	r.Reset()
	r.sequence, r.responseProtection, r.receivedCtx = sequence, protection, receivedCtx
	r.msg = msg
	if len(msg.Payload) > 0 {
		r.body = bytes.NewReader(msg.Payload)
	}
	r.isModified = true
}

func (r *Message) SetControlMessage(cm *net.ControlMessage) {
	r.controlMessage = cm
}

func (r *Message) ControlMessage() *net.ControlMessage {
	return r.controlMessage
}

// UpsertControlMessage set value only when origin value is not set.
func (r *Message) UpsertControlMessage(cm *net.ControlMessage) {
	if r.controlMessage != nil {
		return
	}
	r.SetControlMessage(cm)
}

// SetMessageID only 0 to 2^16-1 are valid.
func (r *Message) SetMessageID(mid int32) {
	r.msg.MessageID = mid
	r.isModified = true
}

// UpsertMessageID set value only when origin value is invalid. Only 0 to 2^16-1 values are valid.
func (r *Message) UpsertMessageID(mid int32) {
	if message.ValidateMID(r.msg.MessageID) {
		return
	}
	r.SetMessageID(mid)
}

// MessageID returns 0 to 2^16-1 otherwise it contains invalid value.
func (r *Message) MessageID() int32 {
	return r.msg.MessageID
}

func (r *Message) SetType(typ message.Type) {
	r.msg.Type = typ
	r.isModified = true
}

// UpsertType set value only when origin value is invalid. Only 0 to 2^8-1 values are valid.
func (r *Message) UpsertType(typ message.Type) {
	if message.ValidateType(r.msg.Type) {
		return
	}
	r.SetType(typ)
}

func (r *Message) Type() message.Type {
	return r.msg.Type
}

// Reset clear message for next reuse
func (r *Message) Reset() {
	r.msg.Token = nil
	r.msg.Code = codes.Empty
	// A caller may retain the option table, an option value, the token or a
	// body reader of this message. Drop every buffer they refer to instead of
	// reusing it, so they never see a later message's bytes; the next write or
	// decode allocates new ones.
	if r.valueBytes > 0 {
		r.valueBufferHint = min(r.valueBytes, maxValueBufferSize)
	}
	if r.setterOptions {
		r.optionsHint = min(len(r.msg.Options), maxOptionsCapacity)
		r.setterOptions = false
	}
	r.msg.Options = nil
	r.msg.MessageID = -1
	r.msg.Type = message.Unset
	r.msg.Payload = nil
	r.valueBuffer = nil
	r.valueBufferSize = 0
	r.valueBytes = 0
	r.body = nil
	r.isModified = false
	r.controlMessage = nil
	r.matchedByMessageID = false
	r.responseProtection = responseprotection.Undecided
	r.receivedCtx = nil
	r.answersRegistration = false
	r.sequence = 0
	if cap(r.bufferMarshal) > 1024 {
		r.bufferMarshal = nil
	}
	r.bufferUnmarshal = nil
	if cap(r.decodeOptions) > maxDecodeOptionsCapacity {
		r.decodeOptions = nil
	}
}

func (r *Message) Path() (string, error) {
	return r.msg.Options.Path()
}

func (r *Message) Queries() ([]string, error) {
	return r.msg.Options.Queries()
}

func (r *Message) Remove(opt message.OptionID) {
	r.msg.Options = r.msg.Options.Remove(opt)
	r.isModified = true
}

func (r *Message) Token() message.Token {
	if r.msg.Token == nil {
		return nil
	}
	token := make(message.Token, 0, 8)
	token = append(token, r.msg.Token...)
	return token
}

func (r *Message) SetToken(token message.Token) {
	if token == nil {
		r.msg.Token = nil
		return
	}
	// A decoded token is part of the decoded buffer, so writing over it in place
	// would change the bytes of options and payload that follow it.
	r.msg.Token = append(make(message.Token, 0, len(token)), token...)
}

func (r *Message) ResetOptionsTo(in message.Options) {
	if len(in) > 0 {
		r.prepareOptions()
		if cap(r.msg.Options) < len(in) {
			r.msg.Options = make(message.Options, 0, len(in))
			r.setterOptions = true
		}
	}
	opts, used, err := r.msg.Options.ResetOptionsTo(r.valueBuffer, in)
	if errors.Is(err, message.ErrTooSmall) {
		r.growValueBuffer(used)
		opts, used, err = r.msg.Options.ResetOptionsTo(r.valueBuffer, in)
	}
	if err != nil {
		panic(fmt.Errorf("cannot reset options to: %w", err))
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	if len(in) > 0 {
		r.isModified = true
	}
}

// Options returns the options of the message. The returned slice and the option
// values stay valid after the message is reset or released to the pool: neither
// is written to again. A later change to the options of this same message, before
// it is reset, may change them. Appending to an option value never changes the
// bytes of another value.
func (r *Message) Options() message.Options {
	return r.msg.Options
}

// SetPath stores the given path within URI-Path options.
//
// Empty segments are kept: "/a/" and "/a//b" are not the same paths as "/a"
// and "/a/b", and a mux.Router route "/a" does not match "/a/". Normalize the
// path first if repeated or trailing slashes should not be significant.
// "/" removes all URI-Path options, while "" leaves them unchanged.
//
// The value is stored by the algorithm described in RFC7252 and
// using the internal buffer. If the path is too long, but valid
// (URI-Path segments must have maximal length of 255) the internal
// buffer is expanded.
// If the path is too long, but not valid then the function returns
// ErrInvalidValueLength error. A path of more than 8192 segments returns
// message.ErrTooManyOptions.
func (r *Message) SetPath(p string) error {
	r.prepareOptions()
	// The segments of p never need more bytes than p itself, so make room up
	// front instead of computing the exact size and trying again.
	r.growValueBuffer(len(p))
	opts, used, err := r.msg.Options.SetPath(r.valueBuffer, p)
	if err != nil {
		return fmt.Errorf("cannot set path: %w", err)
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	r.isModified = true
	return nil
}

// MustSetPath calls SetPath and panics if it returns an error.
func (r *Message) MustSetPath(p string) {
	if err := r.SetPath(p); err != nil {
		panic(err)
	}
}

func (r *Message) Code() codes.Code {
	return r.msg.Code
}

func (r *Message) SetCode(code codes.Code) {
	r.msg.Code = code
	r.isModified = true
}

// AddETag appends value to existing ETags.
//
// Option definition:
// - format: opaque, length: 1-8, repeatable
func (r *Message) AddETag(value []byte) error {
	if !message.VerifyOptLen(message.ETag, len(value)) {
		return message.ErrInvalidValueLength
	}
	r.AddOptionBytes(message.ETag, value)
	return nil
}

// SetETag inserts/replaces ETag option(s).
//
// After a successful call only a single ETag value will remain.
func (r *Message) SetETag(value []byte) error {
	if !message.VerifyOptLen(message.ETag, len(value)) {
		return message.ErrInvalidValueLength
	}
	r.SetOptionBytes(message.ETag, value)
	return nil
}

// ETag returns first ETag value. The value stays valid after the message is
// reset or released, as described for Options.
func (r *Message) ETag() ([]byte, error) {
	return r.GetOptionBytes(message.ETag)
}

// ETags returns all ETag values
//
// Writes ETag values to output array, returns number of written values or error.
func (r *Message) ETags(b [][]byte) (int, error) {
	return r.GetOptionAllBytes(message.ETag, b)
}

// SetEcho replaces the Echo option with an opaque value of 1-40 bytes (RFC 9175).
func (r *Message) SetEcho(value []byte) error {
	if !message.VerifyOptLen(message.Echo, len(value)) {
		return message.ErrInvalidValueLength
	}
	r.SetOptionBytes(message.Echo, value)
	return nil
}

// Echo returns the Echo value.
func (r *Message) Echo() ([]byte, error) {
	return r.GetOptionBytes(message.Echo)
}

// AddRequestTag appends an opaque Request-Tag value of 0-8 bytes (RFC 9175).
func (r *Message) AddRequestTag(value []byte) error {
	if !message.VerifyOptLen(message.RequestTag, len(value)) {
		return message.ErrInvalidValueLength
	}
	r.AddOptionBytes(message.RequestTag, value)
	return nil
}

// SetRequestTag replaces all Request-Tag options with a single opaque value of
// 0-8 bytes. An empty value sets an empty tag; use Remove to omit the option.
func (r *Message) SetRequestTag(value []byte) error {
	if !message.VerifyOptLen(message.RequestTag, len(value)) {
		return message.ErrInvalidValueLength
	}
	r.SetOptionBytes(message.RequestTag, value)
	return nil
}

// RequestTag returns the first Request-Tag value.
func (r *Message) RequestTag() ([]byte, error) {
	return r.GetOptionBytes(message.RequestTag)
}

// RequestTags writes all Request-Tag values to b and returns their count or an error.
func (r *Message) RequestTags(b [][]byte) (int, error) {
	return r.GetOptionAllBytes(message.RequestTag, b)
}

// AddQuery appends query as a URI-Query option. It returns an error, and leaves
// the message unchanged, when query is longer than the option allows
// (RFC 7252 section 5.10).
func (r *Message) AddQuery(query string) error {
	return r.AddOptionString(message.URIQuery, query)
}

func (r *Message) GetOptionUint32(id message.OptionID) (uint32, error) {
	return r.msg.Options.GetUint32(id)
}

// SetOptionString replaces every option opt with value. It returns an error, and
// leaves the message unchanged, when opt is a string option of RFC 7252
// section 5.10 and the length of value is outside its range, or when
// value is "." or ".." for Uri-Path or Location-Path.
func (r *Message) SetOptionString(opt message.OptionID, value string) error {
	r.prepareOptions()
	opts, used, err := r.msg.Options.SetString(r.valueBuffer, opt, value)
	if errors.Is(err, message.ErrTooSmall) {
		r.growValueBuffer(used)
		opts, used, err = r.msg.Options.SetString(r.valueBuffer, opt, value)
	}
	if err != nil {
		return fmt.Errorf("cannot set string option: %w", err)
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	r.isModified = true
	return nil
}

// AddOptionString appends value as an option opt. It returns an error, and
// leaves the message unchanged, when opt is a string option of RFC 7252
// section 5.10 and the length of value is outside its range, or when
// value is "." or ".." for Uri-Path or Location-Path.
func (r *Message) AddOptionString(opt message.OptionID, value string) error {
	r.prepareOptions()
	opts, used, err := r.msg.Options.AddString(r.valueBuffer, opt, value)
	if errors.Is(err, message.ErrTooSmall) {
		r.growValueBuffer(used)
		opts, used, err = r.msg.Options.AddString(r.valueBuffer, opt, value)
	}
	if err != nil {
		return fmt.Errorf("cannot add string option: %w", err)
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	r.isModified = true
	return nil
}

// AddOptionBytes appends value as an option opt. It does not check the length of value:
// use AddOptionString for a string option of RFC 7252 section 5.10, and AddETag for
// ETag and AddRequestTag for Request-Tag.
func (r *Message) AddOptionBytes(opt message.OptionID, value []byte) {
	r.prepareOptions()
	r.growValueBuffer(len(value))
	n := copy(r.valueBuffer, value)
	v := r.valueBuffer[:n:n]
	r.msg.Options = r.msg.Options.Add(message.Option{ID: opt, Value: v})
	r.useValueBuffer(n)
	r.isModified = true
}

// SetOptionBytes replaces every option opt with value. It does not check the length of value:
// use SetOptionString for a string option of RFC 7252 section 5.10, and SetETag for
// ETag, SetEcho for Echo and SetRequestTag for Request-Tag.
func (r *Message) SetOptionBytes(opt message.OptionID, value []byte) {
	r.prepareOptions()
	r.growValueBuffer(len(value))
	n := copy(r.valueBuffer, value)
	v := r.valueBuffer[:n:n]
	r.msg.Options = r.msg.Options.Set(message.Option{ID: opt, Value: v})
	r.useValueBuffer(n)
	r.isModified = true
}

// GetOptionBytes gets bytes of the first option with given ID. The returned
// value stays valid after the message is reset or released, as described for
// Options.
func (r *Message) GetOptionBytes(id message.OptionID) ([]byte, error) {
	return r.msg.Options.GetBytes(id)
}

// GetOptionAllBytes gets array of bytes of all options with given ID.
func (r *Message) GetOptionAllBytes(id message.OptionID, b [][]byte) (int, error) {
	return r.msg.Options.GetBytess(id, b)
}

// SetOptionUint32 sets option opt to value. It panics when value needs more bytes
// than a known uint option allows, e.g. a Hop-Limit over 255. Check a value that
// comes from a peer first: GetOptionUint32 may return one that is too long, from
// a malformed option. Options.SetUint32 returns message.ErrInvalidValueLength
// instead of panicking.
func (r *Message) SetOptionUint32(opt message.OptionID, value uint32) {
	r.prepareOptions()
	opts, used, err := r.msg.Options.SetUint32(r.valueBuffer, opt, value)
	if errors.Is(err, message.ErrTooSmall) {
		r.growValueBuffer(used)
		opts, used, err = r.msg.Options.SetUint32(r.valueBuffer, opt, value)
	}
	if err != nil {
		panic(fmt.Errorf("cannot set uint32 option: %w", err))
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	r.isModified = true
}

// AddOptionUint32 adds option opt with value. It panics when value needs more bytes
// than a known uint option allows, e.g. a Hop-Limit over 255. Check a value that
// comes from a peer first: GetOptionUint32 may return one that is too long, from
// a malformed option. Options.AddUint32 returns message.ErrInvalidValueLength
// instead of panicking.
func (r *Message) AddOptionUint32(opt message.OptionID, value uint32) {
	r.prepareOptions()
	opts, used, err := r.msg.Options.AddUint32(r.valueBuffer, opt, value)
	if errors.Is(err, message.ErrTooSmall) {
		r.growValueBuffer(used)
		opts, used, err = r.msg.Options.AddUint32(r.valueBuffer, opt, value)
	}
	if err != nil {
		panic(fmt.Errorf("cannot add uint32 option: %w", err))
	}
	r.msg.Options = opts
	r.useValueBuffer(used)
	r.isModified = true
}

func (r *Message) ContentFormat() (message.MediaType, error) {
	v, err := r.GetOptionUint32(message.ContentFormat)
	return math.CastTo[message.MediaType](v), err
}

func (r *Message) HasOption(id message.OptionID) bool {
	return r.msg.Options.HasOption(id)
}

func (r *Message) SetContentFormat(contentFormat message.MediaType) {
	r.SetOptionUint32(message.ContentFormat, uint32(contentFormat))
}

// SetObserve sets Observe option. Only the 24 least significant bits of observe
// are used, as described at message.Options.SetObserve.
func (r *Message) SetObserve(observe uint32) {
	r.SetOptionUint32(message.Observe, observe)
}

func (r *Message) Observe() (uint32, error) {
	return r.GetOptionUint32(message.Observe)
}

// SetAccept sets accept option.
func (r *Message) SetAccept(contentFormat message.MediaType) {
	r.SetOptionUint32(message.Accept, uint32(contentFormat))
}

// Accept gets accept option.
func (r *Message) Accept() (message.MediaType, error) {
	v, err := r.GetOptionUint32(message.Accept)
	return math.CastTo[message.MediaType](v), err
}

func (r *Message) BodySize() (int64, error) {
	if r.body == nil {
		return 0, nil
	}
	orig, err := r.body.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	_, err = r.body.Seek(0, io.SeekStart)
	if err != nil {
		return 0, err
	}
	size, err := r.body.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	_, err = r.body.Seek(orig, io.SeekStart)
	if err != nil {
		return 0, err
	}
	return size, nil
}

func (r *Message) SetBody(s io.ReadSeeker) {
	r.body = s
	r.isModified = true
}

// Body returns the body of the message. The reader of a decoded body reads a
// copy of the received data that stays valid after the message is reset or
// released. A reader set by SetBody is the caller's, and the message does not
// change it beyond reading it when it is marshaled.
func (r *Message) Body() io.ReadSeeker {
	return r.body
}

func (r *Message) SetSequence(seq uint64) {
	r.sequence = seq
}

func (r *Message) Sequence() uint64 {
	return r.sequence
}

// SetMatchedByMessageID stores transient transport state for a MID-matched message.
func (r *Message) SetMatchedByMessageID(matched bool) {
	r.matchedByMessageID = matched
}

// MatchedByMessageID reports whether the transport matched this message by MID
// to a request of its own: an empty acknowledgement or reset with the message
// ID of that request, or a piggybacked response with that message ID and the
// token of the request. The transport sets it on receipt; it stays set while
// handlers run, and Reset clears it.
func (r *Message) MatchedByMessageID() bool {
	return r.matchedByMessageID
}

// SetResponseProtection stores how a connection with OSCORE accepted the
// message, a received response.
func (r *Message) SetResponseProtection(state responseprotection.State) {
	r.responseProtection = state
}

// ResponseProtection returns how a connection with OSCORE accepted the message,
// if it is a received response. Unlike a value of the context, it does not
// change when a processor of received messages replaces the context. Clone
// copies it, SetMessage keeps it and Reset clears it.
func (r *Message) ResponseProtection() responseprotection.State {
	return r.responseProtection
}

// SetReceivedContext stores transient transport state: the context of a
// received message before the application, which may replace it with
// SetContext, gets the message.
func (r *Message) SetReceivedContext(ctx context.Context) {
	r.receivedCtx = ctx
}

// ReceivedContext returns the context set by SetReceivedContext, or nil.
// SetContext and SetMessage keep it, Clone copies it and Reset clears it.
func (r *Message) ReceivedContext() context.Context {
	return r.receivedCtx
}

// SetAnswersRegistration stores transient transport state for a message that
// answers an Observe registration (see AnswersRegistration).
func (r *Message) SetAnswersRegistration(answers bool) {
	r.answersRegistration = answers
}

// AnswersRegistration reports whether the request that the transport matched
// this message to by message ID registers an observation or refreshes its
// registration (RFC 7641 section 3.3.1), or asks for the next block of the
// response to such a request: the message then does not answer a
// later deregistration with the same token. With OSCORE it also reports that
// for a response that refuses such a request and that was verified with the
// exchange of it, e.g. a separate response, and over UDP and DTLS for a
// notification. Without OSCORE a separate response
// cannot be told so. Like MatchedByMessageID, it is set on receipt, and Reset
// clears it.
func (r *Message) AnswersRegistration() bool {
	return r.answersRegistration
}

// Hijack takes ownership of a received message from the transport, which then
// does not release it through ReleaseMessageIfNotHijacked; the new owner may
// release it with ReleaseMessage when done. A handler must call it before it
// returns. Responses written via the ResponseWriter are always released by the
// transport: ReleaseMessage ignores Hijack.
func (r *Message) Hijack() {
	r.hijacked.Store(true)
}

func (r *Message) IsHijacked() bool {
	return r.hijacked.Load()
}

func (r *Message) IsModified() bool {
	return r.isModified
}

func (r *Message) SetModified(b bool) {
	r.isModified = b
}

func (r *Message) String() string {
	return r.msg.String()
}

func (r *Message) ReadBody() ([]byte, error) {
	if r.Body() == nil {
		return nil, nil
	}
	size, err := r.BodySize()
	if err != nil {
		return nil, err
	}
	if size == 0 {
		return nil, nil
	}
	_, err = r.Body().Seek(0, io.SeekStart)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 1024)
	if int64(len(payload)) < size {
		payload = make([]byte, size)
	}
	n, err := io.ReadFull(r.Body(), payload)
	if (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) && int64(n) == size {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return payload[:n], nil
}

func (r *Message) toMessage() (message.Message, error) {
	payload, err := r.ReadBody()
	if err != nil {
		return message.Message{}, err
	}
	m := r.msg
	m.Payload = payload
	return m, nil
}

// MarshalWithEncoder encodes the message. The returned bytes are a buffer of
// the message, valid only until the next MarshalWithEncoder or Reset of the
// message: copy them to keep them longer.
func (r *Message) MarshalWithEncoder(encoder Encoder) ([]byte, error) {
	msg, err := r.toMessage()
	if err != nil {
		return nil, err
	}
	size, err := encoder.Size(msg)
	if err != nil {
		return nil, err
	}
	if len(r.bufferMarshal) < size {
		r.bufferMarshal = append(r.bufferMarshal, make([]byte, size-len(r.bufferMarshal))...)
	}
	n, err := encoder.Encode(msg, r.bufferMarshal)
	if err != nil {
		return nil, err
	}
	r.bufferMarshal = r.bufferMarshal[:n]
	return r.bufferMarshal, nil
}

func (r *Message) decode(decoder Decoder) (int, error) {
	if r.decodeOptions == nil {
		r.decodeOptions = make(message.Options, 0, decodeOptionsCapacity)
	}
	for {
		r.msg.Options = r.decodeOptions[:0]
		n, err := decoder.Decode(r.bufferUnmarshal, &r.msg)
		if errors.Is(err, message.ErrOptionsTooSmall) {
			// The decoder needs room for more options than the table can hold.
			size := cap(r.decodeOptions)
			if size < message.MaxDecodedOptions {
				// increase buffer size and try again
				size = min(max(2*size, decodeOptionsCapacity), message.MaxDecodedOptions)
				r.decodeOptions = make(message.Options, 0, size)
				continue
			}
			n, err = -1, message.ErrTooManyOptions
		}
		if err == nil && len(r.msg.Options) > message.MaxDecodedOptions {
			// A decoder may grow the table itself instead of asking for a
			// larger one.
			n, err = -1, message.ErrTooManyOptions
		}
		decoded := r.msg.Options
		// Hand out a table of the exact size, and clear the reused one so that
		// it does not keep the decoded buffer alive. A message that failed to
		// decode keeps no options.
		r.msg.Options = nil
		if err == nil && len(decoded) > 0 {
			r.msg.Options = append(make(message.Options, 0, len(decoded)), decoded...)
		}
		clear(decoded)
		return n, err
	}
}

// UnmarshalWithDecoder decodes data into the message. The options, token and
// body refer to a copy of data, and every call decodes into a new copy and a
// new option table, so what a caller retained from an earlier decode of this
// message keeps its bytes.
func (r *Message) UnmarshalWithDecoder(decoder Decoder, data []byte) (int, error) {
	r.bufferUnmarshal = append(make([]byte, 0, len(data)), data...)
	// A decoder may fail, or find no token or payload, before it sets them, so
	// clear what an earlier decode set. The type and message ID stay: a UDP
	// reply to a message that failed to decode needs them.
	r.msg.Code = codes.Empty
	r.msg.Token = nil
	r.msg.Payload = nil
	r.body = nil
	n, err := r.decode(decoder)
	if err != nil {
		return n, err
	}
	if len(r.msg.Payload) > 0 {
		r.body = bytes.NewReader(r.msg.Payload)
	}
	return n, err
}

func (r *Message) IsSeparateMessage() bool {
	return r.Code() == codes.Empty && r.Token() == nil && r.Type() == message.Acknowledgement && len(r.Options()) == 0 && r.Body() == nil
}

func (r *Message) setupCommon(code codes.Code, path string, token message.Token, opts ...message.Option) error {
	r.SetCode(code)
	r.SetToken(token)
	r.ResetOptionsTo(opts)
	return r.SetPath(path)
}

func (r *Message) SetupGet(path string, token message.Token, opts ...message.Option) error {
	return r.setupCommon(codes.GET, path, token, opts...)
}

func (r *Message) SetupPost(path string, token message.Token, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) error {
	if err := r.setupCommon(codes.POST, path, token, opts...); err != nil {
		return err
	}
	if payload != nil {
		r.SetContentFormat(contentFormat)
		r.SetBody(payload)
	}
	return nil
}

func (r *Message) SetupPut(path string, token message.Token, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) error {
	if err := r.setupCommon(codes.PUT, path, token, opts...); err != nil {
		return err
	}
	if payload != nil {
		r.SetContentFormat(contentFormat)
		r.SetBody(payload)
	}
	return nil
}

func (r *Message) SetupDelete(path string, token message.Token, opts ...message.Option) error {
	return r.setupCommon(codes.DELETE, path, token, opts...)
}

func (r *Message) SetupFetch(path string, token message.Token, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) error {
	if err := r.setupCommon(codes.FETCH, path, token, opts...); err != nil {
		return err
	}
	if payload != nil {
		r.SetContentFormat(contentFormat)
		r.SetBody(payload)
	}
	return nil
}

func (r *Message) SetupPatch(path string, token message.Token, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) error {
	if err := r.setupCommon(codes.PATCH, path, token, opts...); err != nil {
		return err
	}
	if payload != nil {
		r.SetContentFormat(contentFormat)
		r.SetBody(payload)
	}
	return nil
}

func (r *Message) SetupIPatch(path string, token message.Token, contentFormat message.MediaType, payload io.ReadSeeker, opts ...message.Option) error {
	if err := r.setupCommon(codes.IPATCH, path, token, opts...); err != nil {
		return err
	}
	if payload != nil {
		r.SetContentFormat(contentFormat)
		r.SetBody(payload)
	}
	return nil
}

func (r *Message) Clone(msg *Message) error {
	msg.SetCode(r.Code())
	msg.SetToken(r.Token())
	msg.ResetOptionsTo(r.Options())
	msg.SetType(r.Type())
	msg.SetMessageID(r.MessageID())
	msg.SetControlMessage(r.ControlMessage())
	msg.SetSequence(r.Sequence())
	msg.SetResponseProtection(r.ResponseProtection())
	msg.SetReceivedContext(r.ReceivedContext())

	if r.Body() == nil {
		return nil
	}
	buf := bytes.NewBuffer(nil)
	n, err := r.Body().Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	_, err = r.body.Seek(0, io.SeekStart)
	if err != nil {
		return err
	}
	_, err = io.Copy(buf, r.Body())
	if err != nil {
		errs := []error{err}
		_, errS := r.Body().Seek(n, io.SeekStart)
		if errS != nil {
			errs = append(errs, errS)
		}
		return errors.Join(errs...)
	}
	_, err = r.Body().Seek(n, io.SeekStart)
	if err != nil {
		return err
	}
	body := bytes.NewReader(buf.Bytes())
	msg.SetBody(body)
	return nil
}

func (r *Message) IsPing(isTCP bool) bool {
	return r.msg.IsPing(isTCP)
}
