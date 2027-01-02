package message

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/plgd-dev/go-coap/v3/pkg/math"
)

// Options Container of COAP Options, It must be always sort'ed after modification.
type Options []Option

const maxPathValue = 255

// MaxDecodedOptions is the maximum number of options that go-coap stores when
// it decodes an incoming message (pool.Message decoding, used by the UDP, DTLS,
// TCP and TLS connections, and OSCORE inner messages). Only stored options are
// counted: elective options with an invalid value length (RFC 7252 section
// 5.4.3) and option number 0 are skipped. Unrecognized option numbers are
// stored, so they count toward the limit. A message that would store more
// options is rejected with ErrTooManyOptions.
//
// This is a resource limit of this library, not a protocol maximum: RFC 7252
// and RFC 8323 do not limit the number of options, so such a message is not
// malformed per the RFCs.
const MaxDecodedOptions = 1024

// maxPathSegments is the maximum number of segments of a path to encode, as
// each of them, also an empty one, becomes an option. It is larger than
// MaxDecodedOptions to leave room to extend the path of a received message. Dot
// segments count too, so that the path is checked before it is split.
const maxPathSegments = 8 * MaxDecodedOptions

// GetPathBufferSize gets the size of the buffer required to store path in URI-Path options.
// Dot segments are resolved first, as SetPath does.
//
// If the path cannot be stored an error is returned: ErrInvalidValueLength for
// a segment longer than 255 bytes and ErrTooManyOptions for a path of more than
// 8192 segments.
func GetPathBufferSize(path string) (int, error) {
	path, err := resolvePath(path)
	if err != nil {
		return -1, err
	}
	size := 0
	for start := 0; start < len(path); {
		subPath := path[start:]
		segmentSize := strings.Index(subPath, "/")
		if segmentSize == 0 {
			start++
			continue
		}
		if segmentSize < 0 {
			segmentSize = len(subPath)
		}
		if segmentSize > maxPathValue {
			return -1, ErrInvalidValueLength
		}
		size += segmentSize
		start += segmentSize + 1
	}
	return size, nil
}

func setPath(options Options, optionID OptionID, buf []byte, path string) (Options, int, error) {
	if len(path) == 0 {
		// "" leaves the path options unchanged, so callers such as
		// pool.Message.SetupGet keep a path passed in the options.
		return options, 0, nil
	}
	path, err := resolvePath(path)
	if err != nil {
		return options, -1, err
	}
	if path[0] == '/' {
		path = path[1:]
	}
	if len(path) == 0 {
		// "/" is the root path: it is encoded without any path option (RFC 7252, Section 6.4, step 8).
		return options.Remove(optionID), 0, nil
	}
	requiredSize, err := GetPathBufferSize(path)
	if err != nil {
		return options, -1, err
	}
	if requiredSize > len(buf) {
		return options, -1, ErrTooSmall
	}
	o := options.Remove(optionID)
	encoded := 0
	// Keep every segment, including empty segments, so SetPath re-encodes
	// the path returned by Path to the same options. The one exception is a
	// single empty option: Path returns "/", which SetPath encodes as no
	// option. Both forms address the root (RFC 7252, Section 6.5, steps 6-7).
	for _, segment := range strings.Split(path, "/") {
		data := buf[encoded:]
		var enc int
		var err error
		o, enc, err = o.AddString(data, optionID, segment)
		if err != nil {
			return o, -1, err
		}
		encoded += enc
	}
	return o, encoded, nil
}

// SetPath splits path by '/' to URIPath options and copies it to buffer.
// Empty segments are kept, so "/a/b", "/a//b", and "/a/b/" are distinct paths:
// "/a/" encodes as the options "a" and "", and "/a//b" as "a", "", "b".
// Normalize the path before calling SetPath if repeated or trailing slashes
// should not be significant.
// "/" removes all URIPath options (RFC 7252, Section 6.4, step 8), while ""
// leaves the options unchanged.
//
// Returns modified options, number of used buf bytes and error if occurs.
// On error, the original options remain unchanged. A path of more than 8192
// segments returns ErrTooManyOptions.
//
// @note the url encoded into URIHost, URIPort, URIPath is expected to be
// absolute (https://www.rfc-editor.org/rfc/rfc7252.txt)
// Dot segments are resolved (RFC 7252, Section 6.4, step 2), so "." and ".."
// are never encoded as option values (RFC 7252, Section 5.10.1).
// The path is not percent-decoded: each segment is stored as it is, so
// "%2E%2E" is the option value "%2E%2E", not "..". Decode a URI path
// before passing it, as RFC 7252, Section 6.4, step 8 does.
func (options Options) SetPath(buf []byte, path string) (Options, int, error) {
	return setPath(options, URIPath, buf, path)
}

