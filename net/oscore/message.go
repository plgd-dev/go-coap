package oscore

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// OptionClass identifies the protection applied to a CoAP option field.
type OptionClass uint8

const (
	// ClassE options are encrypted and integrity protected.
	ClassE OptionClass = iota
	// ClassI options are carried outside the ciphertext and integrity protected
	// through the external AAD. RFC 8613 currently defines no Class I options.
	ClassI
	// ClassU options are carried outside the ciphertext without OSCORE protection.
	ClassU
	// ClassBoth options may be carried in either the Inner or Outer message.
	ClassBoth
)

var (
	ErrNestedOSCOREOption  = errors.New("nested OSCORE option is not supported")
	ErrInvalidOptionClass  = errors.New("invalid OSCORE option class")
	ErrInvalidInnerMessage = errors.New("invalid OSCORE inner message")
)

// ClassifyOption returns the OSCORE classes supported by an option. Options
// that support both Inner and Outer processing are classified as ClassBoth;
// callers should prefer Inner processing unless they need the Outer behavior.
//
// Unknown options default to Class E, as required by RFC 8613.
func ClassifyOption(id message.OptionID) OptionClass {
	switch id {
	// Hop-Limit needs to be available to proxies to decrement it (RFC 8768).
	// EDHOC signals a combined EDHOC + OSCORE request (RFC 9668).
	case message.URIHost, message.URIPort, message.OSCORE, message.ProxyURI, message.ProxyScheme, message.HopLimit,
		message.EDHOC:
		return ClassU
	// Echo and Request-Tag may be Inner or Outer, with independent values (RFC 9175 §2.2.1, §3.2.1).
	case message.Echo, message.RequestTag, message.Observe, message.MaxAge, message.Block1, message.Block2, message.Size1, message.Size2,
		message.NoResponse:
		return ClassBoth
	default:
		return ClassE
	}
}

// OptionSplit separates inner Class E and outer Class U options. No Class I
// options are currently defined by RFC 8613. The returned option values alias
// the input; callers must preserve their lifetime.
type OptionSplit struct {
	Inner message.Options
	Outer message.Options
}

func marshalOptions(options message.Options) ([]byte, error) {
	size, err := options.Marshal(nil)
	if err != nil && !errors.Is(err, message.ErrTooSmall) {
		return nil, err
	}
	encoded := make([]byte, size)
	if _, err := options.Marshal(encoded); err != nil {
		return nil, err
	}
	return encoded, nil
}

// SplitOptions separates options according to their RFC 8613 default class.
// It returns option values that alias the input and does not apply message
// authentication or Exchange lifecycle checks.
func SplitOptions(options message.Options) (OptionSplit, error) {
	split := OptionSplit{
		Inner: make(message.Options, 0, len(options)),
		Outer: make(message.Options, 0, len(options)),
	}
	var previous message.OptionID
	for i, option := range options {
		if i > 0 && option.ID < previous {
			return OptionSplit{}, fmt.Errorf("%w: options are not sorted", ErrInvalidInnerMessage)
		}
		previous = option.ID
		if option.ID == message.OSCORE {
			return OptionSplit{}, ErrNestedOSCOREOption
		}
		switch ClassifyOption(option.ID) {
		case ClassE:
			split.Inner = append(split.Inner, option)
		case ClassU:
			if option.ID == message.HopLimit && (len(option.Value) != 1 || option.Value[0] == 0) {
				return OptionSplit{}, fmt.Errorf("%w: Hop-Limit must be between 1 and 255", ErrInvalidInnerMessage)
			}
			split.Outer = append(split.Outer, option)
		case ClassBoth:
			split.Inner = append(split.Inner, option)
		case ClassI:
			return OptionSplit{}, fmt.Errorf("%w: Class I option %d has no AAD encoder", ErrInvalidOptionClass, option.ID)
		default:
			return OptionSplit{}, fmt.Errorf("%w: option %d", ErrInvalidOptionClass, option.ID)
		}
	}
	return split, nil
}

