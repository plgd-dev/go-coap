# Kubernetes networking and CoAP peer matching

This guide explains how UDP source-address changes in Kubernetes can affect
response matching in the go-coap client. It is especially relevant to Block2
transfers and Observe notifications.

## How responses are paired

For Block2 transfers initiated through the client's tracked request path,
go-coap pairs a response with the request using the CoAP exchange and token,
and verifies that the response came from the same peer endpoint as the request
destination. The endpoint comparison uses the address observed by the client,
including the port. A token match alone is not sufficient when a tracked
request exists for another endpoint.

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

An unpaired Block2 response with no conflicting tracked request is different:
an explicitly registered token handler may handle it. The stricter behavior is
for an endpoint mismatch against a tracked request.

## Kubernetes Services and proxies

Using a Kubernetes Service does not inherently cause an endpoint mismatch. With
common UDP Service NAT paths, the client sends to the Service virtual IP and
the return packet is usually reverse-translated so the client sees that same
Service endpoint as the source. The actual behavior depends on the cluster
network implementation and topology.

A mismatch can occur when a proxy, load balancer, service mesh, or custom
routing path sends the response back from a different source address or port
than the endpoint the client contacted. For example, a response may be routed
directly from a backend pod instead of returning through the address presented
to the client. The client cannot infer that two different network endpoints
represent the same logical CoAP server.

If legitimate Block2 responses or Observe notifications are rejected in a
deployment:

1. Check the source address and port actually observed by the client for both
   requests and responses. Do not rely only on the Service or pod addresses
   configured in manifests.
2. Verify that request and response traffic use a symmetric path and that the
   return source is preserved or translated to the contacted endpoint.
3. If the deployment intentionally exposes different source endpoints, use a
   stable endpoint visible to the client or add an explicit trusted endpoint
   mapping/pairing policy at the application or proxy layer.

There is currently no option to disable endpoint validation or treat arbitrary
addresses as equivalent. Disabling it globally would allow a response from a
different peer to match a tracked request or active observation by token alone.

For the general UDP behavior, see the [UDP guide](../udp/udp.md).