// SetLocationPath splits path by '/' to LocationPath options and copies it to buffer.
// Empty segments are kept, "/" removes all LocationPath options and "" leaves
// the options unchanged, as in SetPath.
//
// Returns modified options, number of used buf bytes and error if occurs.
// On error, the original options remain unchanged. A path of more than 8192
// segments returns ErrTooManyOptions.
//
// @note the url encoded into LocationPath is expected to be
// absolute (https://www.rfc-editor.org/rfc/rfc7252.txt)
// Dot segments are resolved as in SetPath (RFC 7252, Section 5.10.7).
func (options Options) SetLocationPath(buf []byte, path string) (Options, int, error) {
	return setPath(options, LocationPath, buf, path)
}

func isDotSegment(segment string) bool {
	return segment == "." || segment == ".."
}

// verifyStringOptValue reports whether data may be the value of option id:
// a Uri-Path or Location-Path value must not be "." or ".." (RFC 7252,
// Sections 5.10.1 and 5.10.7).
func verifyStringOptValue(id OptionID, data []byte) bool {
	if id != URIPath && id != LocationPath {
		return true
	}
	return string(data) != "." && string(data) != ".."
}

// resolvePath resolves the dot segments of a path of at most maxPathSegments
// segments.
func resolvePath(path string) (string, error) {
	if strings.Count(strings.TrimPrefix(path, "/"), "/") >= maxPathSegments {
		return "", ErrTooManyOptions
	}
	return removeDotSegments(path), nil
}

// removeDotSegments resolves "." and ".." segments of an absolute path as
// described in RFC 3986, Section 5.2.4. A relative path is resolved as if it
// started with "/", so ".." never climbs above the root. Empty segments are
// kept, as setPath keeps them. A path without dot segments is returned
// unchanged.
func removeDotSegments(path string) string {
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if !slices.ContainsFunc(segments, isDotSegment) {
		return path
	}
	resolved := make([]string, 0, len(segments))
	for i, segment := range segments {
		switch segment {
		case ".":
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
		default:
			resolved = append(resolved, segment)
			continue
		}
		// a trailing dot segment leaves a trailing slash: "/a/b/.." -> "/a/"
		if i == len(segments)-1 {
			resolved = append(resolved, "")
		}
	}
	return "/" + strings.Join(resolved, "/")
}

func (options Options) path(buf []byte, id OptionID) (int, error) {
	firstIdx, lastIdx, err := options.Find(id)
	if err != nil {
		return -1, err
	}
	var needed int
	for i := firstIdx; i < lastIdx; i++ {
		// A '/' inside a segment would be indistinguishable from a segment separator once joined.
		value := options[i].Value
		if bytes.IndexByte(value, '/') >= 0 ||
			len(value) == 1 && value[0] == '.' ||
			len(value) == 2 && value[0] == '.' && value[1] == '.' {
			return -1, ErrInvalidEncoding
		}
		needed += len(value)
		needed++
	}

	if len(buf) < needed {
		return needed, ErrTooSmall
	}
	for i := firstIdx; i < lastIdx; i++ {
		buf[0] = '/'
		buf = buf[1:]

		copy(buf, options[i].Value)
		buf = buf[len(options[i].Value):]
	}
	return needed, nil
}

// Path returns URIPath options joined by '/'. Invalid UTF-8, slash-containing
// segments, and dot segments return ErrInvalidEncoding.
//
// Path returns only the joined option values, not the path composed by
// RFC 7252, Section 6.5: without URIPath options it returns "" and
// ErrOptionNotFound, not "/". A single empty URIPath option returns "/".
func (options Options) Path() (string, error) {
	buf := make([]byte, 32)
	m, err := options.path(buf, URIPath)
	if errors.Is(err, ErrTooSmall) {
		buf = append(buf, make([]byte, m)...)
		m, err = options.path(buf, URIPath)
	}
	if err != nil {
		return "", err
	}
	buf = buf[:m]
	if !utf8.Valid(buf) {
		return "", ErrInvalidEncoding
	}
	return string(buf), nil
}

