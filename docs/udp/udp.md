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
its response, no write in progress and no observation of the connection
itself. A finished write to the peer counts as a datagram sent. One admission
inspects at most eight connections, so a new peer can be refused although a
connection further on could be evicted; a later admission inspects others. The
order is only approximate: a connection that is busy when it is inspected
moves to the front and is inspected again only later, and an admission stops
at the first connection that has received a datagram within the idle time, so
a busy connection that has become idle may be found only later. A connection
that `NewConn` finds or creates is not evicted until `NewConn` returns, also
while `OnNewConn` runs, and then for the ACK timeout (2 seconds by default),
so that the caller can start an exchange on it; one it created, on which
nothing has been received, can be evicted right after that. Such a connection
keeps its place among the first candidates while it is protected, so a burst
of eight or more `NewConn` calls at the limit can refuse new peers for that
time. An evicted connection is closed like any other, so its OnClose callbacks
run; a Block2 or Q-Block transfer in progress on it is lost, and the peer has
to start it again. `options.WithEvictIdleConnectionsAfter` changes the idle
time; a value of zero or less disables eviction, so a full server refuses new
peers. Eviction never starts for a peer that is refused anyway, for example by
a full fail-closed message ID cache, and not while the closing connections are
at their server-wide limit (`MaxTotal`, see [Closing
connections](#closing-connections)). A connection is not evicted either if its
peer would then reach `MaxPerPeer` closing connections and be refused a new
one; with `MaxPerPeer` 1, only a connection whose peer already has one closing
is spared. A peer evicts a connection of its own (for example one keyed by
another local address) only if that close would not make it reach `MaxPerPeer`
closing connections and so be refused the new one. The message ID cache keeps
a peer's sequence for a while after its connection closes, so with
`EndpointMessageIDFailClosed` (the default is fail-open) and `MaxEntries` close
to the connection limit, a full server refuses most new peers before it can
evict anything: size the cache well above the limit.

An evicted connection takes its duplicate detection (RFC 7252 section 4.5)
with it: the message IDs it has seen and the responses it has cached. A
duplicate that reaches a new connection of the peer is handled again. The
default idle time of 45 seconds, MAX_TRANSMIT_SPAN (RFC 7252 section 4.8.2),
only ensures that the peer has stopped retransmitting a Confirmable request
sent before the connection went idle; it does not cover a duplicate that the
network delays, which may arrive for up to EXCHANGE_LIFETIME (247 seconds).
The same holds whenever a connection closes, for example when the default
inactivity monitor closes it after 16 seconds without a datagram from its
peer, which happens before it can be evicted: eviction matters for servers
with a longer inactivity timeout or a keepalive. A shorter idle time admits
new peers sooner, at the cost of more duplicates handled twice.

The server does not know which connections the application keeps for its own
use. Eviction can close a connection between two messages of:

- an observation registered with a handler of the server (RFC 7641) whose
  notifications are sent less often than the idle time;
- a request answered with a delayed separate response (RFC 7252 section
  5.2.2) that the application sends later than the idle time;
- any other exchange that the application starts on a connection it keeps,
  such as server push.

The OnClose callbacks of the connection run, but the peer is not told: an
observer receives no notifications until it registers again. A server with
such peers should size the limit to the peers it expects or raise the idle
time.

Only a Confirmable or Non-confirmable request with a well-formed header
creates a connection. A datagram from a peer without one that cannot start
anything on it, such as a CoAP ping, an ACK or a Reset, even one carrying a
request code, a response nothing waits for or a message with a malformed
header, creates none and takes no slot. A Confirmable one is answered with a
Reset (RFC 7252 sections 4.2 and 4.3), unless it may have been sent to a
multicast or broadcast address, where messages must be Non-confirmable (RFC
7252 section 8.1); the others are ignored. A listener that receives no control
messages, as on Windows, cannot see the destination address: it sends no such
Reset if it is bound to a group address or has joined a multicast group
through `UDPConn.JoinGroup`, and answers otherwise, also to a broadcast it
cannot tell apart. A Confirmable or Non-confirmable response to a multicast
request of the server that is still in progress is the exception and still
reaches a connection; at the limit, each response to a discovery sent to a
large group may evict an idle connection. With
`options.WithUnmatchedResponseHandler`, any well-formed Confirmable or
Non-confirmable response from a new peer creates a connection and takes a slot,
also one that the handler then does not claim.

A datagram that comes from a multicast address or from a broadcast address of a
local IPv4 network is dropped: no host sends from one (RFC 1122 section
3.2.1.3), and an answer would go to the whole network.

This changes what a datagram from a new peer does: a CoAP ping, for example
one a client sends to keep a NAT binding open, no longer creates a
connection, and `OnNewConn` is not called for it. The ping is still answered
with a Reset.

A Reset that is not Empty is a format error (RFC 7252 section 4.2): UDP and
DTLS connections ignore it, so it does not reach the handler.

Plain UDP does not authenticate source addresses, so spoofed requests can
fill the connection table. A connection from a spoofed address never sends
again, so it is among the first to be closed or evicted, and new peers are
still admitted once it has been idle long enough. An attacker that sends
spoofed requests from new addresses at the limit divided by the lifetime of an
idle connection per second still keeps the server full: with the default
inactivity monitor, which closes a connection after 16 seconds, that is about
4096 / 16 = 256 requests per second; with a longer inactivity timeout or a
keepalive, eviction bounds the lifetime at the idle time, about 4096 / 45 =
91 per second. A shorter idle time raises that rate at the cost of duplicate
detection, as described above. The cost also falls on idle peers: at the
limit, a peer silent for longer than the idle time loses its connection and
is served by a new connection when it sends again. The limit is not per
address: a single host, or one that can spoof addresses, can take every slot
with requests from many addresses or source ports. The
[limit per host](#connection-limit-per-host) bounds what one address can take,
but not what many spoofed addresses can.

An inactivity monitor or keepalive whose callback does not close the
connection keeps it, and its slot, in place until it is evicted.

All peers share the one limit, and a datagram takes a slot only when its address
and port have no connection yet. Whether a server at its limit serves a request
from a new peer therefore depends on the other connections, and others may be able
to tell from it whether some address and port has a connection; the exchanges on
the connection are not affected. This is an accepted
limitation of a shared limit. Size the limit so that the server does not reach it
in normal use.

## Connection limit per host

`options.WithMaxConnectionsPerHost` limits the connections of one remote host in
addition to the limit above, so that one address cannot take every slot of the
server. It is off by default.

```go
server := udp.NewServer(options.WithMaxConnectionsPerHost(16))
```

A host is an IP address, whatever ports it uses. A link-local address is unique
only on its own link, so it is counted per interface: an IPv6 one by its zone, an
IPv4 one by the interface its datagrams arrive on. Where that interface is
unknown, an IPv4 one is counted by the address alone: in `Server.NewConn`
without a `Zone`, and on a listener that receives no control messages, as on
Windows.

While a host is at its limit, its datagrams that would need a new connection are
dropped, and `Server.NewConn` returns `ErrMaxConnectionsPerHostReached` instead
of creating one. The connections it has remain served, as do other hosts. No
idle connection is evicted to make room: the host gets a slot back when one of
its connections starts to close, which may be just after `Conn.Close` returns.
Refusals are reported through the error handler with
`ErrMaxConnectionsPerHostReached`, at most once per minute for all hosts
together.

Before choosing a limit, consider that:

- clients behind one NAT or proxy share an address, and so the limit;
- a client that restarts usually sends from a new port, while its previous
  connection keeps its slot until it closes (with the default inactivity monitor
  after at least 16 seconds without a datagram), so leave room for that;
- a [closing connection](#closing-connections) no longer counts against its
  host, so a host that keeps opening connections from new ports while handlers
  or `OnClose` callbacks are slow can still use up the server-wide limit of
  closing connections;
- the server remembers the message ID sequence of a closed connection for
  `client.ExchangeLifetime`, so such a host can also fill the
  [cache](#server-message-ids) that holds these;
- an IPv6 host can use many addresses of its network, and each has a limit of
  its own;
- plain UDP does not verify source addresses: a sender that forges the address
  of a host can use up the slots of that host, whose new peers are then refused,
  and one that forges many addresses can still fill the server. With DTLS a
  connection counts only after its handshake, which verifies the address.

## Closing connections

A UDP server connection counts as closing from the start of its close until
its active handlers have returned and its `OnClose` callbacks have finished.
Meanwhile it holds a goroutine and its session. A closing connection no longer
counts against `WithMaxConnections`, so
`options.WithClosingConnectionsLimit` bounds that state when handlers or
`OnClose` callbacks are slow and peers keep creating connections, for example
with spoofed source addresses and a malformed first datagram that makes the
server close each new connection at once:

- `MaxTotal` (4096 by default) limits admission server-wide. While `MaxTotal`
  connections are closing, no connection is created for a new peer
  (`ErrClosingConnectionsLimit`) and existing connections are still served. A
  peer with exactly one closing connection and no open one still gets a
  replacement, so that a peer that reconnects while its previous connection
  closes stays reachable, but only while fewer than twice `MaxTotal`
  connections are closing, whatever `MaxPerPeer` is.
- `MaxPerPeer` (2 by default) limits closing connections of one remote
  endpoint: no connection is created for it while that many are closing
  (`ErrPeerClosingConnectionsLimit`). With `MaxPerPeer` 1 a peer gets no
  replacement until its previous connection has finished closing, even below
  `MaxTotal`.

Both limits apply to connections created for incoming datagrams and to
`Server.NewConn`, which returns the errors above. The limits bound admission,
not closing: neither bounds how many connections can be open at once, and the
connections that are already open can still close beyond them, for example
when many of them expire together. Zero selects the default; negative values
make `Serve` fail.

```go
server := udp.NewServer(options.WithClosingConnectionsLimit(
    options.ClosingConnectionsLimitConfig{MaxTotal: 8192, MaxPerPeer: 2},
))
```

The server-wide limit is a trade-off: too low, and such a flood locks out new
legitimate peers until handlers and callbacks return; too high, and it pins
more memory. Refused datagrams are dropped without a reply. For a Confirmable
message this deliberately departs from RFC 7252 Section 4.2, which expects an
ACK or an RST: any reply, an RST or a 5.03 (Service Unavailable) alike, would
send traffic toward possibly spoofed source addresses (RFC 7252 Sections 11.3
and 11.4). Recovery is best effort. A peer retransmits a Confirmable request
with exponential backoff, but only for MAX_TRANSMIT_SPAN (45 seconds with the
default transmission parameters); a Non-confirmable message is never
retransmitted (Section 4.3).

Refused incoming datagrams are reported to the server error handler, per-peer
refusals (`ErrPeerClosingConnectionsLimit`) included, at most once per minute
per limit for the whole server, so a report is a sample, not a count;
refusals while the server shuts down are not reported. A refused
`Server.NewConn` is reported only through the error it returns.

Keep handlers and `OnClose` callbacks short: a handler or callback that never
returns, for example a handler that ignores `cc.Context()`, keeps its
connection closing for good.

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

## Empty, Acknowledgement and Reset messages

RFC 7252 §4.1 defines an Empty message as the 4-byte header alone, with code
0.00. UDP and DTLS connections enforce the rules for these messages:

- An Acknowledgement whose code has a reserved class (1.xx, 6.xx or 7.xx, RFC
  7252 §12.1), a Reset that is not Empty, and an Acknowledgement or Reset with
  code 0.00 that carries a token, options or a payload are silently ignored
  (RFC 7252 §4.2). They complete no pending Confirmable message, reach no
  handler or request monitor, are answered with nothing and are not reported
  to the error callback.
- A Non-confirmable message with code 0.00 is silently ignored: a
  Non-confirmable message must not be Empty (RFC 7252 §4.3).
- A Confirmable message with code 0.00 that is not Empty is not a ping. It is
  a message format error and gets an Empty Reset, like a Confirmable message
  that cannot be decoded.
- A Confirmable or Non-confirmable message whose code has a reserved class
  (1.xx, 6.xx or 7.xx) is neither a request nor a response, so it is a message
  format error (RFC 7252 §4.2, §4.3): a Confirmable one gets an Empty Reset and
  a Non-confirmable one is silently ignored. It never reaches a handler, with
  or without OSCORE.

A handler that answers with `codes.Empty` sends an Empty Acknowledgement to a
Confirmable request. Any token, options or payload it set are dropped. The
Acknowledgement is cached for duplicate detection like any other response.
The same answer to a Non-confirmable request sends nothing.

Compatibility: go-coap v3.9.x and earlier send the request token, options
and payload in that Acknowledgement, and this version ignores it. So when
this side sends a Confirmable message to such a peer and the peer's handler
answers 0.00, this side ignores the Acknowledgement, retransmits the message
and finally times out. The old peer does not cache that Acknowledgement, so
its handler runs again for each retransmission, which matters for handlers
that are not idempotent. Upgrade both sides, or let the handler on the old
side leave the response unset instead of setting `codes.Empty`: the old
version then sends a clean Empty Acknowledgement. go-coap v3.9.1 and earlier
also sent the token in an Acknowledgement with code 0.00 when a handler set
the type of its response to a Confirmable request to Reset without setting a
response code. Empty Acknowledgements that older versions send on their own
carry nothing after the Message ID and are accepted.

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

## Duplicate response cache

Each UDP/DTLS connection keeps the response to every confirmable and
non-confirmable message it received for `client.ExchangeLifetime` (247
seconds) after the message was received, so that a duplicate of the message
is answered with the same response instead of being processed again
(RFC 7252 §4.5). Whether a message is a duplicate is decided when it is
received, so a duplicate that waits behind a slow handler is still not
processed again.

Only a duplicate request is answered with its cached response. A message
that is not a request (a response or an Empty message) but reuses the Message
ID of a request is a duplicate as well and is not processed again, with the
exception for a custom cache described below, but it never gets the cached
response, which would answer a response: a non-confirmable one is ignored, and
a confirmable response gets an Empty Acknowledgement (RFC 7252 §4.5, §5.2.1).
A confirmable Empty message is a ping and gets a Reset.

The time a message was received is taken from its in-flight record. With
in-flight tracking disabled (`options.WithMaxPendingMessages(0)`), there is
no such record, and the response is kept for 247 seconds after it was cached
instead: after a slow handler, a message that reuses the ID after the
exchange lifetime (RFC 7252 §4.4) can then get the cached response of the
earlier message, as before this cache was bounded. Disabling in-flight
tracking also lets a duplicate that arrives while the original is still
being handled be processed again.

The cache holds at most 1024 responses per connection by default. Configure
the limit for UDP and DTLS clients and servers with
`options.WithResponseMessageCacheMaxEntries`:

```go
server := udp.NewServer(options.WithResponseMessageCacheMaxEntries(4096))
```

**A value of zero selects the default limit of 1024; it neither disables the
cache nor removes the limit.** This differs from `WithMaxPendingMessages`,
where zero disables in-flight tracking, and from `WithMaxConnections`, where
zero means no limit. The cache is keyed by the peer's 16-bit message ID, so
without OSCORE a connection never holds more than 65536 responses: a limit of
65536 or more never evicts a response and keeps every response for the whole
exchange lifetime.

OSCORE does not protect the message ID. A request that OSCORE verified, a
response that it verified and any other message are therefore different
messages, never duplicates of each other, when they have the same message ID.
What each of them was answered with is cached separately, all within the one
limit. With OSCORE a connection can thus hold up to 196608 responses, and only
a limit of 196608 or more never evicts. A block of an Outer Block-wise transfer
is verified only as part of the whole message, so it counts as any other
message: it is a duplicate of a plaintext message with its message ID.

A connection may serve several OSCORE senders, each with message IDs of its own.
Requests of two of them with the same message ID are both handled. The cache
holds only the response to the later one. A duplicate of the earlier one gets an
Empty Acknowledgement again if that was its answer, and is ignored otherwise.
A second, different request of the same sender with a message ID that is still
known is refused.

To recognize duplicates, a connection also records each protected request and
each protected confirmable response for the exchange lifetime, in about 150
bytes. The limit of the cache applies to the recorded requests and, separately,
to the recorded responses, also when a custom cache is set. When a record is
evicted, its message ID is remembered as described below for responses, in up to
80 KiB for requests and 80 KiB for responses. A late duplicate is then refused
by OSCORE as a replay, but without an error response, and gets an Empty
Acknowledgement again if that was the answer.

When the cache is full, it evicts the oldest response, the one that expires
first; expired responses are always removed before a live one is evicted. An
evicted response cannot be sent again, but its message ID is remembered for
most of the response's remaining lifetime (see below). While it is
remembered, a late duplicate is not processed again: a confirmable duplicate
whose evicted response was an Empty Acknowledgement gets an Empty
Acknowledgement again, and any other duplicate is ignored, with no reply. A
piggybacked response is not replaced by an Empty Acknowledgement, which would
make the peer wait for a separate response that never comes; a peer that
lost such a response and retransmits gets no answer and times out. Once the
message ID is no longer remembered, a duplicate is processed as a new
message. The cache fills at about 4 requests per second from one peer
(1024 / 247 s) and evicts responses whose duplicates may still arrive at
about 7 requests per second (1024 / 145 s, MAX_TRANSMIT_SPAN plus
MAX_LATENCY); Block1 and Q-Block1 uploads cache one response per block. Raise the limit for peers
with a higher sustained request rate.

The remembered message IDs take up to 72 KiB per connection, allocated when
the first response is evicted and freed once they all have expired. A message
ID is remembered with a granularity of an eighth of the exchange lifetime: it
is forgotten up to about 31 seconds before its response would have expired,
never after, so a message that reuses the ID after the exchange lifetime
(RFC 7252 §4.4) is always processed. A duplicate stays recognised for at
least 216 seconds after its original was received. With the default
transmission parameters, a peer sends its last retransmission at most
MAX_TRANSMIT_SPAN (45 seconds) after the original, and a duplicate delayed
in the network arrives at most MAX_TRANSMIT_SPAN + MAX_LATENCY (145 seconds)
after it.

`client.ExchangeLifetime`, and so all duplicate detection, assumes the default
transmission parameters (RFC 7252 §4.8.2) on both sides. It is not
configurable: a peer that retransmits for longer, with a larger ACK_TIMEOUT,
ACK_RANDOM_FACTOR or MAX_RETRANSMIT, can have a late retransmission
processed again once its message ID is no longer remembered.

The limit counts responses, not bytes. A response is cached as it is sent, so
the worst case is the limit times the largest response the handlers send. A
UDP datagram carries at most about 64 KiB, so with the default limit that is
at most 1024 × 64 KiB = 64 MiB per connection. A larger response cannot be
sent and is not cached; only its message ID is remembered, as for an evicted
response, so a duplicate of its request is ignored. With blockwise transfer, each
response holds at most one block, about 1 KiB plus options, so the default limit takes
about 1 MiB. This per-connection limit does not impose a process-wide memory
budget: multiply it by the connection limit.

A custom cache supplied through the lower-level
`client.WithResponseMessageCache` replaces the default cache. It must bound its
own memory, and a duplicate whose response it no longer holds is processed
again as a new message. Its key is the message ID of the answered message in
decimal, plus 65536 for a request and plus 131072 for a response that OSCORE
verified. A response stored under a key that is in use is to take the place of
the earlier one. To recognise a non-confirmable message that is not a request
but reuses the Message ID of a request, the connection looks up such a custom
cache for every one of them, such as every non-confirmable notification and
Q-Block2 block. When its lookup
fails with `message.ErrTooManyOptions`, as `UnmarshalWithDecoder` does for a
response with more than 1024 options, the connection stays open and the
duplicate is not answered. The default cache repeats such a response.

## Interface selection

UDP server messages to a peer with a routable address, including responses,
resets, cached responses and later notifications, are sent from the address
the peer sent its datagram to, but the operating system's routing table
chooses the outgoing interface. The arrival interface of a datagram is chosen
by its sender, so a datagram cannot pin the traffic for its source address to
that interface. The same applies to requests sent to a multicast or broadcast
address, including 255.255.255.255 and the IPv4 link-local broadcast address
169.254.255.255: the response is unicast to the peer (RFC 7252, Section 8.2).

A peer reachable through more than one interface, for example on overlapping
subnets, is therefore reached through the interface the routing table selects,
not the one its datagrams arrived on. Configure the routes, or the source-based
routing rules, so that they lead to the peer.

A datagram whose source and destination addresses are of different families, such
as an IPv6 packet with an IPv4-mapped source, is dropped. A listener that receives
no control messages, as on Windows, does not know the destination and cannot
check this.

### Source address of later messages

A connection sends its later messages, such as Observe notifications, from one
local address: the destination of the first unicast request it received. A
notification is a response, so it must come from the address its registration
was sent to (RFC 7252, Section 5.3.2; RFC 7641, Section 3.2). A request sent to
a group does not change it. A connection keyed by a wildcard local address, for
example one created by `Server.NewConn` without a local address, takes the
unicast requests of the first local address it gets one for, and then sends
from that address too; a request the peer sends to another local address gets a
connection of its own. Until it takes one, the system chooses the source: a
connection created by `Server.NewConn` without a local address sends its first
request from an address the system picks, and if the peer sends to another
local address before it answers, the connection takes that address instead.
Likewise, a later `Server.NewConn` with a local address that returns this
connection makes it send from that address: a response to a request the
connection sent earlier from the system-picked address then reaches a new
connection. Give `Server.NewConn` a local address from the start when the
source matters.

A connection sends a message with its own interface and source address, unless
the application set a control message for sending in it. It does not leave them
in the message, so the message can be sent on another connection. The control
message of a received message tells how that message came, and is not used when
the message is forwarded.

### Link-local exchanges

An exchange is link-local when the peer, or the local address it sends to, is a
link-local address, which is reachable only on its own link. Its connection is
pinned to the interface its first datagram arrived on, well-formed or not, and
every message of the connection leaves through that interface; a connection to
a link-local local address also sends from it, so its notifications match their
registration. Such a connection is keyed by its interface: an IPv6 link-local
peer by its zone, and an IPv4 link-local peer, or any peer sending to a
link-local address of the server, by the arrival interface, since an IPv4
link-local address is unique only on its own link (RFC 3927, Section 3.2). Peers
with the same address on two links, or a datagram that forges the address of a
peer on another link, get a connection and connection limits of their own. They
share one message ID sequence, which belongs to the address, so a device
reachable on two links never sees a message ID reused (RFC 7252, Section 4.4).
A datagram a routable peer sends to a link-local address never continues on the
peer's other connections, and the connection it gets takes none of the peer's
group datagrams.

For `Server.NewConn`, set the `Zone` of an IPv4 link-local address to the name or
the index of the interface, as for an IPv6 one, whenever the host has more than
one link:

```go
cc, err := server.NewConn(&net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683, Zone: "eth1"})
```

The connection is then pinned to that interface from the start, and datagrams
with the address of the peer that arrive on another one do not reach it. NewConn
returns an error if the host has no such interface. The `Zone` of a
link-local local address is used when that of the peer is not set. The `Zone` of
any other unicast address is ignored.

Without a `Zone`, `Server.NewConn` names no interface. When the peer already has
a connection on an interface for the requested local address, NewConn returns
it, the oldest one if there are several, so that the responses to its requests
reach the connection that sent them. A connection that has not taken a local
address yet counts too, and then takes the requested one. Otherwise the
connection it creates knows no interface: it takes the peer's datagrams until
the first of them pins it, and then only those of that interface.

Pinning the interface keeps these messages on the link but does not choose the
next hop: when a routable peer is not on the link, the system may still send
them through a gateway on that interface, from the link-local address, which
RFC 3927, Section 2.6.2 does not allow. Reach routable peers through a routable
address of the server.

## Unknown critical options

The 4.02 Bad Option diagnostic for a Confirmable UDP/DTLS request is limited so
the reply is no larger than the triggering datagram. The diagnostic option list
may therefore be truncated (marked with `,...`) or omitted.

## Handlers that wait for the peer

The handler of a connection normally gets one message after the other. A
handler that waits for the peer, for example with `Do` or `Ping` on the same
connection, lets the next messages be handled meanwhile, and then goes on
beside their handlers until it returns. At most 256 handlers, plus the size of
the received message queue (`options.WithReceivedMessageQueueSize`), may run
like that at once on one connection. Further requests are not passed to the
handler until one of them returns: they get 5.03 (Service Unavailable), and
`options.WithErrors` gets an error. A message to the handler that is no request
is dropped, and so is a response to a discovery (a confirmable one is rejected
with a Reset). Responses that a request of the application waits for, and
Observe notifications of the application, are still delivered.

A block-wise upload whose last block is refused has to be sent again as a whole.
A refused Observe deregistration does not reach the handler, so the peer has to
repeat it once handlers have returned. Goroutines that a function set with
`options.WithProcessReceivedMessageFunc` starts are not counted: it has to bound
them itself.

## Response bodies

The body that a handler sets with `SetResponse` is read after the handler
returned. When the response is sent in blocks, it is read again for each later
block, so its content must not change: replace a file by renaming a new one over
it instead of rewriting it. A handler that reuses the buffer or closes the file
does so in a callback that it registers with `responsewriter.AfterWrite` before
it returns.

The body of a response or notification sent with `WriteMessage` may be reused or
closed as soon as `WriteMessage` returned. When such a response is sent in
blocks and the rest of it is kept for the client, one copy of the body is kept
too, until the transfer expires, as for a handler that registered such a
callback.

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

## ICMP errors on connected clients

ICMP errors associated with earlier datagrams (port, host or network unreachable
and similar) are not authenticated, so they do not by themselves close UDP or
DTLS client sessions. Those received while reading are reported through the
configured error callback, at most once a second per session with a count
(errors after a report are counted into the next one or into a final report when
the session ends). A peer-unreachable error encountered during a datagram write
is retried once: if the retry succeeds, the first error is not reported; if it
fails, for example because there is no route to the peer, the write is handled
as a lost datagram, like a transient local send error: a confirmable message
stays queued for retransmission and its request fails only after
`MAX_RETRANSMIT`, a non-confirmable request fails at once, and a failed response
write does not close the session. A write whose context ends between the two
attempts returns a `*net/client.RequestNotSentError`. A message size error on a
datagram write, which a connected socket also reports for an ICMP "fragmentation
needed" or "packet too big" left pending by an earlier datagram, is retried once
as well. If the retry fails with a message size error too, a message of up to
1,152 bytes, the size RFC 7252 section 4.6 recommends for an unknown path, is
handled as a lost datagram too. It can still be too large for a path with a
smaller MTU when the application forbids fragmentation on the socket: a
confirmable request then fails after `MAX_RETRANSMIT`. A larger one is taken to
be too large: a request, or the block-wise request that it continues, fails at
once, and a failed response write does not close the session.

A block-wise request fails as any other one, also after its first block: when
the peer does not acknowledge the request with, or for, the next block after its
last retransmission (`client.ErrMessageNotAcknowledged`), or rejects it with a
Reset (`client.ErrMessageReset`), only that request fails, at once, and the
connection stays open. If the client has sent another request for the same
block, as the server repeated its response, the request fails once that one
failed too, or was answered in its acknowledgement with a block that the client
has already. The connection also stays open when the client rejects the
response, e.g. as it is too large, while the last block of the request is not
acknowledged yet. The
registration of an observation fails likewise, unless another notification is
still being fetched, which may complete it, or the response is not verified yet,
as with OSCORE Outer Block-wise: then it waits on. It does not wait for another
request that asks for the first block again, as the client got only the last
one.

A client therefore no longer closes when its peer goes away. `udp.Dial` and
`dtls.Dial` use no inactivity monitor by default, so a client that talks to a
peer that is gone stays open until the application closes it. To detect a dead
peer, configure `options.WithInactivityMonitor` or `options.WithKeepAlive`
with a callback that closes the connection, or close the client when its
requests keep failing.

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
listens. Both the request and the responses are sent without OSCORE protection,
also when the server is configured with `options.WithOSCORE`, so take a response
only as a hint where a device may be, and use a protected request to the device
for anything that has to be authentic or confidential. A response is passed to
`receiverFunc` only if it is admitted before then; the call for a response
admitted just before may still start shortly after. Before they return, they
wait for every `receiverFunc` call they admitted, so `receiverFunc` is never
called after they return. Their return may therefore come later than the
context's deadline: `receiverFunc` must return promptly,
must not wait for the caller and must not take locks the caller holds. They
also stop waiting for the server to start serving when the context ends.

Responses are received like any other datagram: a response from a peer
without a connection is dropped while the server is at its connection limit or
its closing-connection limits, or its host at the limit per host. The discovery then gets fewer responses and
still returns nil; the refusals are reported to the server error handler like
other refused datagrams.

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
callback, which is not set by default, instead of being returned. Without the
callback, a failure is returned only when no interface has sent. With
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

## Requests carried by an Acknowledgement

An Acknowledgement must carry a response or be Empty; one that carries a
request is silently ignored (RFC 7252 §4.2) and does not confirm the
Confirmable message whose message ID it carries. go-coap v3.9.1 and older (and
v2) send the next Block2 request inside the Acknowledgement of a Confirmable
Block2 response or notification, so such a peer cannot receive a multi-block
Confirmable response or notification from this endpoint: the response is
retransmitted until it times out. Current go-coap and libcoap send an Empty
Acknowledgement followed by a separate Confirmable request instead.

To interoperate with such peers, enable `options.WithLegacyACKBlock2Continuation`
on UDP and DTLS clients and servers:

```go
server := udp.NewServer(options.WithLegacyACKBlock2Continuation())
```

An Acknowledgement that carries a request is then processed only if:

- its Block2 option asks for a later block (NUM > 0), it has no Block1 option,
  no payload and no unknown critical option, and
- it acknowledges a Confirmable Block2 block with more blocks to come that this
  endpoint sent and that is still pending: same message ID and same token.

It confirms that block, and the next block is sent as a Confirmable message
with a new message ID, whose Acknowledgement carries the following request.
Any other Acknowledgement that carries a request is still ignored, as is a
duplicate of one that was processed, so an off-path sender that does not know
the message ID and token of a pending block cannot make the endpoint send
anything. An on-path attacker could, as with any unprotected CoAP message;
use DTLS or OSCORE against it.

The option does not help OSCORE peers: their Block2 option is protected inside
the message (RFC 8613 §4.1.3.4), so the Acknowledgement has no outer Block2
option.

With the option off, an ignored Acknowledgement that carries a request with a
Block2 option is reported through the connection's debug log, if one is
configured, with a reference to the option. With the option on, an ignored
Acknowledgement that carries a request is reported there as well. These debug
messages are not rate-limited: a peer can produce one per datagram, so keep
debug logging off where that matters.

## Observe and transfers

Block1 and Block2 belong to one hop (RFC 7959 §2.1). A handler that relays a
request must not copy them to the next one: a GET or DELETE for a later block
(Block2 with NUM > 0) reaches the handler when no stored response can answer it,
so that the handler returns the whole representation again. A representation
shorter than a block is then sent whole, without Block2. A POST, PUT, FETCH,
PATCH or iPATCH for a later block without a stored response gets 4.08 (Request
Entity Incomplete), also when it carries Block1, and does not reach the handler.
A Block1 option that a handler puts in its response is removed, except from a
4.13: block-wise transfer acknowledges the request itself.

Block2 responses without a matching tracked blockwise request are not passed to
token-based or tokenless request handlers. They can be handled only by a
peer-validated Observe registration or `UnmatchedResponseHandler`. Otherwise, a
Confirmable response receives an Empty RST. Set the handler with
`options.WithUnmatchedResponseHandler`, for example on a server that restores
its observations after a restart. Observe peer validation fails
closed: if the observation has no recorded peer endpoint, a notification from
an unpaired Block2 response is not accepted.

A response received in Block2 blocks is assembled only from blocks that agree
on their representation (RFC 7959 §2.4):

- Block 0 defines the representation: its response code and its ETag, or the
  absence of one. A block 0 whose response code or ETag, also in its presence,
  differs from that of the transfer replaces what the transfer held, and the
  transfer takes its response code and options; an identical block 0 does not
  reset the transfer. As for any elective option, an ETag whose length is
  outside 1 to 8 bytes is ignored (RFC 7252 §5.4.3), and of repeated ETags
  only the first counts (RFC 7252 §5.4.5).
- Every later block must carry the response code of block 0 and its ETag, or
  no ETag when block 0 has none.
- When only the value of the ETag of a later block changes, the
  representation changed. For a response to GET the client asks for block 0
  again, without appending that block, at most 3 times per transfer; the
  transfer then takes the options of the new block 0, which may also be a
  shorter representation in one block without an ETag. A response to another
  method, FETCH included, is not asked for again: its continuation carries no
  payload, so it would not repeat the request.
- For the same reason, a block that arrives while less than one block of the
  body is held makes the client ask for block 0 only when the request was a
  GET. For another method, a block 0 that announces more blocks but is not full
  ends the wait of `Do` with `blockwise.ErrRequestEntityIncomplete`, unless
  OSCORE has yet to verify it (Outer Block-wise), and a later
  block, for example a late duplicate of the last one, is acknowledged, dropped
  and reported through the errors callback of the connection. The rest of a
  FETCH notification whose transfer was lost is not fetched again either: the
  notification is dropped and the next one brings the current state.
- Every block must be protected the way block 0 was: a transfer that mixes
  blocks verified by OSCORE with plaintext blocks, or blocks protected under
  different OSCORE security contexts, is rejected with
  `blockwise.ErrMixedProtectionBlock2Transfer` or an error that wraps
  `blockwise.ErrBlock2TransferIdentityMismatch`.
- Any other mismatch rejects the transfer and drops its partial body. `Do` and
  `Get` return `blockwise.ErrBlock2ETagMismatch`, which also covers a changed
  response code, or one of the errors above; all of them wrap
  `blockwise.ErrRequestEntityIncomplete`. They return without waiting for
  their context, and a Confirmable block is answered with a Reset. A rejected
  notification is reported only through the errors callback of the
  connection.
- A message with the OSCORE option (outer block-wise) is checked only for its
  response code and its protection: its ETag is protected inside it (RFC 8613
  §4.1), and OSCORE verifies the reassembled message.

By default, a 2.05 (Content) response whose blocks consistently carry no ETag
is assembled, so peers that do not send the ETag, which RFC 7959 recommends but
does not require, can still be read in blocks. Without an ETag, blocks of
different representations cannot be told apart: if the representation changes
during such a transfer, the assembled body may combine parts of both.
`options.WithBlockwiseRequireBlock2ETag(true)` closes that case by requiring an
ETag in every block of a 2.05 response but the last; such a response from a
peer that sends no ETag is then rejected. Q-Block2 always requires an ETag and
Size2 in every payload (RFC 9177 §4.4; see `qblock.Q2RepresentationIdentity`).

go-coap always sends the ETag: an outgoing 2.05 response sent in more than one
block, unless it carries the OSCORE option, keeps the application's first
ETag if it is valid, and otherwise gets `message.GetETag` of its body, which
hashes the body with SHA-256 each time a transfer starts. It does not tell
apart representations with the same body in different Content-Formats; an
application that serves those, or that can identify a representation more
cheaply, sets the ETag itself. A handler that serves large bodies should set
it, for example from a version number, or from a digest computed once when the
content changes: the body is then not hashed for each transfer. The
ETag must change whenever the content does, as it is what keeps blocks of two
versions apart.

```go
func firmware(w mux.ResponseWriter, _ *mux.Message) {
	_ = w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(image),
		message.Option{ID: message.ETag, Value: imageETag}) // 1 to 8 bytes
}
```

A request for a further block of a response usually does not reach the handler,
nor any middleware of the router: it is answered from the response kept for the
transfer. When none is kept, a GET or DELETE for a further block is handled again
as a new request. The block is cut out of the new response if that is a 2.05
(Content); a response with another code, such as the 2.02 (Deleted) of a DELETE,
starts again at its first block. That is so after the transfer expired, when the
cache of transfers was full, for the further blocks of a notification or of the
first response to a registration with GET, and when a client starts with a later
block. While the cache of transfers is full, a DELETE gets 5.03 (Service
Unavailable) instead and is not handled. A request with any other method for a
further block of a response that is not kept gets 4.08 (Request Entity
Incomplete). An upload in blocks reaches the handler once its last block has
arrived.

A check in middleware, such as one of the Echo option for the freshness of a
request or for the address of the client (RFC 9175 §2.3), therefore does not cover
every request for a further block, and may still get some. A client of such a
server should repeat the Echo option in its requests for further blocks. A server
that has to check every message does so in
`options.WithProcessReceivedMessageFunc`, which runs before block-wise transfer
and can answer with the challenge; clients that do not repeat Echo then cannot
download in blocks. Over UDP and DTLS, a function that answers without calling the
handler it was given must set the type of the answer itself: an Acknowledgement
with the Message ID of a Confirmable request, otherwise Non-confirmable. Without
that, the answer is a Confirmable message that is retransmitted, also to an
address that did not ask for it, while RFC 9175 §2.4 lets a server that verifies
the address send the challenge only in an Acknowledgement or as a Non-confirmable
message. When the No-Response option of a Confirmable request suppresses the
answer, the function must still send an Empty Acknowledgement, which has no token,
or the client retransmits the request:

```go
options.WithProcessReceivedMessageFunc(func(r *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
	if !codes.IsRequestClassCode(r.Code()) || isFresh(r) {
		cc.ProcessReceivedMessageWithHandler(r, handler)
		return
	}
	cc.ProcessReceivedMessageWithHandler(r, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		echo := message.Option{ID: message.Echo, Value: newEcho(r)}
		// On an error, No-Response suppresses the answer, and the message is empty.
		err := w.SetResponse(codes.Unauthorized, message.TextPlain, nil, echo)
		switch {
		case r.Type() == message.Confirmable:
			w.Message().SetType(message.Acknowledgement)
			w.Message().SetMessageID(r.MessageID())
			if err != nil {
				w.Message().SetToken(nil)
			}
		case err == nil:
			w.Message().SetType(message.NonConfirmable)
		}
	})
})
```

With OSCORE Outer Block-wise that function gets the blocks before OSCORE has
verified them, so it sees no Echo option that OSCORE protects.
Where the identity of the client matters, use DTLS, or OSCORE without Outer
Block-wise, which authenticate each of these requests.

With OSCORE, a response with any other code that is sent in more than one block
gets an ETag in the same way. OSCORE protects each block, but not the token that
ties a continuation to its response, so the ETag is what tells the client that a
block belongs to another response (RFC 9175 §3.8). An application whose
clients use the ETag of a 2.01 or 2.04 response in If-Match sets that ETag
itself, as the added one identifies the payload, not the target resource.

`Do` and `DiscoveryRequest` add a Request-Tag to a POST, PUT, FETCH, PATCH or
iPATCH request that has none, also when its body fits in one message, and remove
it from the request when they return. The continuation of a Block2 response
carries no payload, so without the tag the server cannot tell apart requests
that differ only in their payload (RFC 9175 §3.3). An application that sets the
Request-Tag itself uses another value for each request. `WriteMessage` adds the
Request-Tag only to a request that it sends in blocks. The Request-Tag is part
of the cache key, so a proxy that does not know its meaning does not answer one
FETCH from the cached response to another (RFC 9175 §3.3).

A request for the next block of a Block2 response is Confirmable, so it waits
while NSTART requests are outstanding (RFC 7252 §4.7). One such request waits
for each transfer. When repeated blocks cause more of them meanwhile, only the
newest is sent after it. When several notifications of an observation wait at
once, at most 1024 of them on a connection, besides one of each observation, can
have such a request: the rest of a further one is not requested, so the
application does not get it. The requests and registrations of the application
itself are not limited here.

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

A handler may leave the response to a FETCH registration empty and answer later.
Until its first notification, the connection remembers such a registration as
pending: at most 1024 of them, and after each periodic check for expirations at
most 32 that are older than 247 s (EXCHANGE_LIFETIME, RFC 7252 §4.8.2), not
counting those whose first notification is being sent, which are also the last
ones to be forgotten for a new registration. A notification of a forgotten one
is still sent, but its blocks after the first cannot be requested. Its first
notification that is sent makes a pending registration an answered one. Of those
a connection remembers 4096; when notifications make it more, the one used least
recently may be forgotten for the next registration, also a pending one. A
response that No-Response suppresses, without the Observe option, registers
nothing. A handler that will not answer at all calls `ResponseWriter.Discard`, a
handler of a router through `mux.Discarder`.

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
it is left to the other handlers. Neither does a response that refuses a refresh
of the registration, if it is piggybacked on the acknowledgement of the refresh
or protected with OSCORE. Any other response without Observe cannot be told from
the response to the deregistration.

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
