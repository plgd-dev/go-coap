package coder

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/stretchr/testify/require"
)

func testMarshalMessage(t *testing.T, msg message.Message, buf []byte, expectedOut []byte) {
	length, err := DefaultCoder.Encode(msg, buf)
	require.NoError(t, err)
	buf = buf[:length]
	require.Equal(t, expectedOut, buf)
}

func testUnmarshalMessage(t *testing.T, msg message.Message, buf []byte, expectedOut message.Message) {
	_, err := DefaultCoder.Decode(buf, &msg)
	require.NoError(t, err)
	require.Equal(t, expectedOut, msg)
}

func TestMarshalMessage(t *testing.T) {
	buf := make([]byte, 1024)
	testMarshalMessage(t, message.Message{}, buf, []byte{0, 0})
	testMarshalMessage(t, message.Message{Code: codes.GET}, buf, []byte{0, byte(codes.GET)})
	testMarshalMessage(t, message.Message{Code: codes.GET, Payload: []byte{0x1}}, buf, []byte{32, byte(codes.GET), 0xff, 0x1})
	testMarshalMessage(t, message.Message{Code: codes.GET, Payload: []byte{0x1}, Token: []byte{0x1, 0x2, 0x3}}, buf, []byte{35, byte(codes.GET), 0x1, 0x2, 0x3, 0xff, 0x1})
	bufOptions := make([]byte, 1024)
	bufOptionsUsed := bufOptions
	options := make(message.Options, 0, 32)

	options, enc, err := options.SetPath(bufOptionsUsed, "/a/b/c/d/e")
	if err != nil {
		t.Fatalf("Cannot set uri")
	}
	bufOptionsUsed = bufOptionsUsed[enc:]
	options, _, err = options.SetContentFormat(bufOptionsUsed, message.TextPlain)
	if err != nil {
		t.Fatalf("Cannot set content format")
	}

	testMarshalMessage(t, message.Message{
		Code:    codes.GET,
		Payload: []byte{0x1},
		Token:   []byte{0x1, 0x2, 0x3},
		Options: options,
	}, buf, []byte{211, 0, 1, 1, 2, 3, 177, 97, 1, 98, 1, 99, 1, 100, 1, 101, 16, 255, 1})
}

func TestUnmarshalMessage(t *testing.T) {
	testUnmarshalMessage(t, message.Message{}, []byte{0, 0}, message.Message{})
	testUnmarshalMessage(t, message.Message{}, []byte{0, byte(codes.GET)}, message.Message{Code: codes.GET})
	testUnmarshalMessage(t, message.Message{}, []byte{32, byte(codes.GET), 0xff, 0x1}, message.Message{Code: codes.GET, Payload: []byte{0x1}})
	testUnmarshalMessage(t, message.Message{}, []byte{35, byte(codes.GET), 0x1, 0x2, 0x3, 0xff, 0x1}, message.Message{Code: codes.GET, Payload: []byte{0x1}, Token: []byte{0x1, 0x2, 0x3}})
	testUnmarshalMessage(t, message.Message{Options: make(message.Options, 0, 32)}, []byte{211, 0, 1, 1, 2, 3, 177, 97, 1, 98, 1, 99, 1, 100, 1, 101, 16, 255, 1}, message.Message{
		Code:    codes.GET,
		Payload: []byte{0x1},
		Token:   []byte{0x1, 0x2, 0x3},
		Options: []message.Option{{ID: 11, Value: []byte{97}}, {ID: 11, Value: []byte{98}}, {ID: 11, Value: []byte{99}}, {ID: 11, Value: []byte{100}}, {ID: 11, Value: []byte{101}}, {ID: 12, Value: []byte{}}},
	})
}

