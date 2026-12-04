package message

import (
	"crypto/sha256"
	"errors"
	"io"
)

// GetETag calculates an ETag from the payload using the first 8 bytes of SHA-256.
func GetETag(r io.ReadSeeker) ([]byte, error) {
	hash := sha256.New()
	if r != nil {
		orig, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		_, readErr := io.Copy(hash, r)
		_, restoreErr := r.Seek(orig, io.SeekStart)
		if err := errors.Join(readErr, restoreErr); err != nil {
			return nil, err
		}
	}
	return hash.Sum(nil)[:8], nil
}
