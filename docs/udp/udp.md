# CoAP over UDP

See the [simple server](../../examples/simple/server/main.go),
[client](../../examples/simple/client/main.go) and
[multicast examples](../../examples/mcast/). For secure datagrams, see the
[DTLS guide](../dtls/dtls.md).

## Connection limit

The UDP server holds at most 4096 connections by default.
`options.WithMaxConnections` changes the limit; zero disables it. At the limit,
datagrams from peers without a connection are dropped, `Server.NewConn` returns
`ErrMaxConnectionsReached`, and existing connections remain served. Refusals
are reported through the error handler with `ErrMaxConnectionsReached`, at most
once per minute.

```go
server := udp.NewServer(options.WithMaxConnections(8192))
```

The limit counts connections, one per remote and local address pair, so a peer
that reaches a wildcard listener through several local addresses holds several.
A closed connection frees its slot as soon as its close starts.

Deployments that serve more than 4096 peers at once must raise the limit: from
this version on, a server at the limit drops new peers instead of growing.

Plain UDP does not authenticate source addresses. The limit bounds the memory
that spoofed addresses can take, but they can still occupy every slot: each
slot stays taken until its connection is closed by the inactivity monitor
(16 seconds by default), so about `limit / 16` datagrams per second from
spoofed addresses keep a default server full and new peers out. A server
exposed to such traffic should size the limit to the peers it expects, close
idle connections sooner with `options.WithInactivityMonitor`, and make sure the
inactivity callback of a custom monitor or keepalive closes the connection: a
callback that only logs leaves the connection, and its slot, in place.

## Incoming option limit

go-coap stores at most 1,024 options (`message.MaxDecodedOptions`) when it
decodes an incoming message. Only stored options count: elective options with
an invalid value length (and option number 0) are skipped. Unrecognized option
numbers are stored and count toward the limit. This is a resource limit of
this library, not an RFC 7252 or RFC 8323 maximum, so a message with more
options is valid CoAP but is not accepted. The limit is enforced by
`pool.Message` decoding, which the connections use; the `udp/coder` and
`tcp/coder` packages decode into the buffer you give them and do not enforce
it.

On UDP and DTLS a datagram over the limit is rejected with
`message.ErrTooManyOptions` and handled like any other decode failure: a
confirmable message gets a Reset and a non-confirmable message is dropped. The
connection stays open. The limit also applies to TCP and TLS, which close the
connection.

## Server message IDs

UDP servers retain outgoing message ID sequences per remote endpoint across
connections. `options.WithEndpointMessageIDCache` configures the cache limit
(4096 by default) and overflow mode. With `MaxEntries: 0` and fail-open,
no endpoint sequences are cached; connections use untracked sequences.
Set `Unlimited: true` and `MaxEntries: 0` for an unlimited cache. Unlimited
with a nonzero limit, or a zero limit with fail-closed, is invalid. Omitting
the option preserves the default. Active endpoints and endpoints whose last
connection closed less than `client.ExchangeLifetime` ago cannot be evicted.

When the cache is full and no entry can be evicted, the default fail-open mode
admits new endpoints using untracked random sequences. A warning is sent to
the server error handler at most once per minute while overflow occurs.
No overflow warning is emitted when retention is intentionally disabled with
`MaxEntries: 0` and `Unlimited: false`. Untracked connections to the same
endpoint can use different sequences, and reconnections can reuse MIDs within
the exchange lifetime.

Setting `OverflowMode` to `options.EndpointMessageIDFailClosed` instead rejects
new endpoints: `NewConn` returns an error and incoming datagrams are reported
through the error handler at most once per minute.

```go
cache := options.DefaultEndpointMessageIDCacheConfig()
cache.MaxEntries = 8192
cache.OverflowMode = options.EndpointMessageIDFailClosed
server := udp.NewServer(options.WithEndpointMessageIDCache(cache))
```

