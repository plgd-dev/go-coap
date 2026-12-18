package message

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/iotest"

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

func TestGetETagNilEqualsEmptyPayload(t *testing.T) {
	fromNil, err := GetETag(nil)
	require.NoError(t, err)
	fromEmpty, err := GetETag(bytes.NewReader(nil))
	require.NoError(t, err)
	require.Equal(t, fromNil, fromEmpty)
}

// dataErrReadSeeker returns the last data together with io.EOF, as an
// io.Reader may. It has no WriteTo, so io.Copy calls Read.
// Reading starts only after GetETag seeked to the start.
type dataErrReadSeeker struct {
	r       *bytes.Reader
	dataErr io.Reader
}

func newDataErrReadSeeker(payload []byte) dataErrReadSeeker {
	r := bytes.NewReader(payload)
	return dataErrReadSeeker{r: r, dataErr: iotest.DataErrReader(r)}
}

func (r dataErrReadSeeker) Read(p []byte) (int, error) {
	return r.dataErr.Read(p)
}

func (r dataErrReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return r.r.Seek(offset, whence)
}

func TestGetETagHashesDataReturnedWithEOF(t *testing.T) {
	payload := []byte("hello world")
	want, err := GetETag(bytes.NewReader(payload))
	require.NoError(t, err)
	got, err := GetETag(newDataErrReadSeeker(payload))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// failingReadSeeker fails reading after the first byte, seeking back to a
// nonzero position, or seeking to the start after moving there. It has no
// WriteTo, so io.Copy calls Read.
type failingReadSeeker struct {
	r             *bytes.Reader
	failRead      bool
	failSeek      bool
	failSeekStart bool
}

var errTest = errors.New("test error")

func (r *failingReadSeeker) Read(p []byte) (int, error) {
	if !r.failRead {
		return r.r.Read(p)
	}
	if pos, _ := r.r.Seek(0, io.SeekCurrent); pos > 0 {
		return 0, errTest
	}
	return r.r.Read(p[:1])
}

func (r *failingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if r.failSeek && whence == io.SeekStart && offset > 0 {
		return 0, errTest
	}
	if r.failSeekStart && whence == io.SeekStart && offset == 0 {
		_, _ = r.r.Seek(0, io.SeekStart)
		return 0, errTest
	}
	return r.r.Seek(offset, whence)
}

func TestGetETagRestoresPositionWhenReadFails(t *testing.T) {
	r := &failingReadSeeker{r: bytes.NewReader([]byte("hello world")), failRead: true}
	_, err := r.Seek(6, io.SeekStart)
	require.NoError(t, err)

	_, err = GetETag(r)
	require.ErrorIs(t, err, errTest)
	position, err := r.r.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(6), position)
}

func TestGetETagReportsFailedRestore(t *testing.T) {
	r := &failingReadSeeker{r: bytes.NewReader([]byte("hello world"))}
	_, err := r.Seek(6, io.SeekStart)
	require.NoError(t, err)
	r.failSeek = true

	_, err = GetETag(r)
	require.ErrorIs(t, err, errTest)
}

func TestGetETagRestoresPositionWhenSeekToStartFails(t *testing.T) {
	r := &failingReadSeeker{r: bytes.NewReader([]byte("hello world"))}
	_, err := r.Seek(6, io.SeekStart)
	require.NoError(t, err)
	r.failSeekStart = true

	_, err = GetETag(r)
	require.ErrorIs(t, err, errTest)
	position, err := r.r.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(6), position)
}

func TestGetETagHashesLargePayload(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	got, err := GetETag(newDataErrReadSeeker(payload))
	require.NoError(t, err)
	want := sha256.Sum256(payload)
	require.Equal(t, want[:8], got)
}
