package testutil

import "runtime"

// LiveHeap returns the size in bytes of the heap after a garbage collection.
func LiveHeap() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc) //nolint:gosec
}