For an unlimited cache, use
`options.EndpointMessageIDCacheConfig{Unlimited: true}` instead. An unlimited
cache can grow without bound.

Plain UDP does not authenticate source addresses: spoofed endpoints can fill
the cache, reducing MID protection in fail-open mode or preventing new peers
from connecting in fail-closed mode. An unlimited cache instead allows
unbounded memory growth. Retention does not prevent reuse after 16-bit MID
wraparound, when applications assign their own MIDs, or across server restarts.
The endpoint cache applies to UDP servers, not DTLS servers. A DTLS reconnect
establishes a new DTLS session and CoAP connection, so the prior connection's
duplicate-response cache is not retained; this does not imply MID reuse is
generally harmless.

The server's `GetMID` callback runs under the connection lock and must not
block or re-enter the server. A random offset is added to its value, so it
cannot deterministically select the initial MID.

## Write deadlines and session closure

Server writes use a five-second timeout by default, configurable with
`options.WithServerWriteTimeout`. Nonpositive values disable the timeout. The
timeout includes time waiting for the shared socket. Writes through the same
`UDPConn` are serialized so their deadlines do not interfere.

The library manages socket write deadlines for context cancellation. Do not
change the underlying socket's write deadline or wrap the same socket in
multiple library `UDPConn` instances: those operations bypass coordination and
can interfere with writes. For clients created by `udp.Dial`, do not change the
deadline on the connection returned by `Conn.NetConn()`. For `udp.Client`, do
not independently modify the deadline or wrap the supplied socket again. Use
request contexts to control cancellation instead.

After a cancellable write, any deadline previously set directly on the
underlying socket is cleared rather than restored. When cancellation is
detected before transmission, `UDPConn.WriteWithContext` can return a
`*net/client.RequestNotSentError` wrapping the context error. Use `errors.Is`
to check for `context.Canceled` or `context.DeadlineExceeded` rather than
comparing errors directly.

Closing a UDP session cancels its pending writes and drains them before the
endpoint's retention period starts. Do not close a UDP session while holding a
lock needed by its in-flight writes. Multicast interface discovery runs outside
the socket write gate but inside the session write lock, so it can delay session
closure. Discovery, message marshalling and application callbacks cannot be
interrupted by the network write deadline. Multicast interface error callbacks
run outside the session write lock. The write context may expire during
discovery and is checked before transmission.

## Discovery

`Server.Discover` and `Server.DiscoveryRequest` send a request to a multicast or
unicast address and pass each response to `receiverFunc` until the context
ends or the server stops; the context's deadline sets how long the discovery
listens. A response is passed to `receiverFunc` only if it is admitted before
then; the call for a response admitted just before may still start shortly
after. Before they return, they wait for every `receiverFunc` call they
admitted, so `receiverFunc` is never called after they return. Their return
may therefore come later than the context's deadline: `receiverFunc` must
return promptly,
must not wait for the caller and must not take locks the caller holds. They
also stop waiting for the server to start serving when the context ends.

