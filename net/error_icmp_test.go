//go:build !plan9

package net

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/stretchr/testify/require"
)

const opWrite = "write"

// TestIsPeerUnreachableErrorClassification checks the classification of the
// errors of each platform (peerUnreachableErrnos, notPeerUnreachableErrnos),
// as the net package reports them for a UDP read and write.
func TestIsPeerUnreachableErrorClassification(t *testing.T) {
	wrap := func(op string, err error) error {
		return fmt.Errorf("cannot %v: %w", op, &net.OpError{Op: op, Net: udpNetwork, Err: os.NewSyscallError(op, err)})
	}
	for _, errno := range peerUnreachableErrnos() {
		for _, op := range []string{"read", opWrite} {
			require.True(t, IsPeerUnreachableError(wrap(op, errno)), "%v %v (%d)", op, errno, uint64(errno))
			require.True(t, IsLostDatagramError(wrap(op, errno)), "%v %v (%d)", op, errno, uint64(errno))
		}
	}
	for _, errno := range notPeerUnreachableErrnos() {
		require.False(t, IsPeerUnreachableError(wrap("read", errno)), "%v (%d)", errno, uint64(errno))
	}
	require.False(t, IsPeerUnreachableError(nil))
	require.False(t, IsPeerUnreachableError(context.Canceled))
	require.False(t, IsPeerUnreachableError(net.ErrClosed))
	require.False(t, IsLostDatagramError(nil))
}

// TestIsLostDatagramErrorNotSent checks that a write that was not sent because
// its context ended is never a lost datagram, even with the error of a failed
// attempt joined to it.
func TestIsLostDatagramErrorNotSent(t *testing.T) {
	for _, errno := range peerUnreachableErrnos() {
		attempt := &net.OpError{Op: opWrite, Net: udpNetwork, Err: os.NewSyscallError(opWrite, errno)}
		require.True(t, IsLostDatagramError(attempt))
		for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded, ErrWriteTimeout} {
			require.False(t, IsLostDatagramError(errors.Join(ctxErr, attempt)), "%v %v", ctxErr, errno)
		}
		require.False(t, IsLostDatagramError(&requestnotsent.Error{Err: attempt}), "%v", errno)
	}
}

// TestIsDroppedResponseError checks that a message size error keeps the
// connection after a response write, unless the write was not sent.
func TestIsDroppedResponseError(t *testing.T) {
	for _, errno := range append(peerUnreachableErrnos(), messageSizeErrno()) {
		attempt := &net.OpError{Op: opWrite, Net: udpNetwork, Err: os.NewSyscallError(opWrite, errno)}
		require.True(t, IsDroppedResponseError(attempt), "%v", errno)
		require.False(t, IsDroppedResponseError(errors.Join(context.Canceled, attempt)), "%v", errno)
		require.False(t, IsDroppedResponseError(&requestnotsent.Error{Err: attempt}), "%v", errno)
	}
	require.False(t, IsLostDatagramError(os.NewSyscallError(opWrite, messageSizeErrno())))
	require.False(t, IsDroppedResponseError(nil))
	require.False(t, IsDroppedResponseError(net.ErrClosed))
}
