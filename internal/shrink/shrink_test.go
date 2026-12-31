package shrink

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeleteMovesRemainingEntries(t *testing.T) {
	const size = 100
	m := make(map[int]int)
	for i := range size {
		m[i] = i
	}
	old := m
	deleted := 0
	for i := range size - 1 {
		Delete(&m, i, &deleted)
		require.Len(t, m, size-1-i)
		require.Equal(t, size-1, m[size-1])
	}
	require.Greater(t, len(old), len(m), "the entries are in a new map")
}

func TestDueIsPaidForByDeletions(t *testing.T) {
	const size = 1000
	deleted, moved := 0, 0
	for length := size - 1; length >= 0; length-- {
		if Due(&deleted, length) {
			moved += length
		}
	}
	require.Positive(t, moved)
	require.LessOrEqual(t, moved, size)

	deleted = 0
	require.False(t, Due(&deleted, minCounted-1))
	require.Zero(t, deleted, "a small map is not counted")
}

func TestDeleteDoesNotCountMissingKey(t *testing.T) {
	m := make(map[int]int)
	for i := range 2 * minCounted {
		m[i] = i
	}
	deleted := 0
	Delete(&m, -1, &deleted)
	require.Zero(t, deleted)
	Delete(&m, 0, &deleted)
	require.Equal(t, 1, deleted)
}
