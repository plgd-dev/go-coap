package blockwise

import (
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/shrink"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
)

// maxVisitedTransfers is how many transfers of one position a lookup looks at.
// The peer decides how many share a position, so one with more is ambiguous
// instead of being walked to its end for each continuation.
const maxVisitedTransfers = 64

// transferIndex locates cached transfers by their continuation matching position.
type transferIndex[P comparable, T comparable] struct {
	cache     *cache.Cache[blockwiseKey, T]
	mutex     sync.Mutex
	entries   map[blockwiseKey]transferIndexEntry[P, T]
	positions map[P]map[blockwiseKey]struct{}
	// unlinked counts the transfers removed from entries for shrink.Due.
	unlinked int
}

type transferIndexEntry[P comparable, T comparable] struct {
	position P
	transfer T
}

func newTransferIndex[P comparable, T comparable](c *cache.Cache[blockwiseKey, T]) *transferIndex[P, T] {
	return &transferIndex[P, T]{
		cache:     c,
		entries:   make(map[blockwiseKey]transferIndexEntry[P, T]),
		positions: make(map[P]map[blockwiseKey]struct{}),
	}
}

func (i *transferIndex[P, T]) insert(exchangeKey blockwiseKey, transfer T, position P) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if stored, _ := i.lookup(exchangeKey, transfer); !stored {
		return
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, transfer, position)
}

// replace is insert that also removes the other transfers at position from the
// index, so that a lookup finds only transfer there. They stay in the cache.
func (i *transferIndex[P, T]) replace(exchangeKey blockwiseKey, transfer T, position P) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if stored, _ := i.lookup(exchangeKey, transfer); !stored {
		return
	}
	for key := range i.positions[position] {
		i.unlink(key)
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, transfer, position)
}

func (i *transferIndex[P, T]) move(exchangeKey blockwiseKey, transfer T, position P) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	entry, ok := i.entries[exchangeKey]
	if !ok || entry.transfer != transfer {
		return
	}
	if stored, _ := i.lookup(exchangeKey, transfer); !stored {
		i.unlink(exchangeKey)
		return
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, transfer, position)
}

func (i *transferIndex[P, T]) remove(exchangeKey blockwiseKey, transfer T) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if entry, ok := i.entries[exchangeKey]; ok && entry.transfer == transfer {
		i.unlink(exchangeKey)
	}
}

// find looks up transfers indexed under any of positions, counting at most
// two matches. Each transfer is indexed under one position, so none is
// counted twice.
func (i *transferIndex[P, T]) find(positions ...P) (blockwiseKey, int) {
	foundKey, _, matches := i.findAccepted(nil, positions...)
	return foundKey, matches
}

// findAccepted is find counting only the transfers that accept, if not nil,
// reports true for, and also returns the transfer found under the returned
// key. accept runs under the index mutex, so it must not take locks that are
// held while the index is updated.
func (i *transferIndex[P, T]) findAccepted(accept func(T) bool, positions ...P) (blockwiseKey, T, int) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	var foundKey blockwiseKey
	var matching T
	matches := 0
	for _, position := range positions {
		key, n := i.findLocked(position, nil, accept)
		if n == 0 {
			continue
		}
		if matches == 0 {
			foundKey = key
			matching = i.entries[key].transfer
		}
		matches = min(matches+n, 2)
		if matches == 2 {
			break
		}
	}
	return foundKey, matching, matches
}

func (i *transferIndex[P, T]) findWithCurrentPosition(position P, currentPosition func(T) P) (blockwiseKey, int) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	return i.findLocked(position, currentPosition, nil)
}

// findLocked is find for one position, counting only the transfers that
// accept, if not nil, reports true for. It looks at no more than
// maxVisitedTransfers and reports two matches when there are more, as those may
// match too. The caller must hold i.mutex.
func (i *transferIndex[P, T]) findLocked(position P, currentPosition func(T) P, accept func(T) bool) (blockwiseKey, int) {
	var foundKey blockwiseKey
	matches, visited := 0, 0
	for exchangeKey := range i.positions[position] {
		visited++
		if visited > maxVisitedTransfers {
			return foundKey, 2
		}
		if !i.refreshIndexed(exchangeKey, position, currentPosition) {
			continue
		}
		if accept != nil && !accept(i.entries[exchangeKey].transfer) {
			continue
		}
		foundKey = exchangeKey
		matches++
		if matches == 2 {
			break
		}
	}
	return foundKey, matches
}

// refreshIndexed reports whether exchangeKey, indexed under position, still matches it.
// Stale entries are dropped and moved transfers are relinked under their current
// position. The caller must hold i.mutex.
func (i *transferIndex[P, T]) refreshIndexed(exchangeKey blockwiseKey, position P, currentPosition func(T) P) bool {
	entry, ok := i.entries[exchangeKey]
	if !ok {
		keys := i.positions[position]
		delete(keys, exchangeKey)
		if len(keys) == 0 {
			delete(i.positions, position)
		}
		return false
	}
	stored, expired := i.lookup(exchangeKey, entry.transfer)
	if !stored {
		i.unlink(exchangeKey)
		return false
	}
	if expired {
		// Rolling expiration may extend it again, and the cache's onExpire
		// removes it from the index otherwise.
		return false
	}
	if currentPosition == nil {
		return true
	}
	current := currentPosition(entry.transfer)
	if current == entry.position {
		return true
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, entry.transfer, current)
	return current == position
}

func (i *transferIndex[P, T]) length() int {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	return len(i.entries)
}

// lookup reports whether the cache holds transfer under exchangeKey and, if
// so, whether it has expired, from one read of the cache.
func (i *transferIndex[P, T]) lookup(exchangeKey blockwiseKey, transfer T) (stored, expired bool) {
	element, ok := i.cache.Map.Load(exchangeKey)
	if !ok || element.Data() != transfer {
		return false, false
	}
	return true, element.IsExpired(time.Now())
}

func (i *transferIndex[P, T]) link(exchangeKey blockwiseKey, transfer T, position P) {
	i.entries[exchangeKey] = transferIndexEntry[P, T]{position: position, transfer: transfer}
	keys := i.positions[position]
	if keys == nil {
		keys = make(map[blockwiseKey]struct{})
		i.positions[position] = keys
	}
	keys[exchangeKey] = struct{}{}
}

func (i *transferIndex[P, T]) unlink(exchangeKey blockwiseKey) {
	entry, ok := i.entries[exchangeKey]
	if !ok {
		return
	}
	delete(i.entries, exchangeKey)
	keys := i.positions[entry.position]
	delete(keys, exchangeKey)
	if len(keys) == 0 {
		delete(i.positions, entry.position)
	}
	if shrink.Due(&i.unlinked, len(i.entries)) {
		i.shrink()
	}
}

// shrink moves the transfers into new maps. A range over the keys of a position
// goes on over the old ones. The caller must hold i.mutex.
func (i *transferIndex[P, T]) shrink() {
	entries := i.entries
	i.entries = make(map[blockwiseKey]transferIndexEntry[P, T], len(entries))
	i.positions = make(map[P]map[blockwiseKey]struct{})
	for exchangeKey, entry := range entries {
		i.link(exchangeKey, entry.transfer, entry.position)
	}
}
