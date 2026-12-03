# Kubernetes networking and CoAP peer matching

This guide explains how peer matching works across transports and how UDP
source-address changes in Kubernetes can affect response matching. It is
especially relevant to Block2 transfers and Observe notifications.

## How responses are paired

For Block2 transfers initiated through the client's tracked request path,
go-coap pairs a response with the request using the CoAP exchange and token,
and verifies that the response came from the same peer endpoint as the request
destination. The endpoint comparison uses the address observed by the client,
including the port. The check is made when a tracked request has a recorded
peer endpoint and the endpoint supplied at response dispatch is nil or differs
from it. A token match alone is not sufficient when a tracked request exists
for another endpoint.

This prevents a response from another peer that happens to reuse a token from
being accepted as the tracked transfer. If a Block2 response is received from
a different endpoint, it is treated as unpaired; token-based request handlers
are not allowed to claim that endpoint-mismatched response. Unless an
application's unmatched-response handler claims it, the default handling resets
an unmatched Confirmable response.

Observe registrations also remember the peer endpoint used when the request
was sent. On endpoint-validated dispatch paths, a notification from a different
source is not delivered to that observation or allowed to cancel it, even if
the token matches.

An unpaired Block2 response is not delivered to a token-based or tokenless
request handler, even when there is no conflicting tracked request. It may be
handled by a peer-validated Observe registration or an explicitly configured
`UnmatchedResponseHandler`; otherwise, a Confirmable response is reset.
For the general unmatched Block2 and Observe behavior, see the
[UDP guide](../udp/udp.md).

## When can the endpoint differ?

For UDP, the peer is identified by its network address and port in the context
of the local socket. For TCP and TLS, request/response matching is scoped to the
specific stream connection; a certificate identity authenticates the peer but
does not make separate connections the same CoAP session. DTLS likewise has a
connection-scoped security association, although its current network address
can change when Connection IDs (CIDs) are used.

For ordinary UDP clients created with `udp.Dial`, the UDP socket is connected
to one remote endpoint. The operating system normally filters datagrams from
other source endpoints, and `RemoteAddr()` remains the configured peer. A
plain `udp.Client` built on an unconnected UDP socket generally has no
`RemoteAddr()` to record, so this endpoint comparison is not enabled for that
connection.

DTLS can have a different behavior when built over an unconnected UDP
`PacketConn`. If DTLS Connection IDs are negotiated and Pion accepts a valid,
newer Connection ID record from a new peer address, Pion updates the DTLS
connection's `RemoteAddr()` to that address. This is a cryptographically
authenticated peer-address update, but it does not by itself prove that the new
path can receive traffic ([RFC 9146, peer address update](https://www.rfc-editor.org/rfc/rfc9146.html#section-6)).
go-coap records the endpoint when it tracks a BlockWise request or creates an
Observe registration; if the address changes before a response/notification is
dispatched, the current `RemoteAddr()` no longer matches the recorded endpoint.
This can therefore affect DTLS clients that use CID for peer address migration
on a PacketConn that accepts packets from multiple sources. The usual
`dtls.Dial` path uses a connected UDP socket and does not normally receive from
an alternate source address.

A proxy, load balancer, or custom routing path can also cause a mismatch if it
delivers a response under a different source address or port. Kubernetes
Service NAT does not inherently cause this: common UDP Service paths reverse-
translate replies so the client sees the Service endpoint it contacted. The
actual behavior depends on the cluster network implementation and topology.

If legitimate Block2 responses or Observe notifications are rejected in a
deployment:

1. Check the source address and port actually observed by the client for both
   requests and responses. For DTLS, also determine whether the peer address
   changed after a CID record was accepted.
2. Verify that request and response traffic use the intended symmetric path,
   or that the transport's current peer address remains the endpoint recorded
   for the exchange/observation.
3. If the deployment intentionally migrates peers between endpoints, use a
   stable endpoint or an explicit trusted endpoint mapping/pairing policy at
   the application or proxy layer.

There is currently no option to disable endpoint validation or treat arbitrary
addresses as equivalent. For ordinary connected UDP this check is defense in
depth; it is operationally significant for transports such as DTLS CID where a
peer endpoint can change while the logical connection remains active. Disabling
it globally would allow a response from a different peer to match a tracked
request or active observation by token alone.

## DTLS peer-address migration is not supported

go-coap does not currently support DTLS CID peer-address migration for
in-flight BlockWise exchanges or Observe registrations. Pion may update the
DTLS connection's `RemoteAddr()` after accepting a valid CID record from a new
address, but go-coap still matches those exchanges against the endpoint
recorded when the request or observation was created. Consequently, a response
or notification after migration may be rejected as coming from a different
peer.

Use a stable peer address for the lifetime of the CoAP exchange/observation.
Do not treat a changed `RemoteAddr()` alone as proof that an address migration
is safe. Endpoint validation remains enabled for DTLS as well: accepting a new
address requires a stable DTLS-association identity and an explicit
path-validation policy. Supporting DTLS CID peer-address migration will require
a separate feature enhancement.

For the general UDP behavior, see the [UDP guide](../udp/udp.md).
