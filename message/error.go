package message

import "errors"

var (
	ErrTooSmall                     = errors.New("too small bytes buffer")
	ErrInvalidOptionHeaderExt       = errors.New("invalid option header ext")
	ErrInvalidTokenLen              = errors.New("invalid token length")
	ErrInvalidValueLength           = errors.New("invalid value length")
	ErrShortRead                    = errors.New("invalid short read")
	ErrOptionTruncated              = errors.New("option truncated")
	ErrOptionUnexpectedExtendMarker = errors.New("option unexpected extend marker")
	ErrOptionsTooSmall              = errors.New("too small options buffer")
	// ErrTooManyOptions is returned when a decoded message would store more than
	// MaxDecodedOptions options, see MaxDecodedOptions, or when a path to encode
	// has too many segments.
	ErrTooManyOptions              = errors.New("too many options")
	ErrInvalidEncoding             = errors.New("invalid encoding")
	ErrOptionNotFound              = errors.New("option not found")
	ErrOptionDuplicate             = errors.New("duplicated option")
	ErrPayloadMarkerWithoutPayload = errors.New("payload marker followed by zero-length payload")
	// ErrOptionsNotSorted is returned by Option.Marshal and Options.Marshal
	// when options are marshaled in an order that is not ascending by option
	// ID.
	ErrOptionsNotSorted = errors.New("options are not sorted")
)
