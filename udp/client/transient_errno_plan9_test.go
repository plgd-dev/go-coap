//go:build plan9

package client

import "syscall"

// Plan 9 has no transient send errno; IsTransientSendError always reports
// false there, so the transient send error tests are skipped.
const (
	errTransientSend            = syscall.ErrorString("no buffer space available")
	errTransientSendIsTransient = false
)
