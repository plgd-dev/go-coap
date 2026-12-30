package oscore

import (
	"errors"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// An ErrorResponse is an unprotected response to a request that an
// IncomingRequestHook rejects.
type ErrorResponse struct {
	// Code must be a 4.xx or 5.xx code.
	Code          codes.Code
	ContentFormat message.MediaType
	Payload       []byte
	// Retain is set by a hook that changed its state for the request, such
	// as by ending an EDHOC handshake, so that running it again for a
	// retransmission would answer differently. UDP then does not run the
	// hook again for a copy of the request: it repeats the response to a
	// retransmission of a Confirmable request while its bounded response
	// cache holds it, and sends none otherwise, and ignores a duplicate of a
	// Non-confirmable request. Without Retain, a retransmission runs the hook
	// again, and a rejection that changed nothing, such as of a request
	// before any authentication, is not cached.
	Retain bool
}

// responseError is an IncomingRequestHook error that carries an
// ErrorResponse.
type responseError struct {
	err      error
	response ErrorResponse
}

func (e *responseError) Error() string { return e.err.Error() }

func (e *responseError) Unwrap() error { return e.err }

// WithErrorResponse returns err carrying response. An IncomingRequestHook
// returns it when a protocol it implements specifies the response to a
// request it rejects, such as the EDHOC error message that RFC 9668, Section
// 3.3.1 requires when message_3 in a combined request fails. The transports
// send response unprotected, with its Content-Format option only when it has
// a payload, in place of the OSCORE processing-error response, also when
// OSCORE error responses are disabled: over TCP, and over UDP in an ACK to a
// Confirmable request, which is repeated for its retransmissions when
// response.Retain is set, or as a Non-confirmable message to a
// Non-confirmable one; over UDP not to a request that may have been sent to
// a group. A response whose Code is not a 4.xx or 5.xx code is not sent, and
// err is handled as if returned alone. Only errors returned by an
// IncomingRequestHook are answered this way: a response carried by an error
// of an application adapter, such as a ReplayWindowStore, is ignored, and the
// error is handled like any other processing error.
func WithErrorResponse(err error, response ErrorResponse) error {
	if err == nil {
		err = errors.New("request rejected")
	}
	response.Payload = append([]byte(nil), response.Payload...)
	return &responseError{err: err, response: response}
}

// ErrorResponseFrom returns a copy of the response carried by an error from
// WithErrorResponse, if err carries one with a 4.xx or 5.xx code.
// It inspects all of err, whatever returned it; the transports apply it only
// to the error of an IncomingRequestHook.
func ErrorResponseFrom(err error) (ErrorResponse, bool) {
	var e *responseError
	if !errors.As(err, &e) || e.response.Code < codes.BadRequest || e.response.Code >= 192 {
		return ErrorResponse{}, false
	}
	response := e.response
	response.Payload = append([]byte(nil), response.Payload...)
	return response, true
}
