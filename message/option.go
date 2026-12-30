package message

import (
	"encoding/binary"
	"errors"
	"strconv"

	"github.com/plgd-dev/go-coap/v3/pkg/math"
	"golang.org/x/exp/constraints"
)

const (
	max1ByteNumber = uint32(^uint8(0))
	max2ByteNumber = uint32(^uint16(0))
	max3ByteNumber = uint32(0xffffff)
)

const (
	ExtendOptionByteCode   = 13
	ExtendOptionByteAddend = 13
	ExtendOptionWordCode   = 14
	ExtendOptionWordAddend = 269
	ExtendOptionError      = 15
)

// OptionID identifies an option in a message.
type OptionID uint16

/*
   +-----+----+---+---+---+----------------+--------+--------+---------+
   | No. | C  | U | N | R | Name           | Format | Length | Default |
   +-----+----+---+---+---+----------------+--------+--------+---------+
   |   1 | x  |   |   | x | If-Match       | opaque | 0-8    | (none)  |
   |   3 | x  | x | - |   | Uri-Host       | string | 1-255  | (see    |
   |     |    |   |   |   |                |        |        | below)  |
   |   4 |    |   |   | x | ETag           | opaque | 1-8    | (none)  |
   |   5 | x  |   |   |   | If-None-Match  | empty  | 0      | (none)  |
   |   6 |    | x | - |   | Observe        | uint   | 0-3    | (none)  |
   |   7 | x  | x | - |   | Uri-Port       | uint   | 0-2    | (see    |
   |     |    |   |   |   |                |        |        | below)  |
   |   8 |    |   |   | x | Location-Path  | string | 0-255  | (none)  |
   |   9 | x  |   |   |   | OSCORE         | opaque | 0-255  | (none)  |
   |  11 | x  | x | - | x | Uri-Path       | string | 0-255  | (none)  |
   |  12 |    |   |   |   | Content-Format | uint   | 0-2    | (none)  |
   |  14 |    | x | - |   | Max-Age        | uint   | 0-4    | 60      |
   |  15 | x  | x | - | x | Uri-Query      | string | 0-255  | (none)  |
   |  16 |    |   |   |   | Hop-Limit      | uint   | 1      | 16      |
   |  17 | x  |   |   |   | Accept         | uint   | 0-2    | (none)  |
   |  19 | x  | x | - |   | Q-Block1       | uint   | 0-3    | (none)  |
   |  20 |    |   |   | x | Location-Query | string | 0-255  | (none)  |
   |  21 | x  |   |   |   | EDHOC          | empty  | 0      | (none)  |
   |  23 | x  | x | - | - | Block2         | uint   | 0-3    | (none)  |
   |  27 | x  | x | - | - | Block1         | uint   | 0-3    | (none)  |
   |  28 |    |   | x |   | Size2          | uint   | 0-4    | (none)  |
   |  31 | x  | x | - | x | Q-Block2       | uint   | 0-3    | (none)  |
   |  35 | x  | x | - |   | Proxy-Uri      | string | 1-1034 | (none)  |
   |  39 | x  | x | - |   | Proxy-Scheme   | string | 1-255  | (none)  |
   |  60 |    |   | x |   | Size1          | uint   | 0-4    | (none)  |
   | 252 |    |   | x |   | Echo           | opaque | 1-40   | (none)  |
   | 258 |    | x | - |   | No-Response    | uint   | 0-1    | 0       |
   | 292 |    |   |   | x | Request-Tag    | opaque | 0-8    | (none)  |
   |2049 | x  |   |   |   | OCF-Accept-    | uint   | 2      | (none)  |
   |     |    |   |   |   | Content-Format-|        |        |         |
   |     |    |   |   |   | Version        |        |        |         |
   |2053 | x  |   |   |   | OCF-Content-   | uint   | 2      | (none)  |
   |     |    |   |   |   | Format-Version |        |        |         |
   +-----+----+---+---+---+----------------+--------+--------+---------+
   C=Critical, U=Unsafe, N=NoCacheKey, R=Repeatable
*/

