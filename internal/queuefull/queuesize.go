package queuefull

import "github.com/plgd-dev/go-coap/v3/net/blockwise"

// ReceivedMessageQueueSize returns the size of the received message queue of
// a server connection that drops a message for a full queue. With Q-Block
// enabled, the queue keeps room for twice MAX_PAYLOADS messages, so a burst of
// payloads (RFC 9177 section 7.2) fits while the previous one is processed. A
// size below 1 is returned as is: the connection keeps room for at least one
// message anyway.
func ReceivedMessageQueueSize(size int, mode blockwise.QBlockwiseMode, config blockwise.QBlockwiseConfig) int {
	if mode == blockwise.QBlockwiseDisabled {
		return size
	}
	resolved, err := config.Resolve()
	if err != nil {
		return size
	}
	// Resolve accepts MaxPayloads between 1 and 256 only, so the burst fits an
	// int on every platform.
	return max(size, int(2*resolved.MaxPayloads))
}
