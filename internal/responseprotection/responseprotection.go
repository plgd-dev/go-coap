// Package responseprotection tells how a connection with OSCORE accepted a
// received response.
package responseprotection

// State is what OSCORE decided about a received response. It is kept in the
// message, not only in its context, which the application may replace before
// the response is handled.
type State uint8

const (
	// Undecided is the state of any message that OSCORE has not accepted as a
	// response, also of every message of a connection without OSCORE.
	Undecided State = iota
	// Verified is a response that was protected and has been verified.
	Verified
	// UnprotectedError is an error response to a protected request that may
	// come unprotected (RFC 8613 section 8.3).
	UnprotectedError
	// UnprotectedProxyError is an error response of a proxy to a protected
	// request.
	UnprotectedProxyError
	// UnsolicitedPlaintext is a plaintext response to no request of the
	// connection, which the plaintext policy permits.
	UnsolicitedPlaintext
	// ExpectedPlaintext is a plaintext response to a request that was sent
	// without protection outside the connection.
	ExpectedPlaintext
)

// Plaintext reports whether s is the state of a plaintext response that
// answers no protected request.
func (s State) Plaintext() bool {
	return s == UnsolicitedPlaintext || s == ExpectedPlaintext
}