// Option IDs.
const (
	IfMatch      OptionID = 1
	URIHost      OptionID = 3
	ETag         OptionID = 4
	IfNoneMatch  OptionID = 5
	Observe      OptionID = 6
	URIPort      OptionID = 7
	LocationPath OptionID = 8
	// OSCORE is the critical option defined by RFC 8613. An OSCORE-enabled
	// transport must process it before dispatching the request to an application handler.
	OSCORE        OptionID = 9
	URIPath       OptionID = 11
	ContentFormat OptionID = 12
	MaxAge        OptionID = 14
	URIQuery      OptionID = 15
	HopLimit      OptionID = 16
	Accept        OptionID = 17
	QBlock1       OptionID = 19
	LocationQuery OptionID = 20
	EDHOC         OptionID = 21 // RFC 9668; kept out of CoapOptionDefs so it is an unrecognized critical option unless OSCORE processing consumes it
	Block2        OptionID = 23
	Block1        OptionID = 27
	Size2         OptionID = 28
	QBlock2       OptionID = 31
	ProxyURI      OptionID = 35
	ProxyScheme   OptionID = 39
	Size1         OptionID = 60
	Echo          OptionID = 252
	NoResponse    OptionID = 258
	RequestTag    OptionID = 292

	// OCFAcceptContentFormatVersion and OCFContentFormatVersion are the
	// critical options OCF devices (e.g. IoTivity-Lite) send with every
	// request. Their numbers come from the IANA CoAP Option Numbers registry
	// (reference Michael_Koster, for OCF); their format, a uint of exactly
	// 2 bytes (e.g. 0x0800 for OCF 1.0), comes from the OCF Core
	// Specification section 12.2.5. They must be recognized to not be
	// rejected as unknown critical options (RFC 7252 section 5.4.1).
	//
	// go-coap only parses them and validates their length: a value that is
	// not exactly 2 bytes long makes the option unrecognized (RFC 7252
	// section 5.4.3). Choosing and acting on the content format version
	// (OCF Core Specification section 12.2.6) is up to the application.
	OCFAcceptContentFormatVersion OptionID = 2049
	OCFContentFormatVersion       OptionID = 2053
)

var optionIDToString = map[OptionID]string{
	IfMatch:       "IfMatch",
	URIHost:       "URIHost",
	ETag:          "ETag",
	IfNoneMatch:   "IfNoneMatch",
	Observe:       "Observe",
	URIPort:       "URIPort",
	LocationPath:  "LocationPath",
	OSCORE:        "OSCORE",
	URIPath:       "URIPath",
	ContentFormat: "ContentFormat",
	MaxAge:        "MaxAge",
	URIQuery:      "URIQuery",
	HopLimit:      "HopLimit",
	Accept:        "Accept",
	QBlock1:       "QBlock1",
	LocationQuery: "LocationQuery",
	EDHOC:         "EDHOC",
	Block2:        "Block2",
	Block1:        "Block1",
	Size2:         "Size2",
	QBlock2:       "QBlock2",
	ProxyURI:      "ProxyURI",
	ProxyScheme:   "ProxyScheme",
	Size1:         "Size1",
	Echo:          "Echo",
	NoResponse:    "NoResponse",
	RequestTag:    "RequestTag",

	// OCF options (IANA CoAP Option Numbers registry).
	OCFAcceptContentFormatVersion: "OCFAcceptContentFormatVersion",
	OCFContentFormatVersion:       "OCFContentFormatVersion",
}

func (o OptionID) String() string {
	str, ok := optionIDToString[o]
	if !ok {
		return "Option(" + strconv.FormatInt(int64(o), 10) + ")"
	}
	return str
}

func ToOptionID(v string) (OptionID, error) {
	for key, val := range optionIDToString {
		if val == v {
			return key, nil
		}
	}
	return 0, errors.New("not found")
}

// Option value format (RFC7252 section 3.2)
type ValueFormat uint8

const (
	ValueUnknown ValueFormat = iota
	ValueEmpty
	ValueOpaque
	ValueUint
	ValueString
)

type OptionDef struct {
	MinLen      uint32
	MaxLen      uint32
	ValueFormat ValueFormat
}

