// Package messageid hands out the message IDs of an endpoint.
package messageid

import (
	"math"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

const (
	// groups is the number of groups the message IDs are divided into. The last
	// use is kept per group, so a few hundred bytes cover all 65536 IDs. An ID
	// is then held back for as long as the last one of its group, which costs
	// at most one group of 2048 IDs, 3 % of the highest rate.
	groups    = 32
	groupSize = (math.MaxUint16 + 1) / groups
)

// epoch is what the last uses are relative to. It precedes them all, so zero
// means that a group was not used.
var epoch = time.Now().Add(-time.Second)

// Sequence hands out message IDs in ascending order and tells when one would
// repeat too early. It is safe for concurrent use and may be shared by the
// connections to one endpoint.
type Sequence struct {
	// Counter holds the last ID in its low 16 bits.
	Counter *atomic.Uint32

	mutex sync.Mutex
	// current is the number of the group of the last ID, counted over all passes
	// of the sequence, and before is when the last ID of that group was handed out
	// in an earlier pass.
	current uint32
	before  time.Duration
	// lastUse is when the last ID of each group was handed out.
	lastUse [groups]time.Duration
}

// New returns a sequence that continues after the value of counter.
func New(counter *atomic.Uint32) *Sequence {
	return &Sequence{Counter: counter}
}

// Next returns the next message ID, whenever it was used before.
func (s *Sequence) Next(now time.Time) uint16 {
	id, _ := s.NextUnused(now, 0)
	return id
}

// NextUnused returns the next message ID. It returns false, and takes no ID,
// when that ID may have been handed out less than lifetime ago. Without a lifetime
// it always returns one.
func (s *Sequence) NextUnused(now time.Time, lifetime time.Duration) (uint16, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for {
		last := s.Counter.Load()
		id := uint16((last + 1) & math.MaxUint16)
		// The number tells a later pass of the same group, which others that
		// advance the counter may have reached meanwhile.
		number := (last + 1) / groupSize
		group := number % groups
		before := s.before
		if number != s.current {
			before = s.lastUse[group]
		}
		// A caller may have taken now before the last use, so the age can be negative.
		if lifetime > 0 && before != 0 && now.Sub(epoch)-before < lifetime {
			return 0, false
		}
		// Others may advance the counter as well, see client.WithMessageIDCounter.
		if s.Counter.CompareAndSwap(last, last+1) {
			s.current, s.before = number, before
			// A caller may have taken now before another one that was faster.
			s.lastUse[group] = max(s.lastUse[group], now.Sub(epoch))
			return id, true
		}
	}
}
