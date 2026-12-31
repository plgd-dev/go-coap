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

// encodeTestFrameWithEverything encodes a frame with a token, options and a
// payload, so that a message or header reused after decoding it holds all of
// them.
func encodeTestFrameWithEverything(t *testing.T) []byte {
	t.Helper()
	return encodeTestFrame(t, message.Message{
		Code:  codes.Content,
		Token: []byte{0x01, 0x02, 0x03},
		Options: message.Options{
			{ID: message.URIPath, Value: []byte("stale")},
			{ID: message.ContentFormat, Value: []byte{0x2a}},
		},
		Payload: bytes.Repeat([]byte{0x02}, MessageLength14Base),
	})
}

// opaqueOptions returns options, of an unregistered elective option whose
// value has no length limit other than the 16-bit option length, holding n
// bytes of values in total.
func opaqueOptions(n int) message.Options {
	const opaqueID message.OptionID = 2048
	const maxValueLen = 60000
	var opts message.Options
	for n > 0 {
		l := min(n, maxValueLen)
		opts = append(opts, message.Option{ID: opaqueID, Value: bytes.Repeat([]byte{'a'}, l)})
		n -= l
	}
	return opts
}

// decodeWithHeader decodes the first frame in data with DecodeHeader and
// DecodeWithHeader, so that tests reach DecodeWithHeader without the reset
// that Decode does first.
func decodeWithHeader(t *testing.T, data []byte, m *message.Message) (int, error) {
	t.Helper()
	var h MessageHeader
	_, err := DefaultCoder.DecodeHeader(data, &h)
	require.NoError(t, err)
	require.GreaterOrEqual(t, uint32(len(data)), h.MessageLength)
	return DefaultCoder.DecodeWithHeader(data[h.Length:h.MessageLength], h, m)
}

// reusedMessage returns a message that holds a token, options and a payload
// from an earlier frame.
func reusedMessage(t *testing.T) message.Message {
	t.Helper()
	m := message.Message{Options: make(message.Options, 0, 16)}
	_, err := DefaultCoder.Decode(encodeTestFrameWithEverything(t), &m)
	require.NoError(t, err)
	return m
}

func TestDecodeIntoReusedMessage(t *testing.T) {
	// Each frame uses another length form of RFC 8323 section 3.2: zero
	// length, the Len nibble alone, and the 8-bit, 16-bit and 32-bit extended
	// lengths. The option values alone push the frame into the range of each
	// extended form, so the frame needs no payload marker.
	for _, tt := range []struct {
		name      string
		msg       message.Message
		firstByte byte
		// highBytes requires a 32-bit extended length above 16 bits.
		highBytes bool
	}{
		{name: "zero length", msg: message.Message{Code: codes.GET}, firstByte: 0x00},
		{name: "length nibble", msg: message.Message{Code: codes.GET, Options: message.Options{{ID: message.URIPath, Value: []byte("a")}}}, firstByte: 0x20},
		{name: "8-bit extended length", msg: message.Message{Code: codes.GET, Options: opaqueOptions(MessageLength13Base)}, firstByte: 0xd0},
		{name: "16-bit extended length", msg: message.Message{Code: codes.GET, Options: opaqueOptions(MessageLength14Base)}, firstByte: 0xe0},
		{name: "32-bit extended length", msg: message.Message{Code: codes.GET, Options: opaqueOptions(MessageLength15Base)}, firstByte: 0xf0},
		{
			name: "32-bit extended length with high bytes",
			msg: message.Message{
				Code:    codes.GET,
				Options: opaqueOptions(MessageLength15Base + math.MaxUint16 + 1),
			},
			firstByte: 0xf0,
			highBytes: true,
		},
		{
			name: "CSM signal with an option",
			msg: message.Message{
				Code:    codes.CSM,
				Options: message.Options{{ID: message.TCPMaxMessageSize, Value: []byte{0x04, 0x00}}},
			},
			firstByte: 0x30,
		},
		{name: "Ping signal without options", msg: message.Message{Code: codes.Ping}, firstByte: 0x00},
		{
			name: "token without options or payload",
			msg:  message.Message{Code: codes.GET, Token: []byte{0x0a}},
			// One token byte, no options and no payload.
			firstByte: 0x01,
		},
		{
			name: "payload without options",
			msg:  message.Message{Code: codes.POST, Payload: []byte{0x0b}},
			// The payload marker and one payload byte.
			firstByte: 0x20,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frame := encodeTestFrame(t, tt.msg)
			require.Equal(t, tt.firstByte, frame[0])
			if tt.highBytes {
				require.Greater(t, binary.BigEndian.Uint32(frame[1:5]), uint32(math.MaxUint16))
			}

			fresh := message.Message{Options: make(message.Options, 0, 16)}
			n, err := DefaultCoder.Decode(frame, &fresh)
			require.NoError(t, err)
			require.Equal(t, len(frame), n)

			reused := reusedMessage(t)
			n, err = DefaultCoder.Decode(frame, &reused)
			require.NoError(t, err)
			require.Equal(t, len(frame), n)
			require.Equal(t, fresh, reused)

			viaHeader := reusedMessage(t)
			n, err = decodeWithHeader(t, frame, &viaHeader)
			require.NoError(t, err)
			require.Equal(t, len(frame), n)
			require.Equal(t, fresh, viaHeader)

			require.Equal(t, tt.msg.Code, reused.Code)
			require.Len(t, reused.Options, len(tt.msg.Options))
			if len(tt.msg.Token) == 0 {
				require.Nil(t, reused.Token)
			}
			if len(tt.msg.Payload) == 0 {
				require.Nil(t, reused.Payload)
			}
		})
	}
}

