package oscoreregistration_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/stretchr/testify/require"
)

type record = oscoreregistration.Record

type observation struct{ record }

func contextOf(o *observation) any {
	return oscoreregistration.SecurityContext(oscoreregistration.ForDeregistration(context.Background(), &o.record))
}

func TestDeregistrationUsesContextOfNewestRegistrationSent(t *testing.T) {
	o := &observation{}
	require.Nil(t, contextOf(o), "no registration was protected")

	oscoreregistration.Protected(o, "first")(false)
	require.Equal(t, "first", contextOf(o), "a failed write may have sent the first registration")

	settled := oscoreregistration.Protected(o, "second")
	require.Equal(t, "second", contextOf(o))
	settled(false)
	require.Equal(t, "first", contextOf(o))

	settled = oscoreregistration.Protected(o, "third")
	oscoreregistration.Protected(o, "fourth")
	settled(false)
	require.Equal(t, "fourth", contextOf(o), "a registration sent later is kept")

	settled = oscoreregistration.Protected(o, "fifth")
	oscoreregistration.Protected(o, "fifth")
	settled(false)
	require.Equal(t, "fifth", contextOf(o), "a registration sent later with the same context is kept")
}

// Registrations that were not sent are skipped in whatever order that becomes
// known, down to the newest one that was sent, may have been, or is not settled.
func TestUnsentRefreshesSettledInAnyOrder(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		for _, first := range []any{"first", nil} {
			o := &observation{}
			if first != nil {
				oscoreregistration.Protected(o, first)(true)
			}
			oscoreregistration.Accepted(&o.record)
			var settled [3]func(bool)
			for i, refresh := range []string{"a", "b", "c"} {
				settled[i] = oscoreregistration.Protected(o, refresh)
			}
			for _, i := range order {
				settled[i](false)
			}
			require.Equal(t, first, contextOf(o), "order %v", order)
		}
	}
}

func TestUnsentRefreshesStopAtRegistrationSent(t *testing.T) {
	o := &observation{}
	oscoreregistration.Protected(o, "first")(true)
	oscoreregistration.Accepted(&o.record)
	settledA := oscoreregistration.Protected(o, "a")
	settledB := oscoreregistration.Protected(o, "b")
	settledC := oscoreregistration.Protected(o, "c")
	settledC(false)
	require.Equal(t, "b", contextOf(o), "b may still be sent")
	settledB(true)
	settledA(false)
	require.Equal(t, "b", contextOf(o))
}

// While no registration was accepted, one of them is kept although none was
// sent, so that the deregistration does not go without OSCORE.
func TestUnsentRegistrationsBeforeAcceptance(t *testing.T) {
	o := &observation{}
	settledA := oscoreregistration.Protected(o, "a")
	settledB := oscoreregistration.Protected(o, "b")
	settledA(false)
	require.Equal(t, "b", contextOf(o))
	settledB(false)
	require.Equal(t, "a", contextOf(o))
}

// A protected refresh that was not sent, before the plaintext registration was
// accepted, is undone once it is. One that is not settled yet is kept.
func TestUnsentRefreshBeforePlaintextRegistrationIsAccepted(t *testing.T) {
	o := &observation{}
	settledA := oscoreregistration.Protected(o, "a")
	settledB := oscoreregistration.Protected(o, "b")
	settledB(false)
	settledA(false)
	require.Equal(t, "a", contextOf(o), "no registration was accepted")
	oscoreregistration.Accepted(&o.record)
	require.Nil(t, contextOf(o))

	o = &observation{}
	settledA = oscoreregistration.Protected(o, "a")
	oscoreregistration.Accepted(&o.record)
	require.Equal(t, "a", contextOf(o), "it may still be sent")
	settledA(false)
	require.Nil(t, contextOf(o))
}

// The record does not keep the contexts of all the registrations before.
func TestSentRegistrationReleasesTheOnesBefore(t *testing.T) {
	o := &observation{}
	replaced := make(chan struct{})
	func() {
		first := new([64]byte)
		runtime.AddCleanup(first, func(done chan struct{}) { close(done) }, replaced)
		oscoreregistration.Protected(o, first)(true)
	}()
	oscoreregistration.Protected(o, "second")(true)
	require.Eventually(t, func() bool {
		runtime.GC()
		select {
		case <-replaced:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, "second", contextOf(o))
}

func TestUnsentRefreshOfPlaintextRegistration(t *testing.T) {
	o := &observation{}
	oscoreregistration.Accepted(&o.record)
	settled := oscoreregistration.Protected(o, "refresh")
	require.Equal(t, "refresh", contextOf(o))
	settled(false)
	require.Nil(t, contextOf(o))
}

func TestObservationWithoutRecord(t *testing.T) {
	for _, o := range []any{nil, struct{}{}} {
		require.NotPanics(t, func() { oscoreregistration.Protected(o, "context")(false) })
	}
}

func TestNilContext(t *testing.T) {
	var none context.Context
	require.Nil(t, oscoreregistration.SecurityContext(none))
	o := &observation{}
	require.Nil(t, oscoreregistration.ForDeregistration(none, &o.record))
	oscoreregistration.Protected(o, "context")
	ctx := oscoreregistration.ForDeregistration(none, &o.record)
	require.Equal(t, "context", oscoreregistration.SecurityContext(ctx))
	require.Equal(t, "context", oscoreregistration.SecurityContext(oscoreregistration.Copy(none, ctx)))
}
