package server

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/stretchr/testify/require"
)

// Only a record larger than the read buffer, outside the handshake and not a
// network error, is taken for a record that pion/dtls dropped.
func TestIsDroppedRecordError(t *testing.T) {
	tooLarge := &piondtls.TemporaryError{Err: errors.New("buffer is too small")}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "record larger than the buffer", err: tooLarge, want: true},
		{name: "wrapped record larger than the buffer", err: fmt.Errorf("read: %w", tooLarge), want: true},
		{name: "in a handshake error", err: &piondtls.HandshakeError{Err: tooLarge}, want: false},
		{name: "network error", err: &piondtls.TemporaryError{Err: &net.OpError{Op: "read", Net: "udp", Err: errors.New("connection refused")}}, want: false},
		{name: "application data of epoch 0", err: &piondtls.TemporaryError{Err: errors.New("ApplicationData with epoch of 0")}, want: false},
		{name: "unhandled content type", err: &piondtls.TemporaryError{Err: errors.New("unhandled contentType")}, want: false},
		{name: "invalid content type", err: &piondtls.TemporaryError{Err: errors.New("invalid content type")}, want: false},
		{name: "not temporary", err: errors.New("buffer is too small"), want: false},
		{name: "temporary without a cause", err: &piondtls.TemporaryError{}, want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isDroppedRecordError(tt.err, false))
		})
	}
}

// pion/dtls/v4 returns the error of a record larger than the read buffer as
// is; coapNet.Conn wraps its handshake errors in a handshake.Error.
func TestIsDroppedRecordErrorV4(t *testing.T) {
	tooLarge := errors.New("buffer is too small")
	opErr := &net.OpError{Op: "recvfrom", Net: "udp4", Err: tooLarge}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "record larger than the buffer", err: tooLarge, want: true},
		{name: "wrapped record larger than the buffer", err: fmt.Errorf("read: %w", tooLarge), want: true},
		{name: "in a handshake error", err: &handshake.Error{Err: tooLarge}, want: false},
		{name: "wrapped handshake error", err: fmt.Errorf("read: %w", &handshake.Error{Err: tooLarge}), want: false},
		{name: "network error", err: opErr, want: false},
		{name: "other error", err: errors.New("invalid content type"), want: false},
		{name: "v3 temporary error", err: &piondtls.TemporaryError{Err: errors.New("invalid content type")}, want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isDroppedRecordError(tt.err, true))
		})
	}
}

// A handshake error of a pion/dtls/v4 connection is not recoverable, even
// when it is caused by an ICMP error.
func TestIsRecoverableNetworkErrorHandshakeV4(t *testing.T) {
	refused := &net.OpError{Op: "recvfrom", Net: "udp4", Err: syscall.ECONNREFUSED}
	if !isRecoverableNetworkError(refused) {
		t.Skip("the system does not report ECONNREFUSED as a peer unreachable error")
	}
	require.False(t, isRecoverableNetworkError(&handshake.Error{Err: refused}))
}
