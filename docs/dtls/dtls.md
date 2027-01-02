# CoAP over DTLS

## pion/dtls v4 (recommended)

go-coap supports [pion/dtls/v4](https://github.com/pion/dtls), which is
options-only: there is no `dtls.Config`. Compose a configuration with
`net.NewDTLSv4ServerOptions(...)` / `dtls.NewDTLSv4ClientOptions(...)`; the
same generic functions (`ListenAndServeDTLS`, `ListenAndServeDTLSWithOptions`,
`NewDTLSListener`, `Dial`) accept them. `dtls.ClientV4` creates a client over a
`*piondtls.Conn` of pion/dtls/v4 that the application dialled itself.

```go
import (
    coap     "github.com/plgd-dev/go-coap/v3"
    coapnet  "github.com/plgd-dev/go-coap/v3/net"
    coapdtls "github.com/plgd-dev/go-coap/v3/dtls"
    piondtls "github.com/pion/dtls/v4"
    "github.com/pion/dtls/v4/pkg/crypto/ciphersuite"
)

// Server
serverOpts := coapnet.NewDTLSv4ServerOptions(
    piondtls.WithPSK(nil, func(identities [][]byte) (*piondtls.PSK, error) {
        return &piondtls.PSK{Identity: identities[0], Key: []byte{0xAB, 0xC1, 0x23}}, nil
    }),
    piondtls.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
)
log.Fatal(coap.ListenAndServeDTLS("udp", ":5688", serverOpts, r))

// Client
clientOpts := coapdtls.NewDTLSv4ClientOptions(
    piondtls.WithPSK(func() ([]piondtls.PSK, error) {
        return []piondtls.PSK{{Identity: []byte("client"), Key: []byte{0xAB, 0xC1, 0x23}}}, nil
    }, nil),
    piondtls.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
)
co, err := coapdtls.Dial("localhost:5688", clientOpts)
```

Invalid pion/dtls options are reported by `NewDTLSListener` and `Dial`.

### Server certificate verification

`Dial` verifies the server certificate against the host of the dialled address
(or `localhost` for an empty host), or against the name set with
`DTLSv4ClientOptions.WithServerName`. `Dial` applies the server name after the
pion options, so a `piondtls.WithServerName` among them has no effect. `DTLSv4ClientOptions.WithoutHostnameVerification`
disables the hostname check and SNI, while the certificate chain is still
verified against the configured roots. It drops SNI even when a name is set
with `WithServerName`: for a gateway that selects its certificate or tenant by
SNI, keep `WithServerName` without `WithoutHostnameVerification` and use
`piondtls.WithInsecureSkipVerify(true)` with an own
`piondtls.WithVerifyPeerCertificate` or `piondtls.WithVerifyConnection` check
instead. Devices whose certificates have no
subject alternative name, as OCF devices (iotivity-lite) use, are reached
either with `WithoutHostnameVerification`, or with
`piondtls.WithInsecureSkipVerify(true)` together with an own
`piondtls.WithVerifyPeerCertificate` or `piondtls.WithVerifyConnection` check;
PSK cipher suites, and anonymous ones added with
`piondtls.WithCustomCipherSuites`, need no certificate at all.

### Connection IDs

`piondtls.WithConnectionID(generator, policy)` enables connection IDs
(RFC 9146 for DTLS 1.2, as pion/dtls v3 had them, and RFC 9147 for DTLS 1.3).
The required policy argument decides whether an authenticated record from a
new address moves the session there: `piondtls.CIDPathMigrationReject`, its
zero value, keeps the current address, `piondtls.CIDPathMigrationRRC` accepts the
new address after a return routability check
([RFC 9853](https://datatracker.ietf.org/doc/html/rfc9853)), and
`piondtls.CIDPathMigrationUnsafe` accepts it at once, for transports that
validate paths themselves. A DTLS 1.3 client moves to another local socket with
`Conn.AddPath`, `Path.Probe` and `Path.Switch`; see the
[CID example](../../examples/dtls/cid/).

### Differences from pion/dtls v3

* PSK callbacks differ: a client supplies its PSKs with their identities, and
  the server selects one by the identities the client offers; there is no
  identity hint.
* pion/dtls v4 negotiates DTLS 1.3 when both peers support it;
  `piondtls.WithMinVersion` / `piondtls.WithMaxVersion` pin a version. The
  OCF PSK and ECDHE cipher suites of DTLS 1.2 remain available. Cipher suites
  limited with `piondtls.WithCipherSuites` to DTLS 1.2 suites only, such as
  `TLS_PSK_WITH_AES_128_CCM_8` above, make the peers negotiate DTLS 1.2, also
  with a pion/dtls v3 peer or an OCF device (iotivity-lite). The default
  minimum version stays DTLS 1.2, which OCF devices need;
  `piondtls.WithMinVersion(protocol.Version1_3)` requires DTLS 1.3.
* A connection rejected by `piondtls.WithOnConnectionAttempt` is skipped by
  the listener instead of being reported as an accept error.
* An empty `piondtls.WithServerName("")` among the client's pion options no
  longer turns the hostname check off, as it does with the deprecated v3
  `NewDTLSClientOptions`: `Dial` applies the server name after the pion
  options. Use `WithoutHostnameVerification` to turn the check off.

See the [DTLS examples](../../examples/dtls/), and the options-based
[server](../../examples/options/server/) and
[client](../../examples/options/client/).

## pion/dtls v3 (deprecated)

> **Deprecation notice:** the pion/dtls v3 API of go-coap is deprecated and
> will be removed in a future major version: `*dtls.Config` of pion/dtls v3
> (itself deprecated there), `net.DTLSServerOptions` /
> `net.NewDTLSServerOptions`, `dtls.DTLSClientOptions` /
> `dtls.NewDTLSClientOptions` and `dtls.Client`. Migrate to the pion/dtls v4
> API above.

The deprecated configurations are still accepted by the same generic
functions:

```go
import piondtls "github.com/pion/dtls/v3"

serverOpts := coapnet.NewDTLSServerOptions(
    piondtls.WithPSK(func(hint []byte) ([]byte, error) {
        return []byte{0xAB, 0xC1, 0x23}, nil
    }),
    piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
)
clientOpts := coapdtls.NewDTLSClientOptions(
    piondtls.WithPSK(func(hint []byte) ([]byte, error) {
        return []byte{0xAB, 0xC1, 0x23}, nil
    }),
    piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
)
```

`DTLSClientOptions.WithVerifyPeerCertificate(fn)` and
`DTLSClientOptions.WithVerifyConnection(fn)` have no method of the same name
on `DTLSv4ClientOptions`. Pass the callback as a pion option and disable the
hostname check instead:
`NewDTLSv4ClientOptions(..., piondtlsv4.WithVerifyPeerCertificate(fn)).WithoutHostnameVerification()`,
and the same with `piondtlsv4.WithVerifyConnection`. The chain is still
verified against the configured roots with pion's default extended key usage
(server authentication); a device certificate without it needs
`piondtlsv4.WithInsecureSkipVerify(true)` with a callback that verifies the
chain and the identity.

## Server accept errors

When the listener of a DTLS server fails, for example because its UDP socket
failed, the server reports the error and waits before the next accept: 5 ms,
doubling up to 1 s, reset by a successful accept. pion/dtls serves all peers
over that one socket, and once it fails, its read loop ends for good: retrying
does not recover it, so the server must be restarted with a new listener.
A datagram larger than the read buffer is not such a failure: it is dropped or
truncated, depending on the system, and the listener goes on.
An error that matches `coapnet.ErrListenerIsClosed` means that the listener is
closed and ends `Serve`, unless it is a `coapnet.DTLSAcceptError` or a
`coapnet.DTLSConnectionAttemptError`.

An error that one connection attempt caused, such as an attempt refused by the
`OnConnectionAttempt` callback of pion/dtls v3, is a
`coapnet.DTLSConnectionAttemptError`: whatever error it wraps, the server
retries without a wait, and reports such refusals at most 10 times in a fixed
window of a second (so up to 20 within a second that spans two windows), with
the number not reported. The error callback runs in the accept loop, so a slow
callback delays accepting the connections of all peers. The listeners of
`coapnet.NewDTLSListener` mark these errors themselves. They tell a failure of
the socket apart as a `*net.OpError` of a read from the listener's address, so
an `OnConnectionAttempt` callback should wrap such an error before it returns
it, or the refusal is taken for a failure of the listener.

A custom `server.Listener` of the `dtls/server` package, for example one that
wraps pion/dtls v3 directly, must mark them too, also an `io.EOF` of one peer,
since `coapnet.ErrListenerIsClosed` is `io.EOF`:

```go
conn, err := pionListener.Accept()
// refusedByOnePeer is the listener's own test, e.g. for the error its
// OnConnectionAttempt callback returns.
if err != nil && refusedByOnePeer(err) {
    return nil, &coapnet.DTLSConnectionAttemptError{Err: err}
}
```

Earlier versions stopped on an error that matched
`coapnet.ErrListenerIsClosed`, unless it was a `coapnet.DTLSAcceptError`, and
retried every other accept error at once. An unmarked refusal is now taken for
a failure of the listener: the next accept waits, and peers that keep being
refused stretch the wait to 1 s between the accepts of all peers of the
listener. An unmarked refusal that matches `coapnet.ErrListenerIsClosed`, such
as one that wraps `io.EOF`, still ends `Serve`.

## Datagrams sent to a group

CoAP over DTLS is unicast only (RFC 7252, section 9.1). The listener made with
`coapnet.NewDTLSListener` therefore drops datagrams that were sent to a
multicast address or to a broadcast address of a local IPv4 network. Otherwise,
every server of the network would answer one such datagram, and would begin a
handshake for it. Where the system does not tell the destination of a datagram,
e.g. on Windows, nothing is dropped. Datagrams that come from such an address are
dropped as well, on every system: no host sends from one, and an answer would go
to the whole network. A listener made with pion/dtls directly drops neither.

## Datagrams waiting for a connection

All peers of a server share one UDP socket. The listener takes the datagrams
from it and queues them for the connection of their peer. The queue is bounded,
so a peer that sends faster than its datagrams are handled does not take more
and more memory; further datagrams of that peer are lost, as when the buffer of a
socket is full. With pion/dtls v3, a queue holds up to 1 MiB. With pion/dtls v4,
it holds up to 64 datagrams. A connection keeps the memory of the whole queue
until it closes, for each place that of the largest datagram it held. pion has a
single setting for that,
`PacketBufferRingbufferSize` of `github.com/pion/dtls/v4/pkg/net`, which applies
to all pion/dtls v4 listeners of the process: go-coap sets it when its packages
are initialized, unless it is set already. To use another value, set it in
`main` before the first listener is created; zero removes the bound. A listener
that another package creates with pion/dtls v4 while it is initialized may not
have the bound. The setting covers only the UDP listener that pion/dtls v4
creates itself: a listener made with its `NewListener` from another packet
listener has the limits of that one. A listener made with pion/dtls v3
directly, not with `coapnet.NewDTLSListener`, has no such bound.

## Server handshake limits

DTLS servers allow at most 1,024 concurrent handshakes by default, with a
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
blocks, even for one handshake, can delay new ones at the limit. A sustained
flood can still prevent slow handshakes from completing; large fleets may need a
higher limit for simultaneous reconnects.

All peers share the one limit, and a datagram starts a handshake only when its
address and port have no connection yet. Whether a server at its limit cancels a
pending handshake therefore depends on the other connections, and others may be
able to tell from it whether some address and port has a connection; the
connections themselves and what they carry are not affected. This is an accepted limitation of a shared
limit. Size the limit so that the server does not reach it in normal use.

## Server connection limit

DTLS servers serve at most 4,096 connections at once by default.
`options.WithMaxConnections` changes the limit; zero disables it. Existing
connections remain served at the limit.

While the server is full, it stops accepting connections and starts no
handshake. Datagrams from new peers wait in the listener's accept queue, which
pion/dtls bounds to 128 peers and beyond which it drops them; clients
retransmit their handshake and are accepted once a connection closes and frees
a slot. A client that needs to fail fast must bound its handshake or first
request with a timeout.

A connection takes a slot only once its handshake has completed, so pending
handshakes, which `options.WithMaxPendingHandshakes` bounds, cannot use up the
slots. Several connections may start their handshakes while a slot is free;
one that completes its handshake after the slots have been taken is closed
then.

That the server is full is reported through the error callback with
`ErrMaxConnectionsReached`, at most once per minute.

Deployments that serve more than 4,096 clients at once must raise the limit.
A connection keeps its slot until it closes, so an inactivity monitor or
keepalive whose callback does not close the connection keeps it counted.

## Server connection limit per host

`options.WithMaxConnectionsPerHost` limits the connections of one remote host, an
IP address, in addition to the limit above, so that one address cannot take
every slot of the server. It is off by default.

While a host is at its limit, the server closes its new connections before their
handshake and goes on serving other hosts. The client gets no answer. It
retransmits its handshake and is served by the first retransmission that finds a
free slot; if none does, its handshake times out and it has to connect again.
A connection takes a slot of its host only once its handshake has completed,
which verifies the address, so forged addresses take no slots; one that completes
its handshake after the slots of its host have been taken is closed then.
Pending handshakes are limited for the whole server only, not per host. A
connection whose peer moves to another address (see [Peer address
changes](#peer-address-changes)) stays counted for the host that made its
handshake. Refusals are reported through the error callback with
`ErrMaxConnectionsPerHostReached`, at most once per minute for all hosts
together.

Clients behind one NAT or proxy share an address, and so the limit. A connection
keeps its slot until it has closed and its running handlers, its `OnClose`
callbacks and the report of its error have returned; one whose client has
disappeared is closed by the inactivity monitor, by default after at least 16
seconds. A client that reconnects before that needs a second slot, so leave room
for it. An IPv6 host can use many addresses of its network, and each has a limit
of its own.

## Incoming option limit

DTLS uses the same incoming option limit as UDP: at most 1,024 stored options
per message. A confirmable message over the limit gets a Reset and a
non-confirmable one is dropped. See the
[UDP guide](../udp/udp.md#incoming-option-limit).

## Empty, Acknowledgement and Reset messages

DTLS follows the same RFC 7252 rules as UDP. It silently ignores invalid
Acknowledgements and Resets and Non-confirmable messages with code 0.00. A
Confirmable message with code 0.00 that is not Empty gets an Empty Reset.
When a handler answers 0.00, a Confirmable request gets an Empty
Acknowledgement without a token, and a Non-confirmable request gets nothing.
That changes how older go-coap peers interoperate. See the
[UDP guide](../udp/udp.md#empty-acknowledgement-and-reset-messages).

## Write deadlines

Server writes use a five-second timeout by default, configurable with
`options.WithServerWriteTimeout`. Nonpositive values disable the timeout. The
timeout includes waiting for the connection's write gate.

Writes are synchronous. Cancellation and timeout interrupt a write through the
connection write deadline. Pion's per-session deadline cannot interrupt a write
already in flight on the shared UDP socket, so the call remains blocked until
that write returns. A write on the shared UDP socket may block indefinitely;
the DTLS server write timeout does not bound its duration. A write that
completes successfully despite an expired context returns no error.

For server connections, a write timeout after the underlying write starts makes
the connection unusable, even if the write reports zero bytes. The end of the
request context, by cancellation or by its deadline, ends only that write and
keeps the connection: a DTLS record is one datagram, so later records do not
depend on it.
Other transport errors do not themselves close the connection, regardless of
the reported byte count. Pion v3.1.15 may report the payload length when a
datagram failed, so that count is not used to infer partial transmission. The
application must treat the message delivery outcome as unknown when a write
returns a transport error. Errors from the asynchronous close are reported
through the configured
`options.WithErrors` callback.

For DTLS clients, a write timeout or cancellation does not itself close the
connection. Pion-classified temporary errors, definite datagram-size errors,
transient local send errors and peer-unreachable (ICMP/ICMPv6) errors also
leave it usable, even when the retry of a peer-unreachable write fails: they do
not indicate that the DTLS association became invalid, and the datagram was
not sent. Other errors after the
underlying write starts make the client connection unusable because Pion treats
unclassified write failures as potentially fatal to its DTLS state. The server
keeps ordinary transport errors open because its shared-socket send path does
not use Pion's reported byte count to infer partial datagram transmission.
Later client writes wait for the write gate and can be canceled by their own
contexts. Any failed handshake closes the DTLS client connection; it cannot be
reused for a handshake retry.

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

ICMP errors associated with earlier datagrams (port, host or network unreachable
and similar) are not authenticated, so they do not by themselves close DTLS
client sessions. Those received while reading are reported through the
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
once, and a failed response write does not close the session. A message larger
than one DTLS record (16 KiB), which pion/dtls v4 refuses to write, is handled
the same way.

For clients that `dtls.Dial` creates with pion/dtls/v4, each datagram is sent
once more after a peer-unreachable or message size error of the socket, also one
that pion sends on its own, as for a DTLS 1.3 key update. When that fails too
for a datagram of pion's own, for example while many ICMP errors arrive, pion
ends a DTLS 1.3 association.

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

DTLS sessions also report and discard DTLS records larger than the read
buffer (`MTU`) and CoAP messages that exceed the configured `MaxMessageSize`;
these conditions do not close the session.

pion/dtls reads a datagram into a buffer of its own, 8192 bytes by default, and
drops a larger one without a report. With pion/dtls v4, `dtls.Dial` enlarges
that buffer when `options.WithMTU` needs it, unless the pion options set
`piondtls.WithReceiveBufferSize`. A listener does not know the `MTU` of its
server: for one above 5876 bytes, pass
`piondtls.WithReceiveBufferSize(MTU + 2316)`, or 65535 if that is less, to
`net.NewDTLSv4ServerOptions`,
or to the options of a connection given to `dtls.ClientV4`. The buffer of
pion/dtls v3 cannot be enlarged.

## Protocol diagnostics

DTLS servers and clients emit protocol diagnostics when configured with
`options.WithDebug`. Its callback receives a `fmt.Printf`-style format string
and arguments; message text is intended for troubleshooting and may change
between releases. Blockwise diagnostics are emitted only when blockwise
transfer is enabled.

## Observe and transfers

The default handlers reject unclaimed Confirmable responses, including
notifications for unknown tokens, with an empty Reset. Set
`options.WithUnmatchedResponseHandler` to claim them instead.

The UDP server's endpoint message ID cache does not apply to DTLS. A reconnect
establishes a new DTLS session and CoAP connection, so the prior connection's
duplicate-response cache is not retained; this does not imply MID reuse is
generally harmless.

Completed responses retained for duplicate requests are bounded to 1024 entries
per DTLS connection by default. Use
`options.WithResponseMessageCacheMaxEntries` to configure the limit; zero
selects the default limit. A duplicate whose response was evicted is not
processed again while its message ID is remembered. See the
[UDP guide](../udp/udp.md#duplicate-response-cache) for details.

An Acknowledgement that carries a request is ignored, as over UDP. Enable
`options.WithLegacyACKBlock2Continuation` on DTLS clients and servers for peers,
such as go-coap v3.9.1 and older, that send the next Block2 request inside the
Acknowledgement of a Confirmable Block2 block; only an Acknowledgement that
matches such a pending block by message ID and token is processed. It does not
help OSCORE peers, whose Block2 option is protected. See the
[UDP guide](../udp/udp.md#requests-carried-by-an-acknowledgement).

See the [Q-Blockwise](../qblockwise/qblockwise.md) and
[OSCORE](../oscore/oscore.md) guides for configuration and limitations.

## Peer address changes

Block-wise transfers and Observe registrations match replies to the DTLS
connection they were sent on, not to the peer's address. A reply on the same
connection matches even when the DTLS layer has moved the peer to a new
address, as a DTLS Connection ID peer address update does (RFC 9146, Section
6). `RemoteAddr` returns the current address. A reply on another connection
does not match, whatever its token; this was already so, as each connection
keeps its own exchanges.

go-coap neither accepts nor validates a new address itself: the DTLS library
decides. Connection IDs are off by default, and both ends must negotiate the
extension: the server needs a generator that returns Connection IDs, and the
client at least `OnlySendCIDGenerator()`, which sends the server's Connection
ID without asking for one of its own. This lets the server follow the client to
a new address; for the client to follow the server, the client needs a
generator that returns Connection IDs, and the server may use the send-only one.

**Security.** RFC 9146, Section 6 requires a strategy that confirms the new
address can receive DTLS records before the peer is moved. pion/dtls v3 has
none: it moves the peer to the source address of the newest authenticated
record with a Connection ID, and the connection then sends to that address. An
on-path attacker that rewrites source addresses can thereby redirect the
traffic of a connection, or reflect it at a third party. Prefer pion/dtls v4
(`net.NewDTLSv4ServerOptions`, `dtls.NewDTLSv4ClientOptions`) with
`piondtlsv4.WithConnectionID(generator, piondtlsv4.CIDPathMigrationRRC)`, which
validates the new path with return routability checks (RFC 9853), or with
`CIDPathMigrationReject`, the zero value of the policy argument, which keeps
the address. Do not enable
Connection IDs with pion/dtls v3 where source addresses can be spoofed or
rewritten. With pion/dtls v3, Connection IDs are enabled with
`piondtls.WithConnectionIDGenerator` in the options, or with
`ConnectionIDGenerator` in a `*piondtls.Config`.