func TestEncodeMessageTooLong(t *testing.T) {
	lenNib, extLen, err := getHeader(messageMaxLen - 1)
	require.NoError(t, err)
	require.Equal(t, uint8(15), lenNib)
	require.Len(t, extLen, 4)

	lenNib, extLen, err = getHeader(messageMaxLen)
	require.ErrorIs(t, err, ErrMessageTooLong)
	require.Zero(t, lenNib)
	require.Nil(t, extLen)

	_, _, err = getHeader(-1)
	require.ErrorIs(t, err, ErrMessageTooLong)

	// Build options and payload whose encoded length lands exactly on the
	// limit. All options share one value buffer, so no 2 GiB allocation is
	// needed: Size and Encode with a short buffer only compute the length.
	value := make([]byte, math.MaxUint16)
	options := make(message.Options, 32765)
	for i := range options {
		options[i] = message.Option{ID: message.URIQuery, Value: value}
	}
	optionsLen, err := options.Marshal(nil)
	require.ErrorIs(t, err, message.ErrTooSmall)
	// payload plus the 0xff marker fills the message up to messageMaxLen-1
	payloadLen := messageMaxLen - 1 - optionsLen - 1
	require.Positive(t, payloadLen)
	payload := make([]byte, payloadLen+1)

	// Largest encodable length: Size reports the full frame, Encode needs a bigger buffer.
	msg := message.Message{Code: codes.Content, Options: options, Payload: payload[:payloadLen]}
	size, err := DefaultCoder.Size(msg)
	require.NoError(t, err)
	require.Equal(t, 1+4+1+messageMaxLen-1, size)
	_, err = DefaultCoder.Encode(msg, make([]byte, 16))
	require.ErrorIs(t, err, message.ErrTooSmall)

	// One byte more must be rejected rather than encoded with a wrong length.
	msg.Payload = payload
	_, err = DefaultCoder.Size(msg)
	require.ErrorIs(t, err, ErrMessageTooLong)
	_, err = DefaultCoder.Encode(msg, make([]byte, 16))
	require.ErrorIs(t, err, ErrMessageTooLong)
}

func TestDecodeHeaderMessageLength(t *testing.T) {
	// Len=15 with TKL=1: the header is 5 bytes, followed by code and token.
	header := func(extLen uint32) []byte {
		data := []byte{0xf1}
		data = binary.BigEndian.AppendUint32(data, extLen)
		return append(data, byte(codes.GET), 0x01)
	}

	// Largest message that still fits into MessageHeader.MessageLength.
	var h MessageHeader
	_, err := DefaultCoder.DecodeHeader(header(math.MaxUint32-MessageLength15Base-7), &h)
	require.NoError(t, err)
	require.Equal(t, uint32(math.MaxUint32), h.MessageLength)

	// One byte more does not fit and must not wrap to a small MessageLength.
	h = MessageHeader{}
	_, err = DefaultCoder.DecodeHeader(header(math.MaxUint32-MessageLength15Base-6), &h)
	require.ErrorIs(t, err, ErrMessageTooLong)

	// Extended length that wraps the total to exactly 7 bytes.
	data := header(1<<32 - MessageLength15Base)
	h = MessageHeader{}
	_, err = DefaultCoder.DecodeHeader(data, &h)
	require.ErrorIs(t, err, ErrMessageTooLong)
	msg := message.Message{Options: make(message.Options, 0, 32)}
	_, err = DefaultCoder.Decode(data, &msg)
	require.ErrorIs(t, err, ErrMessageTooLong)
}

func TestDecodeHeaderRejectsReservedTokenLength(t *testing.T) {
	// TKL (lower nibble of the first byte) 9-15 is reserved and must be
	// rejected as a message format error (RFC 8323 section 3.2).
	for tkl := 0; tkl <= 15; tkl++ {
		data := make([]byte, 2+tkl)
		data[0] = byte(tkl)
		data[1] = byte(codes.GET)
		var h MessageHeader
		_, err := DefaultCoder.DecodeHeader(data, &h)
		if tkl > message.MaxTokenSize {
			require.ErrorIsf(t, err, message.ErrInvalidTokenLen, "tkl=%d", tkl)
			continue
		}
		require.NoErrorf(t, err, "tkl=%d", tkl)
		require.Lenf(t, h.Token, tkl, "tkl=%d", tkl)
	}
}

func TestDecodeRejectsPayloadMarkerWithoutPayload(t *testing.T) {
	// Len=1 (one byte after the header), TKL=0 | Code=GET | payload marker with no
	// payload. RFC 7252 section 3.1 requires this to be a message format error.
	data := []byte{0x10, byte(codes.GET), 0xff}
	msg := message.Message{Options: make(message.Options, 0, 16)}
	_, err := DefaultCoder.Decode(data, &msg)
	require.ErrorIs(t, err, message.ErrPayloadMarkerWithoutPayload)
}