// LocationPath returns Location-Path options joined by '/'. Slash-containing
// segments and dot segments return ErrInvalidEncoding.
//
// As with Path, without Location-Path options it returns "" and
// ErrOptionNotFound, not "/".
func (options Options) LocationPath() (string, error) {
	buf := make([]byte, 32)
	m, err := options.path(buf, LocationPath)
	if errors.Is(err, ErrTooSmall) {
		buf = append(buf, make([]byte, m)...)
		m, err = options.path(buf, LocationPath)
	}
	if err != nil {
		return "", err
	}
	buf = buf[:m]
	return string(buf), nil
}

// SetString replaces/stores string option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
func (options Options) SetString(buf []byte, id OptionID, str string) (Options, int, error) {
	data := []byte(str)
	return options.SetBytes(buf, id, data)
}

// AddString appends string option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
func (options Options) AddString(buf []byte, id OptionID, str string) (Options, int, error) {
	data := []byte(str)
	return options.AddBytes(buf, id, data)
}

// HasOption returns true is option exist in options.
func (options Options) HasOption(id OptionID) bool {
	_, _, err := options.Find(id)
	return err == nil
}

// GetUint32s gets all options with same id.
func (options Options) GetUint32s(id OptionID, r []uint32) (int, error) {
	firstIdx, lastIdx, err := options.Find(id)
	if err != nil {
		return 0, err
	}
	if len(r) < lastIdx-firstIdx {
		return lastIdx - firstIdx, ErrTooSmall
	}
	var idx int
	for i := firstIdx; i < lastIdx; i++ {
		val, _, err := DecodeUint32(options[i].Value)
		if err == nil {
			r[idx] = val
			idx++
		}
	}

	return idx, nil
}

// GetUint32 gets the uin32 value of the first option with the given ID.
func (options Options) GetUint32(id OptionID) (uint32, error) {
	firstIdx, _, err := options.Find(id)
	if err != nil {
		return 0, err
	}
	val, _, err := DecodeUint32(options[firstIdx].Value)
	return val, err
}

// ContentFormat gets the content format of body.
func (options Options) ContentFormat() (MediaType, error) {
	v, err := options.GetUint32(ContentFormat)
	return math.CastTo[MediaType](v), err
}

// GetString gets the string value of the first option with the given ID.
func (options Options) GetString(id OptionID) (string, error) {
	firstIdx, _, err := options.Find(id)
	if err != nil {
		return "", err
	}
	return string(options[firstIdx].Value), nil
}

// GetStrings gets string array of all options with the given id.
func (options Options) GetStrings(id OptionID, r []string) (int, error) {
	firstIdx, lastIdx, err := options.Find(id)
	if err != nil {
		return 0, err
	}
	if len(r) < lastIdx-firstIdx {
		return lastIdx - firstIdx, ErrTooSmall
	}
	var idx int
	for i := firstIdx; i < lastIdx; i++ {
		r[idx] = string(options[i].Value)
		idx++
	}

	return idx, nil
}

// Queries gets URIQuery parameters.
func (options Options) Queries() ([]string, error) {
	q := make([]string, 4)
	n, err := options.GetStrings(URIQuery, q)
	if errors.Is(err, ErrTooSmall) {
		q = append(q, make([]string, n-len(q))...)
		n, err = options.GetStrings(URIQuery, q)
	}
	if err != nil {
		return nil, err
	}
	return q[:n], nil
}

// verifyStringOptLen reports whether a value of valueLen bytes fits the length
// range of the option when it is a known string option (RFC 7252 section 5.10,
// Table 4). The value of any other option is not checked.
func verifyStringOptLen(id OptionID, valueLen int) bool {
	def, ok := CoapOptionDefs[id]
	if !ok || def.ValueFormat != ValueString {
		return true
	}
	return valueLen >= int(def.MinLen) && valueLen <= int(def.MaxLen)
}

// SetBytes replaces/stores bytes of a option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
// A known string option whose value length is outside its range is rejected
// with ErrInvalidValueLength.
// A Uri-Path or Location-Path value of "." or ".." is rejected with
// ErrInvalidEncoding.
func (options Options) SetBytes(buf []byte, id OptionID, data []byte) (Options, int, error) {
	if !verifyStringOptLen(id, len(data)) {
		return options, -1, ErrInvalidValueLength
	}
	if !verifyStringOptValue(id, data) {
		return options, -1, ErrInvalidEncoding
	}
	if len(buf) < len(data) {
		return options, len(data), ErrTooSmall
	}
	copy(buf, data)
	return options.Set(Option{ID: id, Value: buf[:len(data):len(data)]}), len(data), nil
}

