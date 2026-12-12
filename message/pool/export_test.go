package pool

import "github.com/plgd-dev/go-coap/v3/message"

// DecodeOptionsOf returns the option table that m keeps across Reset for
// decoding.
func DecodeOptionsOf(m *Message) message.Options {
	return m.decodeOptions
}
