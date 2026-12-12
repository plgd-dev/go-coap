//go:build !plan9

package net

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"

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