Once the request has been written, the end of the context ends the discovery
normally and they return `nil`. A server shutdown instead returns an error
that wraps `server.ErrServerClosed`; test for it with `errors.Is` to tell a
shutdown from the end of the context. The error always wraps
`context.Canceled`; if the server's context ended with the deadline of its
parent context, it wraps `context.DeadlineExceeded` as well. If both the
context has ended and the server has shut down by the time the discovery stops
listening, they return `nil`. Before the request has been written, while they
wait for the server to start serving or write the request, the end of the
context or a shutdown is returned as an error. The request counts as written
once the write returns without an error, even if no datagram was sent: for a
multicast address, when no interface is usable for the address (none is up and
multicast capable, or none has an address of the address's family), or when a
failure on an interface is reported to a `net.WithMulticastInterfaceError`
callback, which is not set by default, instead of being returned. With
`net.WithAnyMulticastInterface` a write failure is always returned. A write
that fails once the server has started to stop is reported as a shutdown, even
if it failed for another reason: the error then wraps both the write error and
`server.ErrServerClosed`.

```go
ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
defer cancel()
results := make(chan codes.Code)
go func() {
	for code := range results {
		fmt.Println(code)
	}
}()
// srv is a *server.Server that is serving.
err := srv.Discover(ctx, "224.0.1.187:5683", "/oic/res",
	func(cc *client.Conn, resp *pool.Message) {
		results <- resp.Code() // the reader keeps up, so the send returns
	})
close(results) // no receiverFunc call runs after Discover returns
if errors.Is(err, server.ErrServerClosed) {
	log.Println("the server shut down during the discovery")
} else if err != nil {
	log.Println(err)
}
```

## Protocol diagnostics

Pass `options.WithDebug` to a UDP client or server to receive protocol
diagnostics. The callback takes a `fmt.Printf`-style format string and
arguments; message text is intended for troubleshooting and may change between
releases.

```go
co, err := udp.Dial("localhost:5688",
    options.WithDebug(func(format string, args ...any) {
        log.Printf(format, args...)
    }),
)
```

## Observe and transfers

Block2 responses without a matching tracked blockwise request are not passed to
token-based or tokenless request handlers. They can be handled only by a
peer-validated Observe registration or `UnmatchedResponseHandler`. Otherwise, a
Confirmable response receives an Empty RST. Observe peer validation fails
closed: if the observation has no recorded peer endpoint, a notification from
an unpaired Block2 response is not accepted.

An Observe callback runs for one notification at a time, in the order the
notifications were accepted. It may send requests on the same connection and
wait for their responses. A notification that arrives meanwhile is delivered
after the callback returns; if several arrive, only the newest is delivered,
because it supersedes the others (RFC 7641, Section 3.4). A response that ends
the observation is delivered last. Once the observation is canceled, no
notification or response accepted afterwards is delivered; a callback for a
notification accepted before may still run.

The message passed to the callback must not be used after the callback
returns, unless the callback hijacks it. A notification delivered after
another callback returned is a copy of the received message that carries its
context. The dispatch of that message may have finished or may still be
finishing: a callback that `responsewriter.AfterWrite` registers with that
context runs once a response to the message is written, at once if it already
was, and never if none is written.

A confirmable notification whose callback runs while it is dispatched is
acknowledged once that callback returns, without waiting for the callbacks of
notifications that arrived meanwhile. A confirmable notification that the
observation accepts while a callback runs is acknowledged at once, without
waiting for its own callback, also when a newer notification supersedes it and
it is never delivered. A notification that arrives after `ForgetObservation`
removed the observation is not matched to it. When no other handler matches it
either, the default handler answers a confirmable one with a Reset. A request
started later with the same token receives it like any other response, except a
deregistration (Observe 1): a notification never answers a deregistration, so
it is left to the other handlers.

Registering another observation from a callback needs a confirmable
registration request.

The default handlers reject unclaimed Confirmable responses, including
notifications for unknown tokens, with an empty Reset. Custom handlers can
handle unsolicited responses themselves.

A request without a token cannot register an observation, because its
response could not be told apart from a later notification. `DoObserve`
always requires a token. `Do`, `WriteMessage` and `WriteMulticastMessage`
return `limitparallelrequests.ErrTokenlessObserve` for a tokenless request of
any method that carries an Observe option other than a single deregistration
(`Observe: 1`). Set a token, or use `Observe`, which generates one. Over TCP,
`Do`, `DoObserve` and `WriteMessage` follow the same rule.

Over OSCORE, an unprotected error response received while an observation is
active is not delivered to the callback and does not end the observation; see
the [OSCORE guide](../oscore/oscore.md).

For UDP peer matching behind proxies and Kubernetes Services, see the
[Kubernetes networking guide](../kubernetes/kubernetes.md).

See the [Q-Blockwise](../qblockwise/qblockwise.md) and
[OSCORE](../oscore/oscore.md) guides for configuration and limitations.
