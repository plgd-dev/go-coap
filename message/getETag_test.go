package message

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetETagUsesSHA256PrefixAndRestoresPosition(t *testing.T) {
	payload := []byte("hello world")
	reader := bytes.NewReader(payload)
	_, err := reader.Seek(6, io.SeekStart)
	require.NoError(t, err)

	got, err := GetETag(reader)
	require.NoError(t, err)
	require.Equal(t, []byte{0xb9, 0x4d, 0x27, 0xb9, 0x93, 0x4d, 0x3e, 0x08}, got)
	position, err := reader.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(6), position)
}

func TestGetETagNilPayload(t *testing.T) {
	got, err := GetETag(nil)
	require.NoError(t, err)
	require.Equal(t, []byte{0xe3, 0xb0, 0xc4, 0x42, 0x98, 0xfc, 0x1c, 0x14}, got)
}
