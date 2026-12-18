package net

import "sync"

// closeSignal is a channel closed when a listener is closed. Its zero value is
// ready to use.
type closeSignal struct {
	init sync.Once
	ch   chan struct{}
}

func (s *closeSignal) done() chan struct{} {
	s.init.Do(func() { s.ch = make(chan struct{}) })
	return s.ch
}

// fire closes the channel; it must be called at most once.
func (s *closeSignal) fire() {
	close(s.done())
}