var CoapOptionDefs = map[OptionID]OptionDef{
	IfMatch:       {ValueFormat: ValueOpaque, MinLen: 0, MaxLen: 8},
	URIHost:       {ValueFormat: ValueString, MinLen: 1, MaxLen: 255},
	ETag:          {ValueFormat: ValueOpaque, MinLen: 1, MaxLen: 8},
	IfNoneMatch:   {ValueFormat: ValueEmpty, MinLen: 0, MaxLen: 0},
	Observe:       {ValueFormat: ValueUint, MinLen: 0, MaxLen: 3},
	URIPort:       {ValueFormat: ValueUint, MinLen: 0, MaxLen: 2},
	LocationPath:  {ValueFormat: ValueString, MinLen: 0, MaxLen: 255},
	URIPath:       {ValueFormat: ValueString, MinLen: 0, MaxLen: 255},
	ContentFormat: {ValueFormat: ValueUint, MinLen: 0, MaxLen: 2},
	MaxAge:        {ValueFormat: ValueUint, MinLen: 0, MaxLen: 4},
	URIQuery:      {ValueFormat: ValueString, MinLen: 0, MaxLen: 255},
	HopLimit:      {ValueFormat: ValueUint, MinLen: 1, MaxLen: 1},
	Accept:        {ValueFormat: ValueUint, MinLen: 0, MaxLen: 2},
	QBlock1:       {ValueFormat: ValueUint, MinLen: 0, MaxLen: 3},
	LocationQuery: {ValueFormat: ValueString, MinLen: 0, MaxLen: 255},
	Block2:        {ValueFormat: ValueUint, MinLen: 0, MaxLen: 3},
	Block1:        {ValueFormat: ValueUint, MinLen: 0, MaxLen: 3},
	Size2:         {ValueFormat: ValueUint, MinLen: 0, MaxLen: 4},
	QBlock2:       {ValueFormat: ValueUint, MinLen: 0, MaxLen: 3},
	ProxyURI:      {ValueFormat: ValueString, MinLen: 1, MaxLen: 1034},
	ProxyScheme:   {ValueFormat: ValueString, MinLen: 1, MaxLen: 255},
	Size1:         {ValueFormat: ValueUint, MinLen: 0, MaxLen: 4},
	Echo:          {ValueFormat: ValueOpaque, MinLen: 1, MaxLen: 40},
	NoResponse:    {ValueFormat: ValueUint, MinLen: 0, MaxLen: 1},
	RequestTag:    {ValueFormat: ValueOpaque, MinLen: 0, MaxLen: 8},

	// OCF options: numbers from the IANA CoAP Option Numbers registry, a uint
	// of exactly 2 bytes per the OCF Core Specification section 12.2.5.
	OCFAcceptContentFormatVersion: {ValueFormat: ValueUint, MinLen: 2, MaxLen: 2},
	OCFContentFormatVersion:       {ValueFormat: ValueUint, MinLen: 2, MaxLen: 2},
}

// MediaType specifies the content format of a message.
type MediaType uint16