// MatchesObserveRegistration reports whether options describe the same
// Observe registration, ignoring Observe and ETag as required for cancellation,
// and Request-Tag, which a block-wise transfer of the request body chooses
// anew for each request (RFC 9175 section 3.3).
func MatchesObserveRegistration(registration, cancellation message.Options) bool {
	filter := func(options message.Options) message.Options {
		result := make(message.Options, 0, len(options))
		for _, option := range options {
			if option.ID != message.Observe && option.ID != message.ETag && option.ID != message.RequestTag {
				result = append(result, option)
			}
		}
		return result
	}
	registration = filter(registration)
	cancellation = filter(cancellation)
	if len(registration) != len(cancellation) {
		return false
	}
	for i := range registration {
		if registration[i].ID != cancellation[i].ID ||
			!bytes.Equal(registration[i].Value, cancellation[i].Value) {
			return false
		}
	}
	return true
}

// EncodeInner serializes the CoAP request/response fields that RFC 8613 puts in
// the COSE plaintext: Code, Class E options, and optionally payload. It is a
// serialization helper only and does not protect or authenticate the result.
func EncodeInner(code codes.Code, options message.Options, payload []byte) ([]byte, error) {
	if code > 255 {
		return nil, fmt.Errorf("%w: code %d exceeds one byte", ErrInvalidInnerMessage, code)
	}
	split, err := SplitOptions(options)
	if err != nil {
		return nil, err
	}
	if len(split.Outer) != 0 {
		return nil, fmt.Errorf("%w: Class U options cannot be encoded as inner fields", ErrInvalidInnerMessage)
	}

	encodedOptions, err := marshalOptions(split.Inner)
	if err != nil {
		return nil, fmt.Errorf("marshal OSCORE inner options: %w", err)
	}
	result := make([]byte, 1, 1+len(encodedOptions)+len(payload)+1)
	result[0] = byte(code)
	result = append(result, encodedOptions...)
	if len(payload) > 0 {
		result = append(result, 0xff)
		result = append(result, payload...)
	}
	return result, nil
}

// DecodeInner parses a CoAP request/response plaintext produced by EncodeInner.
// CoAP messaging-layer fields (type, token, and message ID) are not present in
// the OSCORE plaintext and are left unset. It does not authenticate plaintext;
// callers should normally use UnprotectRequest or UnprotectResponse.
func DecodeInner(plaintext []byte) (message.Message, error) {
	if len(plaintext) == 0 {
		return message.Message{}, fmt.Errorf("%w: missing code", ErrInvalidInnerMessage)
	}

	decoded := message.Message{
		Code:      codes.Code(plaintext[0]),
		MessageID: -1,
		Type:      message.Unset,
	}
	optionsData := plaintext[1:]
	decoded.Options = make(message.Options, 0, min(innerOptionCount(optionsData), message.MaxDecodedOptions))
	processed, err := decoded.Options.Unmarshal(optionsData, message.CoapOptionDefs)
	if errors.Is(err, message.ErrOptionsTooSmall) {
		// The buffer has room for every option header unless it was capped at
		// MaxDecodedOptions, so running out of room means the stored-options
		// limit was exceeded.
		err = message.ErrTooManyOptions
	}
	if err != nil {
		return message.Message{}, fmt.Errorf("%w: decode options: %w", ErrInvalidInnerMessage, err)
	}
	if processed > len(optionsData) {
		return message.Message{}, fmt.Errorf("%w: decoded option length exceeds plaintext", ErrInvalidInnerMessage)
	}
	if processed > 0 && optionsData[processed-1] == 0xff {
		decoded.Payload = append([]byte(nil), optionsData[processed:]...)
	}
	split, err := SplitOptions(decoded.Options)
	if err != nil {
		return message.Message{}, err
	}
	if len(split.Outer) != 0 {
		for _, option := range split.Outer {
			if option.ID == message.EDHOC {
				return message.Message{}, ErrUnprocessedEDHOCOption
			}
		}
		return message.Message{}, fmt.Errorf("%w: plaintext contains Class U option", ErrInvalidInnerMessage)
	}
	return decoded, nil
}

