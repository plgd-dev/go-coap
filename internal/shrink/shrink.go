// Package shrink gives back the memory of maps that live long: a Go map keeps
// the size it grew to when its entries are deleted.
package shrink

import "maps"

// minCounted is the length below which a map is too small to be replaced.
const minCounted = 8

// Due counts a deletion that left length entries in a map, and reports whether
// the remaining entries are to be moved into a new map now: after as many
// deletions as entries are left, so each moved entry is paid for by a deletion.
// deleted is the count, which belongs to the map.
func Due(deleted *int, length int) bool {
	if *deleted == 0 && length < minCounted {
		return false
	}
	*deleted++
	if *deleted < length {
		return false
	}
	*deleted = 0
	return true
}

// Delete deletes key from *m and replaces *m by a new map when that is Due. A
// range over *m that deletes entries goes on over the old map.
func Delete[M ~map[K]V, K comparable, V any](m *M, key K, deleted *int) {
	length := len(*m)
	delete(*m, key)
	if len(*m) == length { // there was no entry
		return
	}
	if !Due(deleted, len(*m)) {
		return
	}
	next := make(M, len(*m))
	maps.Copy(next, *m)
	*m = next
}
