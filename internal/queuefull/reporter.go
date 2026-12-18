// Package queuefull sizes the received message queue of a server connection
// and reports messages that a server drops because that queue is full.
package queuefull

import (
	"fmt"
	"net"
	"time"
)

// reportInterval is the shortest time between two reports.
const reportInterval = time.Second

// Reporter reports dropped messages at most once a second, with how many were
// dropped, so that a flood of dropped datagrams does not flood the error log.
// It is not safe for concurrent use: callers that report from more than one
// goroutine serialize their calls.
//
// The limit is per reporter: each session has its own, so many sessions can
// each report once a second. Messages dropped after a report are counted, and
// reported with the next one, a second or more later, or by Flush when the
// session ends, which can be much later if no more messages are dropped.
//
// Summary and Counted, if set, replace "dropping incoming messages" at the
// start of a report and "dropped" in its count, for a reporter of errors
// other than dropped messages.
type Reporter struct {
	Summary string
	Counted string

	drops        int
	lastFrom     net.Addr
	lastErr      error
	lastReported time.Time
}

// Report counts a message from remoteAddr dropped with err and reports the
// count to errors, unless it reported less than a second ago.
func (r *Reporter) Report(errors func(error), remoteAddr net.Addr, err error) {
	r.drops++
	r.lastFrom = remoteAddr
	r.lastErr = err
	now := time.Now()
	if !r.lastReported.IsZero() && now.Sub(r.lastReported) < reportInterval {
		return
	}
	r.report(errors)
	r.lastReported = now
}

// Flush reports the messages dropped since the last report, if any, for
// example when the connection ends.
func (r *Reporter) Flush(errors func(error)) {
	if r.drops > 0 {
		r.report(errors)
	}
}

func (r *Reporter) report(errors func(error)) {
	if errors != nil {
		summary := r.Summary
		if summary == "" {
			summary = "dropping incoming messages"
		}
		counted := r.Counted
		if counted == "" {
			counted = "dropped"
		}
		errors(fmt.Errorf("%s (%d %s since the last report, the last from %v): %w", summary, r.drops, counted, r.lastFrom, r.lastErr))
	}
	r.drops = 0
	r.lastFrom = nil
	r.lastErr = nil
}

// NewICMPErrorReporter returns the reporter of the ICMP/ICMPv6 errors that a
// UDP or DTLS session reads for earlier datagrams and ignores: anyone who can
// send ICMP errors for the path can make the session read them.
func NewICMPErrorReporter() Reporter {
	return Reporter{Summary: "ignoring ICMP errors for earlier datagrams", Counted: "received"}
}
