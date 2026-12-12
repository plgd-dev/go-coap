package client

import (
	"os"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
)

// TestMain runs the tests with resumable stream writes on Windows too: their
// fake transports report exactly the bytes they write. Atomic streams have
// tests of their own.
func TestMain(m *testing.M) {
	writecontext.SetAtomicStreams(false)
	os.Exit(m.Run())
}
