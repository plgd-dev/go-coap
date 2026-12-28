package client

import "github.com/plgd-dev/go-coap/v3/internal/requestnotsent"

// RequestNotSentError identifies a failure that occurred before transmission.
// Transport errors must not use this wrapper if the peer might have received
// any part of the request. In the error of a whole request, such as that of a
// Do, it can also describe only a later attempt, such as a retransmission of a
// confirmable request or a later payload of its body, while the peer received
// an earlier one.
type RequestNotSentError = requestnotsent.Error
