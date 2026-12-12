package queuefull

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

var errQueueFull = errors.New("queue full")

// Dropped messages are reported at most once a second, with how many were
// dropped, and Flush reports those not reported yet.
func TestReporterIsRateLimited(t *testing.T) {
	var reports []error
	report := func(err error) { reports = append(reports, err) }
	from := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
	var r Reporter
	for range 3 {
		r.Report(report, from, errQueueFull)
	}
	require.Len(t, reports, 1)
	require.ErrorIs(t, reports[0], errQueueFull)
	require.Contains(t, reports[0].Error(), "(1 dropped since the last report, the last from 127.0.0.1:5684)")

	r.lastReported = r.lastReported.Add(-reportInterval)
	r.Report(report, from, errQueueFull)
	require.Len(t, reports, 2)
	require.Contains(t, reports[1].Error(), "(3 dropped since the last report")

	r.Report(report, from, errQueueFull)
	require.Len(t, reports, 2)
	r.Flush(report)
	require.Len(t, reports, 3)
	require.ErrorIs(t, reports[2], errQueueFull)
	require.Contains(t, reports[2].Error(), "(1 dropped since the last report")
	r.Flush(report)
	require.Len(t, reports, 3, "nothing is left to flush")

	// Without an errors function, nothing is reported.
	var quiet Reporter
	quiet.Report(nil, from, errQueueFull)
	quiet.Flush(nil)
	require.Zero(t, quiet.drops)
}

// TestReporterWithoutCallback checks that a reporter without a callback
// counts and flushes without reporting.
func TestReporterWithoutCallback(t *testing.T) {
	r := NewICMPErrorReporter()
	require.NotPanics(t, func() {
		r.Report(nil, nil, errors.New("ignored"))
		r.Report(nil, nil, errors.New("ignored"))
		r.Flush(nil)
	})
}