// Content formats.
var (
	TextPlain               MediaType         // text/plain; charset=utf-8
	AppCoseEncrypt0         MediaType = 16    // application/cose; cose-type="cose-encrypt0" (RFC 8152)
	AppCoseMac0             MediaType = 17    // application/cose; cose-type="cose-mac0" (RFC 8152)
	AppCoseSign1            MediaType = 18    // application/cose; cose-type="cose-sign1" (RFC 8152)
	AppLinkFormat           MediaType = 40    // application/link-format
	AppXML                  MediaType = 41    // application/xml
	AppOctets               MediaType = 42    // application/octet-stream
	AppExi                  MediaType = 47    // application/exi
	AppJSON                 MediaType = 50    // application/json
	AppJSONPatch            MediaType = 51    // application/json-patch+json (RFC6902)
	AppJSONMergePatch       MediaType = 52    // application/merge-patch+json (RFC7396)
	AppCBOR                 MediaType = 60    // application/cbor (RFC 7049)
	AppCWT                  MediaType = 61    // application/cwt
	AppEDHOCCBORSeq         MediaType = 64    // application/edhoc+cbor-seq (RFC 9528)
	AppCIDEDHOCCBORSeq      MediaType = 65    // application/cid-edhoc+cbor-seq (RFC 9528)
	AppCoseEncrypt          MediaType = 96    // application/cose; cose-type="cose-encrypt" (RFC 8152)
	AppCoseMac              MediaType = 97    // application/cose; cose-type="cose-mac" (RFC 8152)
	AppCoseSign             MediaType = 98    // application/cose; cose-type="cose-sign" (RFC 8152)
	AppCoseKey              MediaType = 101   // application/cose-key (RFC 8152)
	AppCoseKeySet           MediaType = 102   // application/cose-key-set (RFC 8152)
	AppSenmlJSON            MediaType = 110   // application/senml+json
	AppSenmlCbor            MediaType = 112   // application/senml+cbor
	AppCoapGroup            MediaType = 256   // coap-group+json (RFC 7390)
	AppMissingBlocksCBORSeq MediaType = 272   // application/missing-blocks+cbor-seq (RFC 9177)
	AppPkcs7Skg             MediaType = 280   // application/pkcs7-mime; smime-type=server-generated-key (RFC 9148)
	AppPkcs7Certs           MediaType = 281   // application/pkcs7-mime; smime-type=certs-only (RFC 9148)
	AppPkcs8                MediaType = 284   // application/pkcs8 (RFC 9148)
	AppCsrattrs             MediaType = 285   // application/csrattrs (RFC 9148)
	AppPkcs10               MediaType = 286   // application/pkcs10 (RFC 9148)
	AppPkixCert             MediaType = 287   // application/pkix-cert (RFC 9148)
	AppSenmlEtchJSON        MediaType = 320   // application/senml-etch+json
	AppSenmlEtchCbor        MediaType = 322   // application/senml-etch+cbor
	AppOcfCbor              MediaType = 10000 // application/vnd.ocf+cbor
	AppLwm2mTLV             MediaType = 11542 // application/vnd.oma.lwm2m+tlv
	AppLwm2mJSON            MediaType = 11543 // application/vnd.oma.lwm2m+json
	AppLwm2mCbor            MediaType = 11544 // application/vnd.oma.lwm2m+cbor
)

var mediaTypeToString = map[MediaType]string{
	TextPlain:               "text/plain; charset=utf-8",
	AppCoseEncrypt0:         "application/cose; cose-type=\"cose-encrypt0\"",
	AppCoseMac0:             "application/cose; cose-type=\"cose-mac0\"",
	AppCoseSign1:            "application/cose; cose-type=\"cose-sign1\"",
	AppLinkFormat:           "application/link-format",
	AppXML:                  "application/xml",
	AppOctets:               "application/octet-stream",
	AppExi:                  "application/exi",
	AppJSON:                 "application/json",
	AppJSONPatch:            "application/json-patch+json",
	AppJSONMergePatch:       "application/merge-patch+json",
	AppCBOR:                 "application/cbor",
	AppCWT:                  "application/cwt",
	AppEDHOCCBORSeq:         "application/edhoc+cbor-seq",
	AppCIDEDHOCCBORSeq:      "application/cid-edhoc+cbor-seq",
	AppCoseEncrypt:          "application/cose; cose-type=\"cose-encrypt\"",
	AppCoseMac:              "application/cose; cose-type=\"cose-mac\"",
	AppCoseSign:             "application/cose; cose-type=\"cose-sign\"",
	AppCoseKey:              "application/cose-key",
	AppCoseKeySet:           "application/cose-key-set",
	AppSenmlJSON:            "application/senml+json",
	AppSenmlCbor:            "application/senml+cbor",
	AppCoapGroup:            "coap-group+json",
	AppMissingBlocksCBORSeq: "application/missing-blocks+cbor-seq",
	AppPkcs7Skg:             "application/pkcs7-mime; smime-type=server-generated-key",
	AppPkcs7Certs:           "application/pkcs7-mime; smime-type=certs-only",
	AppPkcs8:                "application/pkcs8",
	AppCsrattrs:             "application/csrattrs",
	AppPkcs10:               "application/pkcs10",
	AppPkixCert:             "application/pkix-cert",
	AppSenmlEtchJSON:        "application/senml-etch+json",
	AppSenmlEtchCbor:        "application/senml-etch+cbor",
	AppOcfCbor:              "application/vnd.ocf+cbor",
	AppLwm2mTLV:             "application/vnd.oma.lwm2m+tlv",
	AppLwm2mJSON:            "application/vnd.oma.lwm2m+json",
	AppLwm2mCbor:            "application/vnd.oma.lwm2m+cbor",
}

