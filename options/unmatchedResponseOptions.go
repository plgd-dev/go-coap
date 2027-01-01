package options

import (
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
)

// UnmatchedResponseHandlerOpt configures the handler of unmatched responses.
type UnmatchedResponseHandlerOpt struct {
	handler udpClient.UnmatchedResponseHandlerFunc
}

func (o UnmatchedResponseHandlerOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.UnmatchedResponseHandler = o.handler
}

func (o UnmatchedResponseHandlerOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.UnmatchedResponseHandler = o.handler
}

func (o UnmatchedResponseHandlerOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.UnmatchedResponseHandler = o.handler
}

// WithUnmatchedResponseHandler sets a handler for the responses and
// notifications that no request or observation of their connection matches,
// over UDP and DTLS. Without one, or when it returns false, a Confirmable one
// gets a Reset, which ends the observation at the peer (RFC 7641, section
// 3.6). When it returns true, the message counts as handled and a Confirmable
// one is acknowledged. An application that knows the token, for example of an
// observation it restored after a restart, can so keep the observation.
//
// With it, a response from a peer without a connection creates one on a UDP
// server, as a request does, and takes a slot of WithMaxConnections. The
// responses to a discovery go to the discovery instead. See
// udpClient.Config.UnmatchedResponseHandler for when it is not called.
func WithUnmatchedResponseHandler(handler udpClient.UnmatchedResponseHandlerFunc) UnmatchedResponseHandlerOpt {
	return UnmatchedResponseHandlerOpt{handler: handler}
}
