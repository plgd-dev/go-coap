# CoAP over TCP and TLS

See the [simple server](../../examples/simple/server/main.go) and
[client](../../examples/simple/client/main.go) examples.

## Protocol diagnostics

TCP and TLS clients and servers accept `options.WithDebug` for API consistency,
but currently ignore it and do not emit protocol diagnostics.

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

On TCP and TLS a message over the limit is rejected with
`message.ErrTooManyOptions` and handled like any other decode failure: the
connection is closed. The limit also applies to UDP and DTLS; see the
[UDP guide](../udp/udp.md#incoming-option-limit).

## Unknown critical options

The 4.02 Bad Option diagnostic for a request is limited so the reply is no
larger than the triggering message. The diagnostic option list may therefore
be truncated (marked with `,...`) or omitted.

## First message of a client

The first message on a connection must be a CSM (RFC 8323 section 5.3). A server
checks this on TCP and TLS. When the first message of a client is another one,
also an Empty message or a Ping, the server sends an Abort, closes the connection
and reports an error. This keeps a client of another protocol, whose bytes may
form valid CoAP messages, from reaching the handlers. A TLS certificate does not
tell which protocol a client meant to speak.

Clients of this library send a CSM unless they are created with
`options.WithDisableTCPSignalMessageCSM`. To serve such clients, use
`options.WithDisablePeerTCPSignalMessageCSMs` on the server. It turns the check
off and ignores the CSM of every client, so the server does not learn which
clients support block-wise transfer.

## Server handshake limits

TCP-TLS servers allow at most 1,024 concurrent handshakes by default, with a
30-second handshake timeout. At the limit, the oldest pending handshake is
canceled and its connection starts closing. A new handshake is admitted when
any pending handshake releases a slot; the evicted handshake remains counted
until its cleanup finishes.

A handshake that verifies the certificate of a client ends only after that, also
when it is canceled. When no slot is released for 10 ms, the next oldest
handshake is canceled too, and so on, each time after twice the wait. This does
not help while most slots verify certificates: where unknown hosts can reach a
server that requires client certificates, limit the connections per address in
front of it, for example in a firewall.

`options.WithMaxPendingHandshakes` and `options.WithHandshakeTimeout` configure
these settings; a zero limit removes the bound and a nonpositive timeout
disables the timeout. Unlimited handshakes can exhaust server resources.
Evicted handshakes and failures other than cancellation or closed-connection
errors are reported through the configured error callback with
`handshake failed`. A failed handshake counts for the limit until the callback
returns, as its error may be long, so a callback that
blocks, even for one handshake, can delay new ones at the limit.

TCP-TLS completes the handshake before creating the CoAP session and calling
`OnNewConn`. Plain TCP is unaffected. A sustained flood can still prevent slow
handshakes from completing; large fleets may need a higher limit for
simultaneous reconnects.

## Server connection limit

TCP and TCP-TLS servers serve at most 4,096 connections at once by default.
`options.WithMaxConnections` changes the limit; zero disables it. Existing
connections remain served at the limit.

While the server is full, it stops accepting connections. New connections wait
in the kernel's listen backlog, which bounds them, and are accepted once a
connection closes and frees a slot; the server reads nothing from them and
starts no TLS handshake until then. Connections beyond the backlog are refused
by the kernel. A client that needs to fail fast must bound its dial or first
request with a timeout.

With TLS, a connection takes a slot only once its handshake has completed, so
pending handshakes, which `options.WithMaxPendingHandshakes` bounds, cannot use
up the slots. Several connections may start their handshakes while a slot is
free; one that completes its handshake after the slots have been taken is
closed then.

That the server is full is reported through the error callback with
`ErrMaxConnectionsReached`, at most once per minute.

Deployments that serve more than 4,096 clients at once must raise the limit.
A connection keeps its slot until it closes, so an inactivity monitor or
keepalive whose callback does not close the connection keeps it counted.

## Bodies sent in one piece

A body is sent in blocks only when the CSM of the peer announced
Block-Wise-Transfer (RFC 8323, Section 5.3.2). Otherwise it is sent in one message,
whatever its size, and the connection holds that message in memory until it is
written. go-coap itself does not announce Block-Wise-Transfer, so this is also
how two go-coap peers exchange bodies over 64 KiB.

A server that has large resources and does not know its clients can limit such
bodies. The limit is off by default.

```go
server := tcp.NewServer(options.WithMaxUnsplitBodySize(1 << 20))
```

A response of a handler over the limit is replaced with 5.00 (Internal Server
Error) and reported through the error callback. `Do` and `WriteMessage` return an
error that wraps `blockwise.ErrRequestEntityTooLarge`, and send nothing. Messages
sent in blocks are not limited, also when the peer asks for blocks with Block2
without having announced them. A function set with
`options.WithProcessReceivedMessageFunc` may answer without the handler it was
given: nothing splits its response, so the limit applies to it also when the peer
announced blocks, unless the body fits in one block.

## Handlers that wait for the peer

The handler of a connection normally gets one message after the other. A
handler that waits for the peer, for example with `Do` or `Ping` on the same
connection, lets the next messages be handled meanwhile, and then goes on
beside their handlers until it returns. At most 256 handlers, plus the size of
the received message queue (`options.WithReceivedMessageQueueSize`), may run
like that at once on one connection. Further requests are not passed to the
handler until one of them returns: they get 5.03 (Service Unavailable), and
`options.WithErrors` gets an error. A message to the handler that is no request
is dropped. Responses that a request of the application waits for, and
Observe notifications of the application, are still delivered.

A block-wise upload whose last block is refused has to be sent again as a whole.
A refused Observe deregistration does not reach the handler, so the peer has to
repeat it once handlers have returned. Goroutines that a function set with
`options.WithProcessReceivedMessageFunc` starts are not counted: it has to bound
them itself.

## Server connection limit per host

`options.WithMaxConnectionsPerHost` limits the connections of one remote host, an
IP address, in addition to the limit above, so that one address cannot take
every slot of the server. It is off by default.

```go
server := tcp.NewServer(options.WithMaxConnectionsPerHost(16))
```

While a host is at its limit, the server closes its new connections as soon as it
has accepted them, with TLS before their handshake, and goes on serving other
hosts. Unlike at the server-wide limit, a refused client does not wait for a
slot: its connection is closed and it has to connect again later. Only while the
server is full too, and so accepts nothing, does it wait in the backlog like any
other, to be closed once the server accepts again. With TLS, a connection takes
a slot of its host only once its handshake has completed; one that completes its
handshake after the slots of its host have been taken is closed then. Pending
handshakes are limited for the whole server only, not per host. Refusals are
reported through the error callback with `ErrMaxConnectionsPerHostReached`, at
most once per minute for all hosts together.

Clients behind one NAT or proxy share an address, and so the limit. A connection
keeps its slot until it has closed and its running handlers, its `OnClose`
callbacks and the report of its error have returned. A client that reconnects
before that needs a second slot, so leave room for it. An IPv6 host can use many
addresses of its network, and each has a limit of its own. With
`options.WithHostIPv6PrefixLength(64)`, all addresses of a /64 network share one
limit. This does not apply to link-local addresses.

## Response bodies

The body that a handler sets with `SetResponse` is read after the handler
returned. When the response is sent in blocks, it is read again for each later
block, so its content must not change: replace a file by renaming a new one over
it instead of rewriting it. `responsewriter.AfterWrite` registers nothing over
TCP, so answer with `WriteMessage` from a buffer that is reused.

The body of a response or notification sent with `WriteMessage` may be reused or
closed as soon as `WriteMessage` returned. When such a response is sent in
blocks and the rest of it is kept for the client, one copy of the body is kept
too, until the transfer expires.

## Write deadlines

Server writes use a five-second timeout by default, configurable with
`options.WithServerWriteTimeout`. Nonpositive values disable the timeout. The
timeout includes waiting for the connection's write gate.

The library manages connection write deadlines for context cancellation. Do not
change the underlying connection's write deadline or wrap the same stream
connection in multiple library `Conn` instances: those operations bypass
coordination and can interfere with writes. Use request contexts to control
cancellation instead.

After a cancellable write, any deadline previously set directly on the
underlying connection is cleared rather than restored. When cancellation is
detected before transmission, `Conn.WriteWithContext` can return a
`*net/client.RequestNotSentError` wrapping the context error. Use `errors.Is`
to check for `context.Canceled` or `context.DeadlineExceeded` rather than
comparing errors directly.

## Observe

A request without a token cannot register an observation, because its
response could not be told apart from a later notification. `DoObserve`
always requires a token. `Do` and `WriteMessage` return
`limitparallelrequests.ErrTokenlessObserve` for a tokenless request of any
method that carries an Observe option other than a single deregistration
(`Observe: 1`). Set a token, or use `Observe`, which generates one.

Over OSCORE, an unprotected error response received while an observation is
active is not delivered to the callback and does not end the observation; see
the [OSCORE guide](../oscore/oscore.md).

## Observe callbacks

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
context. TCP does not attach post-write callbacks to a notification's
context, so `responsewriter.AfterWrite` returns false for it and registers
nothing.

Registering another observation from a callback is not supported yet: the
callback waits until the request context ends or the connection closes.
