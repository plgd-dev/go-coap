package pool

import "github.com/plgd-dev/go-coap/v3/message"

// DecodeOptionsOf returns the option table that m keeps across Reset for
// decoding.
func DecodeOptionsOf(m *Message) message.Options {
	return m.decodeOptions
}

// ValueBufferHintOf returns the option value bytes m expects of its next
// message.
func ValueBufferHintOf(m *Message) int {
	return m.valueBufferHint
}

// OptionsHintOf returns the number of options m expects of its next message.
func OptionsHintOf(m *Message) int {
	return m.optionsHint
}

// LenOf returns the number of messages p keeps.
func LenOf(p *Pool) int {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return len(p.messages)
}
