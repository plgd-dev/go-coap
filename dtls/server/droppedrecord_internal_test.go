package server

import (
	"errors"
	"fmt"
	"net"
	"testing"

	piondtls "github.com/pion/dtls/v3"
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
			require.Equal(t, tt.want, isDroppedRecordError(tt.err))
		})
	}
}
