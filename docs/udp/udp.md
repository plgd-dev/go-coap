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

At the limit, the server makes room for a new peer by evicting an idle
connection, one of those that have received a datagram least recently,
provided it has neither received nor sent one for 45 seconds and has no work
in flight: no active handler, no received message waiting for one, no
confirmable message waiting for its acknowledgement, no request waiting for
its response and no observation. An evicted connection is closed like any
other, so its OnClose callbacks run; a Block2 or Q-Block transfer in progress
on it is lost, and the peer has to start it again.
`options.WithEvictIdleConnectionsAfter` changes the idle time; zero disables
eviction, so a full server refuses new peers. Eviction never starts for a peer
that is refused anyway, for example by a full fail-closed message ID cache,
and not while the closing connections are at their limit.

The default idle time is MAX_TRANSMIT_SPAN (RFC 7252 section 4.8.2): a peer
retransmits a Confirmable request for at most that long, so a retransmission
still reaches the connection that detects it as a duplicate (RFC 7252 section
4.5). A shorter idle time admits new peers sooner, but a request retransmitted
after its connection was evicted is handled twice. Note that the default
inactivity monitor closes a connection after 16 seconds without a datagram
from its peer, before it can be evicted; eviction then matters for servers
with a longer inactivity timeout or a keepalive.

Only a Confirmable or Non-confirmable request creates a connection. A datagram
from a peer without one that cannot start anything on it, such as a CoAP ping,
an ACK or a Reset, even one carrying a request code, or a response nothing
waits for, creates none and takes no slot: a Confirmable one
is answered with a Reset, the others are ignored. A response to a multicast
request of the server is the exception and still reaches a connection.
`OnNewConn` is therefore not called for such datagrams.

A Reset that is not Empty is a format error (RFC 7252 section 4.2): UDP and
DTLS connections ignore it, so it does not reach the handler.

Plain UDP does not authenticate source addresses, so spoofed requests can
fill the connection table. With eviction, a connection from a spoofed address,
which never sends again, is among the first to go, so new peers are still
admitted once it has been idle long enough. An attacker that sends spoofed
requests from new addresses at MaxConnections divided by the idle time per
second, about 91 per second with the defaults, still keeps the server full;
a shorter idle time raises that rate at the cost of duplicate detection, as
described above. The cost also falls on idle peers: at the limit, a peer
silent for longer than the idle time loses its connection, including its
duplicate detection, and is served by a new connection when it sends again. A server whose peers
stay silent for long, for example observers waiting for notifications, should
size the limit to the peers it expects or raise the idle time. A peer that
retransmits a confirmable request after its connection was evicted may have the
request handled twice.

An inactivity monitor or keepalive whose callback does not close the
connection keeps it, and its slot, in place until it is evicted.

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

The default handlers reject unclaimed Confirmable responses, including
notifications for unknown tokens, with an empty Reset. Custom handlers can
handle unsolicited responses themselves.

For UDP peer matching behind proxies and Kubernetes Services, see the
[Kubernetes networking guide](../kubernetes/kubernetes.md).

See the [Q-Blockwise](../qblockwise/qblockwise.md) and
[OSCORE](../oscore/oscore.md) guides for configuration and limitations.
