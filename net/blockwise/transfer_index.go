package blockwise

import (
	"sync"

	"github.com/plgd-dev/go-coap/v3/pkg/cache"
)

// transferIndex locates cached transfers by their continuation matching position.
type transferIndex[P comparable, T comparable] struct {
	cache     *cache.Cache[uint64, T]
	mutex     sync.Mutex
	entries   map[uint64]transferIndexEntry[P, T]
	positions map[P]map[uint64]struct{}
}

type transferIndexEntry[P comparable, T comparable] struct {
	position P
	transfer T
}

func newTransferIndex[P comparable, T comparable](c *cache.Cache[uint64, T]) *transferIndex[P, T] {
	return &transferIndex[P, T]{
		cache:     c,
		entries:   make(map[uint64]transferIndexEntry[P, T]),
		positions: make(map[P]map[uint64]struct{}),
	}
}

func (i *transferIndex[P, T]) insert(exchangeKey uint64, transfer T, position P) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if !i.isCached(exchangeKey, transfer) {
		return
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, transfer, position)
}

func (i *transferIndex[P, T]) move(exchangeKey uint64, transfer T, position P) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	entry, ok := i.entries[exchangeKey]
	if !ok || entry.transfer != transfer {
		return
	}
	if !i.isStored(exchangeKey, transfer) {
		i.unlink(exchangeKey)
		return
	}
	i.unlink(exchangeKey)
	i.link(exchangeKey, transfer, position)
}

func (i *transferIndex[P, T]) remove(exchangeKey uint64, transfer T) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if entry, ok := i.entries[exchangeKey]; ok && entry.transfer == transfer {
		i.unlink(exchangeKey)
	}
}

// find looks up transfers indexed under any of positions, counting at most
// two matches. Each transfer is indexed under one position, so none is
// counted twice.
func (i *transferIndex[P, T]) find(positions ...P) (uint64, int) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	var matchingKey uint64
	matches := 0
	for _, position := range positions {
		key, n := i.findLocked(position, nil)
		if n == 0 {
			continue
		}
		if matches == 0 {
			matchingKey = key
		}
		matches = min(matches+n, 2)
		if matches == 2 {
			break
		}
	}
	return matchingKey, matches
}

func (i *transferIndex[P, T]) findWithCurrentPosition(position P, currentPosition func(T) P) (uint64, int) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	return i.findLocked(position, currentPosition)
}

// findLocked is find for one position. The caller must hold i.mutex.
func (i *transferIndex[P, T]) findLocked(position P, currentPosition func(T) P) (uint64, int) {
	var matchingKey uint64
	matches := 0
	for exchangeKey := range i.positions[position] {
		if !i.refreshIndexed(exchangeKey, position, currentPosition) {
			continue
		}
		matchingKey = exchangeKey
		matches++
		if matches == 2 {
			break
		}
	}
	return matchingKey, matches
}

// refreshIndexed reports whether exchangeKey, indexed under position, still matches it.
// Stale entries are dropped and moved transfers are relinked under their current
// position. The caller must hold i.mutex.
func (i *transferIndex[P, T]) refreshIndexed(exchangeKey uint64, position P, currentPosition func(T) P) bool {
	entry, ok := i.entries[exchangeKey]
	if !ok {
		keys := i.positions[position]
		delete(keys, exchangeKey)
		if len(keys) == 0 {
			delete(i.positions, position)
		}
		return false
	}
	if !i.isStored(exchangeKey, entry.transfer) {
		i.unlink(exchangeKey)
		return false
	}
	if !i.isCached(exchangeKey, entry.transfer) {
		// Expired but still stored: rolling expiration may extend it again,
		// and the cache's onExpire removes it from the index otherwise.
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

// isStored reports whether the cache holds transfer under exchangeKey, expired
// or not.
func (i *transferIndex[P, T]) isStored(exchangeKey uint64, transfer T) bool {
	element, ok := i.cache.Map.Load(exchangeKey)
	return ok && element.Data() == transfer
}

// isCached reports whether the cache holds transfer under exchangeKey and it
// has not expired.
func (i *transferIndex[P, T]) isCached(exchangeKey uint64, transfer T) bool {
	element := i.cache.Load(exchangeKey)
	return element != nil && element.Data() == transfer
}

func (i *transferIndex[P, T]) link(exchangeKey uint64, transfer T, position P) {
	i.entries[exchangeKey] = transferIndexEntry[P, T]{position: position, transfer: transfer}
	keys := i.positions[position]
	if keys == nil {
		keys = make(map[uint64]struct{})
		i.positions[position] = keys
	}
	keys[exchangeKey] = struct{}{}
}

func (i *transferIndex[P, T]) unlink(exchangeKey uint64) {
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
}