func innerOptionCount(data []byte) int {
	count := 0
	for len(data) > 0 && data[0] != 0xff {
		count++
		header := data[0]
		data = data[1:]
		delta, ok := innerOptionExtendedValue(data, int(header>>4))
		if !ok {
			return count
		}
		data = data[delta.consumed:]
		length, ok := innerOptionExtendedValue(data, int(header&0x0f))
		if !ok {
			return count
		}
		data = data[length.consumed:]
		if length.value > len(data) {
			return count
		}
		data = data[length.value:]
	}
	return count
}

type innerOptionLength struct {
	value    int
	consumed int
}

func innerOptionExtendedValue(data []byte, value int) (innerOptionLength, bool) {
	switch value {
	case 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12:
		return innerOptionLength{value: value}, true
	case 13:
		if len(data) < 1 {
			return innerOptionLength{}, false
		}
		return innerOptionLength{value: 13 + int(data[0]), consumed: 1}, true
	case 14:
		if len(data) < 2 {
			return innerOptionLength{}, false
		}
		return innerOptionLength{value: 269 + (int(data[0]) << 8) + int(data[1]), consumed: 2}, true
	default:
		return innerOptionLength{}, false
	}
}

// BuildAAD creates the RFC 8613 COSE_Encrypt0 Enc_structure. requestKid and
// requestPartialIV identify the original request for response binding. options
// must contain Class I options in RFC 7252 option encoding order; the current
// RFC 8613 option set defines none, so this is normally empty.
// This helper does not enforce nonce uniqueness or Exchange lifecycle.
func BuildAAD(requestKid, requestPartialIV []byte, options message.Options) ([]byte, error) {
	return BuildAADWithAlgorithm(AEADAlgorithmAESCCM16_64_128, requestKid, requestPartialIV, options)
}

// BuildAADWithAlgorithm creates the RFC 8613 COSE_Encrypt0 Enc_structure
// using algorithm. requestKid and requestPartialIV identify the original
// request for response binding. It does not enforce nonce uniqueness or
// Exchange lifecycle.
func BuildAADWithAlgorithm(algorithm AEADAlgorithm, requestKid, requestPartialIV []byte, options message.Options) ([]byte, error) {
	if algorithmParameters(algorithm).keySize == 0 {
		return nil, fmt.Errorf("%w: COSE algorithm %d", ErrUnsupportedAlgorithm, algorithm)
	}
	if len(requestPartialIV) > 0 {
		if _, err := decodePartialIV(requestPartialIV); err != nil {
			return nil, err
		}
	}
	for _, option := range options {
		if ClassifyOption(option.ID) != ClassI {
			return nil, fmt.Errorf("%w: option %d is not Class I", ErrInvalidOptionClass, option.ID)
		}
	}
	encodedOptions, err := marshalOptions(options)
	if err != nil {
		return nil, fmt.Errorf("marshal OSCORE Class I options: %w", err)
	}

	aadArray := make([]byte, 0, 16+len(requestKid)+len(requestPartialIV)+len(encodedOptions))
	aadArray = appendCBORHead(aadArray, 4, 5)
	aadArray = appendCBORHead(aadArray, 0, 1)
	aadArray = appendCBORHead(aadArray, 4, 1)
	aadArray = appendCBORHead(aadArray, 0, uint64(algorithm))
	aadArray = appendCBORBytes(aadArray, requestKid)
	aadArray = appendCBORBytes(aadArray, requestPartialIV)
	aadArray = appendCBORBytes(aadArray, encodedOptions)

	encStructure := make([]byte, 0, len(aadArray)+14)
	encStructure = appendCBORHead(encStructure, 4, 3)
	encStructure = appendCBORHead(encStructure, 3, 8)
	encStructure = append(encStructure, "Encrypt0"...)
	encStructure = append(encStructure, 0x40)
	encStructure = appendCBORBytes(encStructure, aadArray)
	return encStructure, nil
}