func TestDecodeConcatenatedFrames(t *testing.T) {
	nextFrame := []byte{0x20, byte(codes.POST), 0xff, 0x02}
	tests := []struct {
		name    string
		frame   []byte
		want    message.Message
		wantErr error
	}{
		{
			name:    "payload marker without payload",
			frame:   []byte{0x10, byte(codes.GET), 0xff},
			wantErr: message.ErrPayloadMarkerWithoutPayload,
		},
		{
			name:  "with payload",
			frame: []byte{0x20, byte(codes.GET), 0xff, 0x01},
			want:  message.Message{Code: codes.GET, Payload: []byte{0x01}},
		},
		{
			name:  "without payload",
			frame: []byte{0x00, byte(codes.GET)},
			want:  message.Message{Code: codes.GET},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := append(append([]byte(nil), tt.frame...), nextFrame...)
			var msg message.Message
			n, err := DefaultCoder.Decode(data, &msg)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, -1, n)
				return
			}
			require.NoError(t, err)
			require.Equal(t, len(tt.frame), n)
			require.Equal(t, tt.want, msg)

			var next message.Message
			n, err = DefaultCoder.Decode(data[n:], &next)
			require.NoError(t, err)
			require.Equal(t, len(nextFrame), n)
			require.Equal(t, message.Message{Code: codes.POST, Payload: []byte{0x02}}, next)
		})
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte{211, 0, 1, 1, 2, 3, 177, 97, 1, 98, 1, 99, 1, 100, 1, 101, 16, 255, 1})

	f.Fuzz(func(_ *testing.T, input_data []byte) {
		msg := message.Message{Options: make(message.Options, 0, 32)}
		_, _ = DefaultCoder.Decode(input_data, &msg)
	})
}

func encodeTestFrame(t *testing.T, msg message.Message) []byte {
	t.Helper()
	size, err := DefaultCoder.Size(msg)
	require.NoError(t, err)
	buf := make([]byte, size)
	n, err := DefaultCoder.Encode(msg, buf)
	require.NoError(t, err)
	return buf[:n]
}

func TestDecodeClearsPayloadOfReusedMessage(t *testing.T) {
	// An unregistered elective option, whose value has no length limit other
	// than the 16-bit option length.
	const opaqueID message.OptionID = 2048
	opaque := func(n int) message.Options {
		half := n / 2
		return message.Options{
			{ID: opaqueID, Value: bytes.Repeat([]byte{'a'}, half)},
			{ID: opaqueID, Value: bytes.Repeat([]byte{'b'}, n-half)},
		}
	}
	// Each frame without a payload uses another length form of RFC 8323
	// section 3.2: zero length, the Len nibble alone, and the 8-bit, 16-bit
	// and 32-bit extended lengths. Options alone fill the frame to the base
	// of each extended form.
	for _, tt := range []struct {
		name      string
		options   message.Options
		firstByte byte
	}{
		{name: "zero length", firstByte: 0x00},
		{name: "length nibble", options: message.Options{{ID: message.URIPath, Value: []byte("a")}}, firstByte: 0x20},
		{name: "8-bit extended length", options: opaque(MessageLength13Base), firstByte: 0xd0},
		{name: "16-bit extended length", options: opaque(MessageLength14Base), firstByte: 0xe0},
		{name: "32-bit extended length", options: opaque(MessageLength15Base), firstByte: 0xf0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withPayload := encodeTestFrame(t, message.Message{
				Code:    codes.Content,
				Token:   []byte{0x01},
				Payload: bytes.Repeat([]byte{0x02}, MessageLength14Base),
			})
			withoutPayload := encodeTestFrame(t, message.Message{Code: codes.GET, Options: tt.options})
			require.Equal(t, tt.firstByte, withoutPayload[0])

			msg := message.Message{Options: make(message.Options, 0, 16)}
			_, err := DefaultCoder.Decode(withPayload, &msg)
			require.NoError(t, err)
			require.NotEmpty(t, msg.Payload)

			n, err := DefaultCoder.Decode(withoutPayload, &msg)
			require.NoError(t, err)
			require.Equal(t, len(withoutPayload), n)
			require.Equal(t, codes.GET, msg.Code)
			require.Empty(t, msg.Token)
			require.Nil(t, msg.Payload)
		})
	}
}