// AddBytes appends bytes of a option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
// A known string option whose value length is outside its range is rejected
// with ErrInvalidValueLength.
// A Uri-Path or Location-Path value of "." or ".." is rejected with
// ErrInvalidEncoding.
func (options Options) AddBytes(buf []byte, id OptionID, data []byte) (Options, int, error) {
	if !verifyStringOptLen(id, len(data)) {
		return options, -1, ErrInvalidValueLength
	}
	if !verifyStringOptValue(id, data) {
		return options, -1, ErrInvalidEncoding
	}
	if len(buf) < len(data) {
		return options, len(data), ErrTooSmall
	}
	copy(buf, data)
	return options.Add(Option{ID: id, Value: buf[:len(data):len(data)]}), len(data), nil
}

// GetBytes gets bytes of the first option with given id.
func (options Options) GetBytes(id OptionID) ([]byte, error) {
	firstIdx, _, err := options.Find(id)
	if err != nil {
		return nil, err
	}
	return options[firstIdx].Value, nil
}

// GetBytess gets array of bytes of all options with the same id.
func (options Options) GetBytess(id OptionID, r [][]byte) (int, error) {
	firstIdx, lastIdx, err := options.Find(id)
	if err != nil {
		return 0, err
	}
	if len(r) < lastIdx-firstIdx {
		return lastIdx - firstIdx, ErrTooSmall
	}
	var idx int
	for i := firstIdx; i < lastIdx; i++ {
		r[idx] = options[i].Value
		idx++
	}

	return idx, nil
}

// uint32OptionValue returns the value to encode for the uint option id. Only
// the 24 least significant bits of an Observe value are kept, so the option
// never exceeds its 3 bytes (RFC 7641 section 2).
func uint32OptionValue(id OptionID, value uint32) uint32 {
	if id == Observe {
		return value & MaxObserve
	}
	return value
}

// encodeUint32Option encodes value for the uint option id into buf. A value
// that needs more bytes than the option allows is rejected with
// ErrInvalidValueLength: the receiver would drop or reject such an option
// as unrecognized (RFC 7252 section 5.4.3). A value shorter than the option
// requires, e.g. a Hop-Limit of 0, is not rejected. Unknown options and options
// of another format are not checked.
func encodeUint32Option(buf []byte, id OptionID, value uint32) (int, error) {
	value = uint32OptionValue(id, value)
	if def, ok := CoapOptionDefs[id]; ok && def.ValueFormat == ValueUint {
		// The encoded length is checked before the buffer size, as
		// SetBytes checks the value length first: without a buffer,
		// EncodeUint32 only returns the length that value needs.
		if encLen, _ := EncodeUint32(nil, value); encLen > int(def.MaxLen) {
			return -1, ErrInvalidValueLength
		}
	}
	return EncodeUint32(buf, value)
}

// AddUint32 appends uint32 option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
// Only the 24 least significant bits of an Observe value are used.
// A value too long for a known uint option is rejected with
// ErrInvalidValueLength.
func (options Options) AddUint32(buf []byte, id OptionID, value uint32) (Options, int, error) {
	enc, err := encodeUint32Option(buf, id, value)
	if err != nil {
		return options, enc, err
	}
	o := options.Add(Option{ID: id, Value: buf[:enc:enc]})
	return o, enc, err
}

// SetUint32  replaces/stores uint32 option to options.
//
// Returns modified options, number of used buf bytes and error if occurs.
// Only the 24 least significant bits of an Observe value are used.
// A value too long for a known uint option is rejected with
// ErrInvalidValueLength.
func (options Options) SetUint32(buf []byte, id OptionID, value uint32) (Options, int, error) {
	enc, err := encodeUint32Option(buf, id, value)
	if err != nil {
		return options, enc, err
	}
	o := options.Set(Option{ID: id, Value: buf[:enc:enc]})
	return o, enc, err
}

// SetContentFormat sets ContentFormat option.
func (options Options) SetContentFormat(buf []byte, contentFormat MediaType) (Options, int, error) {
	return options.SetUint32(buf, ContentFormat, uint32(contentFormat))
}

// MaxObserve is the maximum value of the Observe option. The option value is
// limited to 3 bytes (RFC 7641 section 2).
const MaxObserve = max3ByteNumber