func (c MediaType) String() string {
	str, ok := mediaTypeToString[c]
	if !ok {
		return "MediaType(" + strconv.FormatInt(int64(c), 10) + ")"
	}
	return str
}

func ToMediaType(v string) (MediaType, error) {
	for key, val := range mediaTypeToString {
		if val == v {
			return key, nil
		}
	}
	return 0, errors.New("not found")
}

func MediaTypeFromNumber[T constraints.Integer](v T) (MediaType, error) {
	mt, err := math.SafeCastTo[MediaType](v)
	if err != nil {
		return MediaType(0), err
	}
	_, ok := mediaTypeToString[mt]
	if !ok {
		return MediaType(0), errors.New("invalid value")
	}
	return mt, nil
}

func extendOpt(opt int) (int, int) {
	ext := 0
	if opt >= ExtendOptionByteAddend {
		if opt >= ExtendOptionWordAddend {
			ext = opt - ExtendOptionWordAddend
			opt = ExtendOptionWordCode
		} else {
			ext = opt - ExtendOptionByteAddend
			opt = ExtendOptionByteCode
		}
	}
	return opt, ext
}

// VerifyOptLen checks whether valueLen is within (min, max) length limits for given option.
func VerifyOptLen(optID OptionID, valueLen int) bool {
	def := CoapOptionDefs[optID]
	if valueLen < int(def.MinLen) || valueLen > int(def.MaxLen) {
		return false
	}
	return true
}

func marshalOptionHeaderExt(buf []byte, opt, ext int) (int, error) {
	switch opt {
	case ExtendOptionByteCode:
		if len(buf) > 0 {
			buf[0] = math.CastTo[byte](ext)
			return 1, nil
		}
		return 1, ErrTooSmall
	case ExtendOptionWordCode:
		v, err := math.SafeCastTo[uint16](ext)
		if err != nil {
			return 0, ErrInvalidValueLength
		}
		if len(buf) > 1 {
			binary.BigEndian.PutUint16(buf, v)
			return 2, nil
		}
		return 2, ErrTooSmall
	}
	return 0, nil
}

func marshalOptionHeader(buf []byte, delta, length int) (int, error) {
	size := 0

	d, dx := extendOpt(delta)
	l, lx := extendOpt(length)

	if len(buf) > 0 {
		buf[0] = math.CastTo[byte](d<<4) | math.CastTo[byte](l)
		size++
	} else {
		buf = nil
		size++
	}
	var lenBuf int
	var err error
	if buf == nil {
		lenBuf, err = marshalOptionHeaderExt(nil, d, dx)
	} else {
		lenBuf, err = marshalOptionHeaderExt(buf[size:], d, dx)
	}

	switch {
	case err == nil:
	case errors.Is(err, ErrTooSmall):
		buf = nil
	default:
		return -1, err
	}
	size += lenBuf

	if buf == nil {
		lenBuf, err = marshalOptionHeaderExt(nil, l, lx)
	} else {
		lenBuf, err = marshalOptionHeaderExt(buf[size:], l, lx)
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrTooSmall):
		buf = nil
	default:
		return -1, err
	}
	size += lenBuf
	if buf == nil {
		return size, ErrTooSmall
	}
	return size, nil
}

type Option struct {
	Value []byte
	ID    OptionID
}

func (o Option) MarshalValue(buf []byte) (int, error) {
	if len(buf) < len(o.Value) {
		return len(o.Value), ErrTooSmall
	}
	copy(buf, o.Value)
	return len(o.Value), nil
}

