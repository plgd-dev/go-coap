package coder

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/pkg/math"
)

var DefaultCoder = new(Coder)

const (
	MessageLength13Base = 13
	MessageLength14Base = 269
	MessageLength15Base = 65805
	messageMaxLen       = 0x7fff0000 // Large number that works in 32-bit builds
)

// maxCode is the largest code that fits in the one-byte Code field.
const maxCode codes.Code = 0xff

type Coder struct{}

type MessageHeader struct {
	Token         []byte
	Length        uint32
	MessageLength uint32
	Code          codes.Code
}

func (c *Coder) Size(m message.Message) (int, error) {
	size, err := c.Encode(m, nil)
	if errors.Is(err, message.ErrTooSmall) {
		err = nil
	}
	return size, err
}

// getHeader returns the Len nibble and the Extended Length bytes for a message
// with messageLength bytes of options and payload. Lengths that cannot be
// represented are rejected instead of encoding a different frame length.
func getHeader(messageLength int) (uint8, []byte, error) {
	if messageLength < 0 {
		return 0, nil, ErrMessageTooLong
	}
	if messageLength < MessageLength13Base {
		return math.CastTo[uint8](messageLength), nil, nil
	}
	if messageLength < MessageLength14Base {
		extLen := messageLength - MessageLength13Base
		extLenBytes := []byte{math.CastTo[uint8](extLen)}
		return 13, extLenBytes, nil
	}
	if messageLength < MessageLength15Base {
		extLen := messageLength - MessageLength14Base
		extLenBytes := make([]byte, 2)
		binary.BigEndian.PutUint16(extLenBytes, math.CastTo[uint16](extLen))
		return 14, extLenBytes, nil
	}
	if messageLength < messageMaxLen {
		extLen := messageLength - MessageLength15Base
		extLenBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(extLenBytes, math.CastTo[uint32](extLen))
		return 15, extLenBytes, nil
	}
	return 0, nil, ErrMessageTooLong
}

func (c *Coder) Encode(m message.Message, buf []byte) (int, error) {
	/*
	   A CoAP Message message lomessage.OKs like:

	        0                   1                   2                   3
	       0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
	      +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
	      |  Len  |  TKL  | Extended Length ...
	      +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
	      |      Code     | TKL bytes ...
	      +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
	      |   Options (if any) ...
	      +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
	      |1 1 1 1 1 1 1 1|    Payload (if any) ...
	      +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+

	   The size of the Extended Length field is inferred from the value of the
	   Len field as follows:

	   | Len value  | Extended Length size  | Total length              |
	   +------------+-----------------------+---------------------------+
	   | 0-12       | 0                     | Len                       |
	   | 13         | 1                     | Extended Length + 13      |
	   | 14         | 2                     | Extended Length + 269     |
	   | 15         | 4                     | Extended Length + 65805   |
	*/

	if len(m.Token) > message.MaxTokenSize {
		return -1, message.ErrInvalidTokenLen
	}
	if m.Code > maxCode {
		return -1, fmt.Errorf("invalid Code(%v)", m.Code)
	}

	payloadLen := len(m.Payload)
	if payloadLen > 0 {
		// for separator 0xff
		payloadLen++
	}
	optionsLen, err := m.Options.Marshal(nil)
	if !errors.Is(err, message.ErrTooSmall) {
		return -1, err
	}
	bufLen := payloadLen + optionsLen
	lenNib, extLenBytes, err := getHeader(bufLen)
	if err != nil {
		return -1, err
	}

	var hdr [1 + 4 + message.MaxTokenSize + 1]byte
	hdrLen := 1 + len(extLenBytes) + len(m.Token) + 1
	hdrOff := 0

	copyToHdr := func(offset int, data []byte) int {
		if len(data) > 0 {
			copy(hdr[hdrOff:hdrOff+len(data)], data)
			offset += len(data)
		}
		return offset
	}

	// Length and TKL nibbles.
	hdr[hdrOff] = math.CastTo[uint8](len(m.Token)) | (lenNib << 4)
	hdrOff++

	// Extended length, if present.
	hdrOff = copyToHdr(hdrOff, extLenBytes)

	// Code.
	hdr[hdrOff] = math.CastTo[byte](m.Code)
	hdrOff++

	// Token.
	copyToHdr(hdrOff, m.Token)

	bufLen += hdrLen
	if len(buf) < bufLen {
		return bufLen, message.ErrTooSmall
	}

	copy(buf, hdr[:hdrLen])
	optionsLen, err = m.Options.Marshal(buf[hdrLen:])
	switch {
	case err == nil:
	case errors.Is(err, message.ErrTooSmall):
		return bufLen, err
	default:
		return -1, err
	}
	if len(m.Payload) > 0 {
		copy(buf[hdrLen+optionsLen:], []byte{0xff})
		copy(buf[hdrLen+optionsLen+1:], m.Payload)
	}

	return bufLen, nil
}