// SetObserve sets Observe option.
//
// Only the 24 least significant bits of observe are used, so a notification
// built from a strictly increasing counter wraps as the freshness comparison
// of RFC 7641 section 3.4 expects; section 4.4 limits how fast that counter
// may advance. The masking is meant for the sequence number of a
// notification: a request carries only 0 (register) or 1 (deregister).
func (options Options) SetObserve(buf []byte, observe uint32) (Options, int, error) {
	return options.SetUint32(buf, Observe, observe)
}

// Observe gets Observe option.
func (options Options) Observe() (uint32, error) {
	return options.GetUint32(Observe)
}

// SetAccept sets accept option.
func (options Options) SetAccept(buf []byte, contentFormat MediaType) (Options, int, error) {
	return options.SetUint32(buf, Accept, uint32(contentFormat))
}

// Accept gets accept option.
func (options Options) Accept() (MediaType, error) {
	v, err := options.GetUint32(Accept)
	return math.CastTo[MediaType](v), err
}

// Find returns range of type options. First number is index and second number is index of next option type.
func (options Options) Find(id OptionID) (int, int, error) {
	idxPre, idxPost := options.findPosition(id)
	if idxPre == -1 && idxPost == 0 {
		return -1, -1, ErrOptionNotFound
	}
	if idxPre == len(options)-1 && idxPost == -1 {
		return -1, -1, ErrOptionNotFound
	}
	if idxPre < idxPost && idxPost-idxPre == 1 {
		return -1, -1, ErrOptionNotFound
	}
	idxPre++
	if idxPost < 0 {
		idxPost = len(options)
	}
	return idxPre, idxPost, nil
}

// findPosition returns opened interval, -1 at means minIdx insert at 0, -1 maxIdx at maxIdx means append.
func (options Options) findPosition(id OptionID) (minIdx int, maxIdx int) {
	if len(options) == 0 {
		return -1, 0
	}
	minIdx = sort.Search(len(options), func(i int) bool {
		return options[i].ID >= id
	}) - 1
	maxIdx = sort.Search(len(options), func(i int) bool {
		return options[i].ID > id
	})
	if maxIdx == len(options) {
		maxIdx = -1
	}
	return minIdx, maxIdx
}

// clearFreed zeroes the elements of options after those that updated keeps in
// the same array, so that the array does not keep the values of removed options
// alive. It returns updated.
func clearFreed(options, updated Options) Options {
	if len(updated) < len(options) {
		clear(options[len(updated):])
	}
	return updated
}

// Set replaces/stores option at options.
//
// Returns modified options.
func (options Options) Set(opt Option) Options {
	idxPre, idxPost := options.findPosition(opt.ID)
	if idxPre == -1 && idxPost == -1 {
		// append
		clear(options)
		return append(options[:0], opt)
	}
	var insertPosition int
	var updateTo int
	var updateFrom int
	optsLength := len(options)
	switch {
	case idxPre == -1 && idxPost >= 0:
		insertPosition = 0
		updateTo = 1
		updateFrom = idxPost
	case idxPre == idxPost:
		insertPosition = idxPre
		updateFrom = idxPre
		updateTo = idxPre + 1
	case idxPre >= 0:
		insertPosition = idxPre + 1
		updateTo = idxPre + 2
		updateFrom = idxPost
		if updateFrom < 0 {
			updateFrom = len(options)
		}
		if updateTo == updateFrom {
			options[insertPosition] = opt
			return options
		}
	}
	if len(options) == cap(options) {
		options = append(options, Option{})
	} else {
		options = options[:len(options)+1]
	}
	// replace + move
	updateIdx := updateTo
	if updateFrom < updateTo {
		for i := optsLength; i > updateFrom; i-- {
			options[i] = options[i-1]
			updateIdx++
		}
	} else {
		for i := updateFrom; i < optsLength; i++ {
			options[updateIdx] = options[i]
			updateIdx++
		}
	}
	options[insertPosition] = opt
	return clearFreed(options, options[:updateIdx])
}

// Add appends option to options.
func (options Options) Add(opt Option) Options {
	_, idxPost := options.findPosition(opt.ID)
	if idxPost == -1 {
		idxPost = len(options)
	}
	if len(options) == cap(options) {
		options = append(options, Option{})
	} else {
		options = options[:len(options)+1]
	}
	for i := len(options) - 1; i > idxPost; i-- {
		options[i] = options[i-1]
	}
	options[idxPost] = opt
	return options
}

// Remove removes all options with ID.
func (options Options) Remove(id OptionID) Options {
	idxPre, idxPost, err := options.Find(id)
	if err != nil {
		return options
	}
	return slices.Delete(options, idxPre, idxPost)
}