func (o *Option) UnmarshalValue(buf []byte) (int, error) {
	o.Value = buf
	return len(buf), nil
}

// Marshal marshals the option to buf with its delta from previousID, the ID
// of the option before it, and returns the number of bytes it takes. With a
// buf that is too short it returns that number and ErrTooSmall. An option
// whose ID is lower than previousID cannot be encoded (RFC 7252 section 3.1)
// and gets ErrOptionsNotSorted.
func (o Option) Marshal(buf []byte, previousID OptionID) (int, error) {
	/*
	     0   1   2   3   4   5   6   7
	   +---------------+---------------+
	   |               |               |
	   |  Option Delta | Option Length |   1 byte
	   |               |               |
	   +---------------+---------------+
	   \                               \
	   /         Option Delta          /   0-2 bytes
	   \          (extended)           \
	   +-------------------------------+
	   \                               \
	   /         Option Length         /   0-2 bytes
	   \          (extended)           \
	   +-------------------------------+
	   \                               \
	   /                               /
	   \                               \
	   /         Option Value          /   0 or more bytes
	   \                               \
	   /                               /
	   \                               \
	   +-------------------------------+
	*/
	delta := int(o.ID) - int(previousID)
	// The delta is the difference from the previous option ID (RFC 7252 section
	// 3.1). A table that is not in ascending order would be written with a
	// wrapped delta: the peer would read another option number, or read the
	// value of the option as further options.
	if delta < 0 {
		return -1, ErrOptionsNotSorted
	}

	lenBuf, err := o.MarshalValue(nil)
	switch {
	case err == nil, errors.Is(err, ErrTooSmall):
	default:
		return -1, err
	}
	// The extended length is 16 bits (RFC 7252 section 3.1). A longer value would be
	// written with a wrapped length and the peer would parse its tail as further options.
	if lenBuf > ExtendOptionWordAddend+int(max2ByteNumber) {
		return -1, ErrInvalidValueLength
	}

	// header marshal
	lenBuf, err = marshalOptionHeader(buf, delta, lenBuf)
	switch {
	case err == nil:
	case errors.Is(err, ErrTooSmall):
		buf = nil
	default:
		return -1, err
	}
	length := lenBuf

	if buf == nil {
		lenBuf, err = o.MarshalValue(nil)
	} else {
		lenBuf, err = o.MarshalValue(buf[length:])
	}

	switch {
	case err == nil:
	case errors.Is(err, ErrTooSmall):
		buf = nil
	default:
		return -1, err
	}
	length += lenBuf

	if buf == nil {
		return length, ErrTooSmall
	}
	return length, nil
}

func parseExtOpt(data []byte, opt int) (int, int, error) {
	processed := 0
	switch opt {
	case ExtendOptionByteCode:
		if len(data) < 1 {
			return 0, -1, ErrOptionTruncated
		}
		opt = int(data[0]) + ExtendOptionByteAddend
		processed = 1
	case ExtendOptionWordCode:
		if len(data) < 2 {
			return 0, -1, ErrOptionTruncated
		}
		opt = int(binary.BigEndian.Uint16(data[:2])) + ExtendOptionWordAddend
		processed = 2
	}
	return processed, opt, nil
}

func (o *Option) Unmarshal(data []byte, optionDefs map[OptionID]OptionDef, optionID OptionID) (int, error) {
	if def, ok := optionDefs[optionID]; ok {
		if def.ValueFormat == ValueUnknown {
			// Skip unrecognized options (RFC7252 section 5.4.1)
			return len(data), nil
		}
		dataLen := math.CastTo[uint32](len(data))
		if (dataLen < def.MinLen || dataLen > def.MaxLen) &&
			optionID%2 == 0 && optionID != HopLimit {
			// Skip elective options with illegal value length (RFC7252 section 5.4.3).
			// Critical ones are kept so they can be rejected as unrecognized (RFC7252 section 5.4.1).
			// Hop-Limit is retained so RFC 8768 receivers can reject malformed values.
			return len(data), nil
		}
	}
	o.ID = optionID
	proc, err := o.UnmarshalValue(data)
	if err != nil {
		return -1, err
	}
	return proc, err
}
