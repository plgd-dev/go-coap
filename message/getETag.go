package message

import (
	"crypto/sha256"
	"errors"
	"io"
)

// GetETag calculates an ETag from the whole payload of r: the first 8 bytes
// (the maximum ETag length, RFC 7252 section 5.10.6) of its SHA-256 digest. A
// nil r is treated as an empty payload. GetETag returns r to its position,
// also when reading fails; only when r cannot report or restore its position
// is it left elsewhere, and the error says so.
//
// An 8-byte ETag identifies a representation; it does not protect its
// integrity: whoever controls two representations can make their ETags
// collide with about 2^32 work. Use OSCORE or (D)TLS for integrity.
func GetETag(r io.ReadSeeker) ([]byte, error) {
	hash := sha256.New()
	if r != nil {
		orig, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			// A failed Seek may still have moved the reader.
			_, restoreErr := r.Seek(orig, io.SeekStart)
			return nil, errors.Join(err, restoreErr)
		}
		_, readErr := io.Copy(hash, r)
		_, restoreErr := r.Seek(orig, io.SeekStart)
		if err := errors.Join(readErr, restoreErr); err != nil {
			return nil, err
		}
	}
	return hash.Sum(nil)[:8:8], nil
}
