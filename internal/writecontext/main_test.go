package writecontext

import (
	"os"
	"testing"
)

// TestMain runs the tests with resumable stream writes on Windows too: their
// fake transports report exactly the bytes they write. Atomic streams have
// tests of their own.
func TestMain(m *testing.M) {
	SetAtomicStreams(false)
	os.Exit(m.Run())
}
