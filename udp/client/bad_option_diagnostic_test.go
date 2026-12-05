package client

import (
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/stretchr/testify/require"
)

func TestFormatUnknownCriticalOptionsDiagnosticIsBounded(t *testing.T) {
	opts := []message.OptionID{9, 1001, 1003, 65001}
	full := client.FormatUnknownCriticalOptionsDiagnostic(opts)
	require.Equal(t, full, string(formatUnknownCriticalOptionsDiagnostic(opts, len(full))))
	require.Equal(t, full, string(formatUnknownCriticalOptionsDiagnostic(opts, len(full)+10)))
	for maxSize := -1; maxSize < len(full); maxSize++ {
		diagnostic := string(formatUnknownCriticalOptionsDiagnostic(opts, maxSize))
		require.LessOrEqual(t, len(diagnostic), max(maxSize, 0), "maxSize=%d diagnostic=%q", maxSize, diagnostic)
		require.False(t, strings.HasSuffix(diagnostic, ","), "maxSize=%d diagnostic=%q", maxSize, diagnostic)
	}
	require.Equal(t, "unknown critical option(s): 9,...", string(formatUnknownCriticalOptionsDiagnostic(opts, len("unknown critical option(s): 9,..."))))
}