func (c *Coder) DecodeHeader(data []byte, h *MessageHeader) (int, error) {
	// A reused header must not keep fields, such as the token, of an earlier frame.
	*h = MessageHeader{}
	hdrOff := uint32(0)
	if len(data) == 0 {
		return -1, message.ErrShortRead
	}

	firstByte := data[0]
	data = data[1:]
	hdrOff++

	lenNib := (firstByte & 0xf0) >> 4
	tkl := firstByte & 0x0f
	// TKL values 9-15 are reserved and must be treated as a message format
	// error (RFC 8323 section 3.2). The UDP coder already rejects them.
	if tkl > message.MaxTokenSize {
		return -1, message.ErrInvalidTokenLen
	}

	var opLen uint64
	switch {
	case lenNib < MessageLength13Base:
		opLen = uint64(lenNib)
	case lenNib == 13:
		if len(data) < 1 {
			return -1, message.ErrShortRead
		}
		extLen := data[0]
		data = data[1:]
		hdrOff++
		opLen = MessageLength13Base + uint64(extLen)
	case lenNib == 14:
		if len(data) < 2 {
			return -1, message.ErrShortRead
		}
		extLen := binary.BigEndian.Uint16(data)
		data = data[2:]
		hdrOff += 2
		opLen = MessageLength14Base + uint64(extLen)
	case lenNib == 15:
		if len(data) < 4 {
			return -1, message.ErrShortRead
		}
		extLen := binary.BigEndian.Uint32(data)
		data = data[4:]
		hdrOff += 4
		opLen = MessageLength15Base + uint64(extLen)
	}

	// The 4-byte extended length can describe a message larger than MessageLength can hold,
	// so compute the total in 64 bits and refuse it instead of letting it wrap.
	messageLength, err := math.SafeCastTo[uint32](uint64(hdrOff) + 1 + uint64(tkl) + opLen)
	if err != nil {
		return -1, ErrMessageTooLong
	}
	h.MessageLength = messageLength
	if len(data) < 1 {
		return -1, message.ErrShortRead
	}
	h.Code = codes.Code(data[0])
	data = data[1:]
	hdrOff++
	if len(data) < int(tkl) {
		return -1, message.ErrShortRead
	}
	if tkl > 0 {
		h.Token = data[:tkl:tkl]
	}
	hdrOff += uint32(tkl)
	h.Length = hdrOff
	return int(h.Length), nil
}

// resetDecoded clears what an earlier frame left in a reused message, so that
// neither a frame without options or payload (RFC 8323 section 3.2) nor a
// decode error leaves stale fields behind.
func resetDecoded(m *message.Message) {
	m.Code = codes.Empty
	m.Token = nil
	m.Options = m.Options[:0]
	m.Payload = nil
}

// DecodeWithHeader decodes options and payload from data containing only the
// current frame's bytes after the header. Every byte of data after the options
// becomes the payload.
//
// It replaces the code, token, options and payload of m, so m may be reused for
// several frames. The token, option values and payload alias data and the
// header token rather than copy them.
func (c *Coder) DecodeWithHeader(data []byte, header MessageHeader, m *message.Message) (int, error) {
	resetDecoded(m)
	optionDefs := message.CoapOptionDefs
	processed := header.Length
	switch header.Code {
	case codes.CSM:
		optionDefs = message.TCPSignalCSMOptionDefs
	case codes.Ping, codes.Pong:
		optionDefs = message.TCPSignalPingPongOptionDefs
	case codes.Release:
		optionDefs = message.TCPSignalReleaseOptionDefs
	case codes.Abort:
		optionDefs = message.TCPSignalAbortOptionDefs
	}

	proc, err := m.Options.Unmarshal(data, optionDefs)
	if err != nil {
		return -1, err
	}
	data = data[proc:]
	processed += math.CastTo[uint32](proc)

	if len(data) > 0 {
		m.Payload = data[:len(data):len(data)]
	}
	processed += math.CastTo[uint32](len(data))
	m.Code = header.Code
	m.Token = header.Token

	return int(processed), nil
}

// Decode decodes the first frame in data into m and returns the number of
// consumed bytes. As with DecodeWithHeader, m may be reused, and the token,
// option values and payload alias data.
func (c *Coder) Decode(data []byte, m *message.Message) (int, error) {
	// Clear m before the header too, so that a header error or an incomplete
	// frame leaves no stale fields either.
	resetDecoded(m)
	var header MessageHeader
	_, err := c.DecodeHeader(data, &header)
	if err != nil {
		return -1, err
	}
	if math.CastTo[uint32](len(data)) < header.MessageLength {
		return -1, message.ErrShortRead
	}
	return c.DecodeWithHeader(data[header.Length:header.MessageLength], header, m)
}
