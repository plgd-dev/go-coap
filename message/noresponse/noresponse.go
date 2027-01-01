package noresponse

import (
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// suppressedClassBit returns the No-Response bit that covers the class of
// code. A client suppresses the responses of class n.xx with the value
// 2**(n-1) (RFC 7967, Section 2.1), so the bit follows from the class, the
// upper three bits of the code (RFC 7252, Section 3). It reports false for a
// code that is not a response, such as the Empty code of an Acknowledgement,
// which No-Response does not suppress.
func suppressedClassBit(code codes.Code) (uint32, bool) {
	if !codes.IsResponseClassCode(code) {
		return 0, false
	}
	class := uint32(code) >> 5
	return 1 << (class - 1), true
}

// IsNoResponseCode validates response code against NoResponse option from request.
// https://www.rfc-editor.org/rfc/rfc7967.txt
//
// The client expresses disinterest in whole response classes, so the class of
// code decides, not the individual code: a server sends back the responses of
// the classes the client has not suppressed, whichever code of such a class it
// answers with.
func IsNoResponseCode(code codes.Code, noRespValue uint32) error {
	bit, isResponse := suppressedClassBit(code)
	if !isResponse {
		return nil
	}
	if noRespValue&bit != 0 {
		return ErrMessageNotInterested
	}
	return nil
}
