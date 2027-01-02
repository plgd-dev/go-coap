package server

import (
	"container/list"
	"errors"
	"fmt"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/messageid"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
)

// ErrEndpointMessageIDsFull means that no endpoint sequence can be safely evicted.
var ErrEndpointMessageIDsFull = errors.New("endpoint message ID cache is full")

type endpointMessageID struct {
	endpoint string
	sequence *messageid.Sequence
	element  *list.Element
	users    int
	expires  time.Time
}

// Access is serialized by Server.connsMutex.
type endpointMessageIDs struct {
	limit     uint32
	unlimited bool
	entries   map[string]*endpointMessageID
	byOrder   map[*list.Element]*endpointMessageID
	order     list.List
}

func newEndpointMessageIDs(limit uint32, unlimited bool) *endpointMessageIDs {
	return &endpointMessageIDs{
		limit: limit, unlimited: unlimited, entries: make(map[string]*endpointMessageID),
		byOrder: make(map[*list.Element]*endpointMessageID),
	}
}

// admits reports whether acquire would succeed for endpoint at now.
func (m *endpointMessageIDs) admits(endpoint string, now time.Time) bool {
	if m.entries[endpoint] != nil || m.unlimited || uint64(len(m.entries)) < uint64(m.limit) {
		return true
	}
	oldest := m.order.Front()
	return oldest != nil && !now.Before(m.byOrder[oldest].expires)
}

func (m *endpointMessageIDs) acquire(endpoint string, initial func() uint32, now time.Time) (*messageid.Sequence, error) {
	if entry := m.entries[endpoint]; entry != nil {
		if entry.element != nil {
			delete(m.byOrder, entry.element)
			m.order.Remove(entry.element)
			entry.element = nil
		}
		entry.users++
		return entry.sequence, nil
	}
	if !m.unlimited && uint64(len(m.entries)) >= uint64(m.limit) {
		oldest := m.order.Front()
		if oldest == nil || now.Before(m.byOrder[oldest].expires) {
			return nil, ErrEndpointMessageIDsFull
		}
		entry := m.byOrder[oldest]
		delete(m.entries, entry.endpoint)
		delete(m.byOrder, oldest)
		m.order.Remove(oldest)
	}
	sequence := messageid.New(atomic.NewUint32(initial()))
	entry := &endpointMessageID{endpoint: endpoint, sequence: sequence, users: 1}
	m.entries[endpoint] = entry
	return sequence, nil
}

func (m *endpointMessageIDs) release(endpoint string, now time.Time) error {
	entry := m.entries[endpoint]
	if entry == nil || entry.users <= 0 {
		return fmt.Errorf("cannot release endpoint message ID sequence %q: not acquired", endpoint)
	}
	entry.users--
	if entry.users == 0 {
		entry.expires = now.Add(client.ExchangeLifetime)
		entry.element = m.order.PushBack(nil)
		m.byOrder[entry.element] = entry
	}
	return nil
}