// Marshal marshals options to buf.
//
// Returns the number of used buf bytes. With a buf that is too short it
// returns the number of bytes needed and ErrTooSmall. The options must be
// sorted by ID, as Add and Set keep them; otherwise Marshal returns
// ErrOptionsNotSorted. A value longer than an option can carry gets
// ErrInvalidValueLength.
func (options Options) Marshal(buf []byte) (int, error) {
	previousID := OptionID(0)
	length := 0

	for _, o := range options {
		// return coap.error but calculate length
		if length > len(buf) {
			buf = nil
		}

		var optionLength int
		var err error

		if buf != nil {
			optionLength, err = o.Marshal(buf[length:], previousID)
		} else {
			optionLength, err = o.Marshal(nil, previousID)
		}
		previousID = o.ID

		switch {
		case err == nil:
		case errors.Is(err, ErrTooSmall):
			buf = nil
		default:
			return -1, err
		}
		length += optionLength
	}
	if buf == nil {
		return length, ErrTooSmall
	}
	return length, nil
}

// Unmarshal unmarshals data bytes to options and returns the number of consumed bytes.
// Skipped options are not stored: options whose definition has the
// ValueUnknown format, elective options with an invalid value length and
// option number 0. Option numbers missing from optionDefs are stored. It
// returns ErrOptionsTooSmall when the capacity of options is too small for the
// stored options.
func (options *Options) Unmarshal(data []byte, optionDefs map[OptionID]OptionDef) (int, error) {
	prev := 0
	processed := 0
	for len(data) > 0 {
		if data[0] == 0xff {
			// RFC 7252 section 3.1: a payload marker followed by a zero-length
			// payload must be processed as a message format error.
			if len(data) == 1 {
				return -1, ErrPayloadMarkerWithoutPayload
			}
			processed++
			break
		}

		delta := int(data[0] >> 4)
		length := int(data[0] & 0x0f)

		if delta == ExtendOptionError || length == ExtendOptionError {
			return -1, ErrOptionUnexpectedExtendMarker
		}

		data = data[1:]
		processed++

		proc, delta, err := parseExtOpt(data, delta)
		if err != nil {
			return -1, err
		}
		processed += proc
		data = data[proc:]
		proc, length, err = parseExtOpt(data, length)
		if err != nil {
			return -1, err
		}
		processed += proc
		data = data[proc:]

		if len(data) < length {
			return -1, ErrOptionTruncated
		}

		option := Option{}
		oid, err := math.SafeCastTo[OptionID](prev + delta)
		if err != nil {
			return -1, fmt.Errorf("%w: %w", ErrOptionNotFound, err)
		}
		proc, err = option.Unmarshal(data[:length:length], optionDefs, oid)
		if err != nil {
			return -1, err
		}

		// Options skipped by Option.Unmarshal (left with ID 0) are not
		// stored, so they do not need room in the buffer.
		if option.ID != 0 {
			if cap(*options) == len(*options) {
				return -1, ErrOptionsTooSmall
			}
			(*options) = append(*options, option)
		}

		processed += proc
		data = data[proc:]
		prev = int(oid)
	}

	return processed, nil
}

// ResetOptionsTo resets options to in options.
//
// Returns modified options, number of used buf bytes and error if occurs.
// If the buffer is too small, the original options remain unchanged and the
// returned byte count is the size required for the input values.
func (options Options) ResetOptionsTo(buf []byte, in Options) (Options, int, error) {
	required := 0
	for _, o := range in {
		required += len(o.Value)
	}
	if required > len(buf) {
		return options, required, ErrTooSmall
	}
	opts := options[:0]
	used := 0
	for _, o := range in {
		copy(buf, o.Value)
		used += len(o.Value)
		opts = opts.Add(Option{
			ID:    o.ID,
			Value: buf[:len(o.Value):len(o.Value)],
		})
		buf = buf[len(o.Value):]
	}
	// Only now: in may be a part of options.
	return clearFreed(options, opts), used, nil
}

// Clone create duplicates of options.
func (options Options) Clone() (Options, error) {
	opts := make(Options, 0, len(options))
	buf := make([]byte, 64)
	opts, used, err := opts.ResetOptionsTo(buf, options)
	if errors.Is(err, ErrTooSmall) {
		buf = append(buf, make([]byte, used-len(buf))...)
		opts, _, err = opts.ResetOptionsTo(buf, options)
	}
	if err != nil {
		return nil, err
	}
	return opts, nil
}
