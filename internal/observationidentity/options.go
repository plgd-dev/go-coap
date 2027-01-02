package observationidentity

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/plgd-dev/go-coap/v3/message"
)

// RequestOptions tells what the connection has to know of the options of a
// request after it was handled. It has a fixed size, unlike the options, as the
// peer decides how many of them it sends, and an observation keeps it. Nil is
// that of a request without options.
type RequestOptions struct {
	// resource is the digest of the options that name the resource, without
	// contentFormat and version, those of the options with that name. A digest
	// of no option is zero.
	resource, contentFormat, version optionsDigest
	// upload is the digest of all options but Q-Block1 of a request with
	// Q-Block1.
	upload     optionsDigest
	observe    uint32
	observeErr error
	hasObserve bool
	hasQBlock1 bool
}

type optionsDigest [sha256.Size]byte

// NewRequestOptions returns what is kept of options.
func NewRequestOptions(options message.Options) *RequestOptions {
	is := func(id message.OptionID) func(message.OptionID) bool {
		return func(other message.OptionID) bool { return other == id }
	}
	o := &RequestOptions{
		resource:      digestOptions(options, namesResource),
		contentFormat: digestOptions(options, is(message.ContentFormat)),
		version:       digestOptions(options, is(message.OCFContentFormatVersion)),
		hasObserve:    options.HasOption(message.Observe),
		hasQBlock1:    options.HasOption(message.QBlock1),
	}
	o.observe, o.observeErr = options.Observe()
	if o.hasQBlock1 {
		o.upload = digestOptions(options, func(id message.OptionID) bool { return id != message.QBlock1 })
	}
	return o
}

// namesResource reports whether the option id names the resource of a request.
// Those do not that oscore.MatchesObserveRegistration ignores, or that only tell
// how the request or its response is transferred: those of block-wise transfers,
// Hop-Limit (RFC 8768) and the elective NoCacheKey options, such as Echo.
// Content-Format and OCF-Content-Format-Version are told apart from the others.
func namesResource(id message.OptionID) bool {
	switch id {
	case message.Observe, message.ETag, message.RequestTag,
		message.Block1, message.Block2, message.QBlock1, message.QBlock2, message.HopLimit, message.OSCORE,
		message.ContentFormat, message.OCFContentFormatVersion:
		return false
	default:
		return !IsElectiveNoCacheKey(id)
	}
}

// digestOptions returns the digest of the options that include selects, in
// order, or zero when there is none.
func digestOptions(options message.Options, include func(id message.OptionID) bool) optionsDigest {
	var stack [256]byte
	encoded := stack[:0]
	for _, option := range options {
		if !include(option.ID) {
			continue
		}
		encoded = binary.BigEndian.AppendUint16(encoded, uint16(option.ID))
		encoded = binary.BigEndian.AppendUint64(encoded, uint64(len(option.Value)))
		encoded = append(encoded, option.Value...)
	}
	if len(encoded) == 0 {
		return optionsDigest{}
	}
	return sha256.Sum256(encoded)
}

func (o *RequestOptions) orNone() *RequestOptions {
	if o == nil {
		return NewRequestOptions(nil)
	}
	return o
}

// Observe returns the value of the Observe option, or an error as
// message.Options.Observe does.
func (o *RequestOptions) Observe() (uint32, error) {
	o = o.orNone()
	return o.observe, o.observeErr
}

// HasObserve reports whether the request has an Observe option.
func (o *RequestOptions) HasObserve() bool {
	return o != nil && o.hasObserve
}

// NameSame reports whether o and other name the same resource.
func (o *RequestOptions) NameSame(other *RequestOptions) bool {
	o, other = o.orNone(), other.orNone()
	return o.resource == other.resource && o.contentFormat == other.contentFormat && o.version == other.version
}

// NameSameButPayload is NameSame for a Block2 continuation of the request with
// o, which has the options continuation, and may leave out each of
// Content-Format and OCF-Content-Format-Version.
func (o *RequestOptions) NameSameButPayload(continuation *RequestOptions) bool {
	o, continuation = o.orNone(), continuation.orNone()
	omits := func(d, of optionsDigest) bool { return d == optionsDigest{} || d == of }
	return o.resource == continuation.resource &&
		omits(continuation.contentFormat, o.contentFormat) && omits(continuation.version, o.version)
}

// OfSameUpload reports whether o and other are those of payloads of one Q-Block1
// body: they differ in the block number only.
func (o *RequestOptions) OfSameUpload(other *RequestOptions) bool {
	return o != nil && other != nil && o.hasQBlock1 && other.hasQBlock1 && o.upload == other.upload
}
