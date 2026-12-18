// Package testutil holds helpers for tests; it must not be used in production
// code.
package testutil

import "hash/crc64"

var isoTable = crc64.MakeTable(crc64.ISO)

// TokenHash returns the same value as the deprecated message.Token.Hash. Tests
// use it to build distinct tokens that share a hash.
func TokenHash(token []byte) uint64 {
	return crc64.Checksum(token, isoTable)
}