func TestDecodeErrorClearsReusedMessage(t *testing.T) {
	for _, tt := range []struct {
		name    string
		data    []byte
		wantErr error
	}{
		{name: "empty data", data: nil, wantErr: message.ErrShortRead},
		{name: "incomplete header", data: []byte{0xd0}, wantErr: message.ErrShortRead},
		{name: "reserved token length", data: []byte{0x09, byte(codes.GET)}, wantErr: message.ErrInvalidTokenLen},
		{name: "incomplete frame", data: []byte{0x20, byte(codes.GET), 0xff}, wantErr: message.ErrShortRead},
		// A payload marker without a payload is a message format error.
		{name: "payload marker without payload", data: []byte{0x10, byte(codes.GET), 0xff}, wantErr: message.ErrPayloadMarkerWithoutPayload},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := reusedMessage(t)
			_, err := DefaultCoder.Decode(tt.data, &msg)
			require.ErrorIs(t, err, tt.wantErr)
			requireCleared(t, msg)
		})
	}

	// DecodeWithHeader itself clears the message on an error in the frame
	// body, without the reset that Decode does first.
	msg := reusedMessage(t)
	_, err := decodeWithHeader(t, []byte{0x10, byte(codes.GET), 0xff}, &msg)
	require.ErrorIs(t, err, message.ErrPayloadMarkerWithoutPayload)
	requireCleared(t, msg)
}

func requireCleared(t *testing.T, msg message.Message) {
	t.Helper()
	require.Equal(t, codes.Empty, msg.Code)
	require.Nil(t, msg.Token)
	require.Empty(t, msg.Options)
	require.Nil(t, msg.Payload)
}

func TestDecodeAliasesData(t *testing.T) {
	frame := encodeTestFrame(t, message.Message{
		Code:    codes.POST,
		Token:   []byte{0x01},
		Options: message.Options{{ID: message.URIPath, Value: []byte("a")}},
		Payload: []byte{0x02},
	})
	msg := message.Message{Options: make(message.Options, 0, 1)}
	_, err := DefaultCoder.Decode(frame, &msg)
	require.NoError(t, err)

	// The frame is: first byte, code, token, option header, option value,
	// payload marker and payload.
	require.Len(t, frame, 7)
	frame[2], frame[4], frame[6] = 0x11, 'b', 0x12
	require.Equal(t, message.Token{0x11}, msg.Token)
	require.Equal(t, []byte("b"), msg.Options[0].Value)
	require.Equal(t, []byte{0x12}, msg.Payload)
}

func TestDecodeHeaderIntoReusedHeader(t *testing.T) {
	frame := encodeTestFrame(t, message.Message{Code: codes.GET})

	var fresh MessageHeader
	_, err := DefaultCoder.DecodeHeader(frame, &fresh)
	require.NoError(t, err)

	var reused MessageHeader
	_, err = DefaultCoder.DecodeHeader(encodeTestFrameWithEverything(t), &reused)
	require.NoError(t, err)
	require.NotNil(t, reused.Token)
	_, err = DefaultCoder.DecodeHeader(frame, &reused)
	require.NoError(t, err)

	require.Equal(t, fresh, reused)
	require.Nil(t, reused.Token)
}

// An options table that is not sorted cannot be encoded: both the size and
// the encoding fail instead of writing a wrapped option delta.
func TestEncodeRejectsUnsortedOptions(t *testing.T) {
	msg := message.Message{
		Code:      codes.GET,
		Type:      message.Confirmable,
		MessageID: 1,
		Options: message.Options{
			{ID: message.URIPath, Value: []byte("a")},
			{ID: message.ETag, Value: []byte{1, 2}},
		},
	}
	_, err := DefaultCoder.Size(msg)
	require.ErrorIs(t, err, message.ErrOptionsNotSorted)
	_, err = DefaultCoder.Encode(msg, make([]byte, 64))
	require.ErrorIs(t, err, message.ErrOptionsNotSorted)
	_, err = DefaultCoder.Encode(msg, nil)
	require.ErrorIs(t, err, message.ErrOptionsNotSorted)
}

func TestEncodeRejectsCodeAboveOneByte(t *testing.T) {
	for _, code := range []codes.Code{256, 256 + codes.GET, 10003} {
		_, err := DefaultCoder.Encode(message.Message{Code: code}, make([]byte, 16))
		require.Error(t, err)
	}
	_, err := DefaultCoder.Encode(message.Message{Code: 255}, make([]byte, 16))
	require.NoError(t, err)
}
