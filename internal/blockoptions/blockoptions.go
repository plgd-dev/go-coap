// Package blockoptions has the rules for Block1 and Block2 (RFC 7959) that
// block-wise transfer and the connections share.
package blockoptions

import (
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

// RequiresStoredResponse reports whether r, a request of a method with a body,
// asks for a later block of a response. Only a stored response can answer it:
// the handler would apply the request again (RFC 7959 section 2.4). A Block1
// option makes no difference, as a new request can ask only for block 0.
func RequiresStoredResponse(r *pool.Message) bool {
	switch r.Code() {
	case codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH:
	default:
		return false
	}
	block, err := r.GetOptionUint32(message.Block2)
	// The number is above the 4 bits of M and SZX (RFC 7959 section 2.2).
	return err == nil && block>>4 > 0
}

// RemoveResponseBlock1 removes Block1 from resp, a response to be sent.
// Block-wise transfer adds the one that acknowledges the request; one that the
// application set, e.g. as it copied the options of another response, would
// acknowledge a wrong block. A 2.31 or 4.13 keeps it (RFC 7959 section 2.9).
func RemoveResponseBlock1(resp *pool.Message) {
	switch code := resp.Code(); {
	case !codes.IsResponseClassCode(code), code == codes.Continue, code == codes.RequestEntityTooLarge:
	case resp.HasOption(message.Block1):
		resp.Remove(message.Block1)
	}
}
