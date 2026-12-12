package client

import (
	"strconv"
	"strings"

	"github.com/plgd-dev/go-coap/v3/message"
)

// repeatableCriticalOptions lists the known critical options that may occur more than once.
var repeatableCriticalOptions = map[message.OptionID]bool{
	message.IfMatch:  true,
	message.URIPath:  true,
	message.URIQuery: true,
	message.QBlock2:  true,
}

// GetUnknownCriticalOptions returns unique unknown critical option IDs in option-order.
// Known critical options with illegal value length are treated as unknown (RFC7252 section 5.4.3),
// as are repeated occurrences of a non-repeatable critical option (RFC7252 section 5.4.5).
func GetUnknownCriticalOptions(options message.Options) []message.OptionID {
	return GetUnknownCriticalOptionsWithQBlock(options, false)
}

// GetUnknownCriticalOptionsWithQBlock permits Q options only when the caller
// has an active datagram Q-Block receiver. TCP and legacy callers reject them.
func GetUnknownCriticalOptionsWithQBlock(options message.Options, enabled bool) []message.OptionID {
	unknownCriticalOpts := make([]message.OptionID, 0, 4)
	var lastUnknownCriticalOpt message.OptionID
	// Options are sorted, so a supernumerary occurrence directly follows the first one.
	seenOpt, prevOpt := false, message.OptionID(0)
	for _, opt := range options {
		isRepeated := seenOpt && opt.ID == prevOpt && !repeatableCriticalOptions[opt.ID]
		seenOpt, prevOpt = true, opt.ID
		if opt.ID%2 == 0 {
			continue
		}
		isDisabledQ := !enabled && (opt.ID == message.QBlock1 || opt.ID == message.QBlock2)
		if _, ok := message.CoapOptionDefs[opt.ID]; ok && !isDisabledQ && !isRepeated && message.VerifyOptLen(opt.ID, len(opt.Value)) {
			continue
		}
		if len(unknownCriticalOpts) > 0 && opt.ID == lastUnknownCriticalOpt {
			continue
		}
		unknownCriticalOpts = append(unknownCriticalOpts, opt.ID)
		lastUnknownCriticalOpt = opt.ID
	}
	return unknownCriticalOpts
}

const unknownCriticalOptionsDiagnosticPrefix = "unknown critical option(s): "

func FormatUnknownCriticalOptionsDiagnostic(unknownCriticalOpts []message.OptionID) string {
	parts := make([]string, 0, len(unknownCriticalOpts))
	for _, opt := range unknownCriticalOpts {
		parts = append(parts, strconv.FormatUint(uint64(opt), 10))
	}
	return unknownCriticalOptionsDiagnosticPrefix + strings.Join(parts, ",")
}

// FormatBoundedUnknownCriticalOptionsDiagnostic returns the 4.02 Bad Option
// diagnostic payload limited to maxSize bytes. It is built incrementally, so
// the work is bounded by maxSize rather than by the number of options.
//
// A complete option list is preferred: when it does not fit with the
// "unknown critical option(s): " prefix, it is sent without the prefix. Only
// when the list does not fit at all is it truncated, ending with ",...". nil is
// returned when not even one option number fits.
func FormatBoundedUnknownCriticalOptionsDiagnostic(unknownCriticalOpts []message.OptionID, maxSize int) []byte {
	if maxSize <= 0 || len(unknownCriticalOpts) == 0 {
		return nil
	}
	prefixed, prefixedWritten := appendBoundedOptionList([]byte(unknownCriticalOptionsDiagnosticPrefix), unknownCriticalOpts, maxSize)
	if prefixedWritten == len(unknownCriticalOpts) {
		return prefixed
	}
	bare, bareWritten := appendBoundedOptionList(make([]byte, 0, min(maxSize, 64)), unknownCriticalOpts, maxSize)
	if bareWritten == len(unknownCriticalOpts) || prefixedWritten == 0 && bareWritten > 0 {
		return bare
	}
	if prefixedWritten > 0 {
		return prefixed
	}
	return nil
}

// appendBoundedOptionList appends the comma-separated option numbers to dst
// without exceeding maxSize bytes. When not all of them fit, it keeps as many
// as leave room for ",...". It returns the number of option numbers written.
func appendBoundedOptionList(dst []byte, opts []message.OptionID, maxSize int) ([]byte, int) {
	const truncated = ",..."
	if len(dst) > maxSize {
		return nil, 0
	}
	// Length and count of the longest prefix of the list that still leaves
	// room for the truncation marker.
	cut, cutWritten := -1, 0
	for i, opt := range opts {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = strconv.AppendUint(dst, uint64(opt), 10)
		if len(dst) > maxSize {
			break
		}
		if i == len(opts)-1 {
			return dst, len(opts)
		}
		if len(dst)+len(truncated) <= maxSize {
			cut, cutWritten = len(dst), i+1
		}
	}
	if cut < 0 {
		return nil, 0
	}
	return append(dst[:cut], truncated...), cutWritten
}
