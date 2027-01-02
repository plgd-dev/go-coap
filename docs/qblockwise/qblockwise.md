# Experimental QBlockwise transfers

Q-Blockwise implements datagram transfers from
[RFC 9177](https://www.rfc-editor.org/rfc/rfc9177.html). The engine, codecs, and
transfer tests live in [`net/blockwise/qblock`](../../net/blockwise/qblock).
The parent `blockwise` package keeps its existing Q-Block APIs as compatibility
aliases and forwarding methods; UDP/DTLS application configuration is unchanged.

## Configuration

Existing applications continue to use RFC 7959 blockwise transfers by default.
Q-Block selection is opt-in on UDP/DTLS clients and servers:

```go
options.WithQBlockwise(options.QBlockwiseAuto)
```

| Mode | Behavior |
|---|---|
| `QBlockwiseDisabled` | Default: disable Q-Block and preserve RFC 7959 Block1/Block2 handling. |
| `QBlockwiseAuto` | Discover peer support before selecting Q-Block; fall back to legacy blockwise if the peer rejects Q-Block. |
| `QBlockwiseOnly` | Require Q-Block support; fail rather than fall back. |

Auto discovery uses a separate confirmable request and does not replay a
side-effecting application request. Keep the existing `WithBlockwise` option for
enabling blockwise handling, choosing the maximum block size, and legacy timeouts.
Q-Block requires blockwise handling to be enabled.

Automatic protocol selection does not change the application's CON/NON choice
or increase NSTART. Q-Block's main benefit is sending sets of NON blocks with
selective recovery, not bypassing congestion control. TCP/TLS BERT and multicast
behavior remain unchanged.

Enabling Q-Block permits transfers on both plain UDP and DTLS; no additional
permission option is required for UDP. Prefer authenticated DTLS in production:
RFC 9177 does not recommend Q-Block in NoSec mode.

### Congestion and recovery parameters

Use the same option on UDP/DTLS clients and servers. For example, with imports
`github.com/plgd-dev/go-coap/v3/net/blockwise/qblock` and
`github.com/plgd-dev/go-coap/v3/options`:

```go
parameters := qblock.DefaultConfig()
parameters.MaxPayloads = 16
parameters.NonTimeout = 3 * time.Second
parameters.NonReceiveTimeout = 6 * time.Second

cc, err := udp.Dial(addr,
    options.WithQBlockwise(options.QBlockwiseAuto),
    options.WithQBlockwiseConfig(parameters),
)
```

| Field | RFC default | Accepted configuration |
|---|---|---|
| `MaxPayloads` | 10 | 1 through 256; must match on both peers. |
| `NonTimeout` | 2 s | Positive, at most 1 hour. |
| `NonReceiveTimeout` | 4 s | At least `1.5*NonTimeout + 1 s`; exponential retry backoff must not overflow `time.Duration`. |
| `NonMaxRetransmit` | 4 | 0 through 20; zero disables missing-payload retries. |
| `MaxLatency` | 100 s | Positive, at most 24 hours; used in derived lifetimes. |

These bounds are local resource/overflow policies, not RFC-specified maxima.
A Q-Block2 request is also bounded: the block numbers named in its first
`MaxPayloads` Q-Block2 options are served (an option naming a block that an
earlier M bit already implied does not count), and the blocks implied by M bits
(the rest of each `MAX_PAYLOADS_SET`) are limited to 256 per request, so one
request selects at most `MaxPayloads + 256` blocks. RFC 9177 does not limit the
Q-Block2 options of a request, so more options are not an error; every option
is still validated, and an invalid one is answered with 4.00 before the handler
runs. Requested blocks beyond the body are left out rather than discarding the
response the handler produced. A first option asking for the whole body (NUM 0,
M set) or a Continue covers every option after it: their blocks belong to the
rest of the body and are each sent once, with the later sets paced by
`NonTimeout`.
A whole-body or Continue request implies at most one set, so the bound matters
only for recovery requests with several M-bit options and `MaxPayloads` of 17
or more. Implied blocks past the bound are left out silently; the client asks
for them in a later recovery request.
The entire zero `qblock.Config{}` selects defaults. Other configurations are
complete values, not partial overrides: start from `qblock.DefaultConfig()`.
Validation runs even when Q is disabled. `Dial` and server `Serve` return errors
wrapping `qblock.ErrInvalidConfig` before opening/using the connection or listener.
The existing `Client` constructors cannot return an error: they notify the
configured error handler and retain the invalid-configuration error for requests.

The engine samples one `NON_TIMEOUT_RANDOM` delay in
`[NonTimeout, 1.5*NonTimeout)` per transmitted NON body and reuses it between sets.
`ACK_RANDOM_FACTOR` remains 1.5. Derived timers follow RFC 9177 Section 7.2:

```text
NON_PARTIAL_TIMEOUT = NonTimeout * (2^NonMaxRetransmit - 1) * 1.5
                      + 2*MaxLatency + NonTimeout
NON_PROBING_WAIT    = NON_PARTIAL_TIMEOUT - NonTimeout + NON_TIMEOUT_RANDOM
Time-to-Wait       = NonReceiveTimeout * 2^(Re-Request-Count - 1)
```

Default partial retention is 247 s, subject to positive Max-Age for Q2; default probing
wait is 247-248 s. `Config.NonPartialTimeout()` and `Config.NonProbingWait(delay)`
expose these calculations for a resolved configuration. Explicit overrides for
the derived lifetimes and jitter factor are not exposed.
Max-Age=0 marks the representation immediately stale for caching, but does not
abort an ongoing multi-block assembly: it retains the partial body for
`NonPartialTimeout`. Positive Max-Age limits retention to the smaller of that
age and `NonPartialTimeout`. This deliberately separates transfer completion
from cache freshness and differs from Section 4.4's recommended zero-age
partial-retention limit.

`WithQBlockwiseConfig` does not enable Q, alter legacy blockwise timeouts, change
the selected CON/NON type, or tune CON retransmission/NSTART parameters.
There is no in-band MAX_PAYLOADS negotiation: Auto detects Q support, not these
parameters. Keep MAX_PAYLOADS=10 with a default-configured libcoap peer.
Shorter timers are useful for controlled tests, but are not generally appropriate
for an Internet deployment.

Direct engine users can call `Engine.SetConfig` or the compatibility facade's
`BlockWise.SetQBlockwiseConfig`. These setters are setup-only, before concurrent
transfers; an invalid update leaves the previous configuration unchanged.
Custom transports can implement `qblock.AsyncSender` to keep CON ACK waits off
the shared deadline worker; `qblock.AsyncTransport` remains a compatibility alias.
Exchange context cancellation releases its routes, aliases, and queued messages.
Messages returned by `Exchange.Receive(ctx)` use the supplied receive context.

## Run the client and server

The [server](../../examples/qblockwise/server/main.go) and
[client](../../examples/qblockwise/client/main.go) both enable `QBlockwiseAuto`
and use 1024-byte blocks. Run these commands from the repository root in
separate terminals:

```sh
go run ./examples/qblockwise/server
```

```sh
go run ./examples/qblockwise/client
```

The server listens on `127.0.0.1:5688` and exposes `/data`:

- GET returns a deterministic 64 KiB binary body.
- PUT echoes the complete uploaded body with a 2.04 Changed response.
- Other methods receive 4.05 Method Not Allowed.

The client uses NON requests to download the body, upload it back, and verify
that the echoed bytes match exactly. It logs the transferred sizes and received
Q-Block message counts. Both endpoints retain Auto's legacy fallback behavior.
Stop the server with Ctrl+C.

To use another address, pass the same `-addr` value to both commands:

```sh
go run ./examples/qblockwise/server -addr 127.0.0.1:5690
go run ./examples/qblockwise/client -addr 127.0.0.1:5690
```

The example uses plain loopback UDP for convenience, not production security.

## Bodies, Observe, and limits

Application handlers receive complete assembled bodies. This necessarily
retains body-sized storage; it is not a streaming API. Sender bodies must remain
valid and replayable until the operation completes, including retransmissions.
Peers must coordinate nondefault MAX_PAYLOADS values; RFC 9177 does not define
in-band negotiation for that parameter.

Q-Block GET Observe supports registration, notifications, missing-payload recovery,
representation replacement, and cancellation on UDP and DTLS. Body-bearing FETCH
Observe is also supported: the registration body is uploaded with Q-Block1, and
the initial response and subsequent notifications use Q-Block2. The registration
token is preserved across the FETCH upload. Original notification payloads carry
Observe; recovery traffic does not re-register.
`WriteMessage` of a notification returns once its first payload was sent, and
acknowledged if it is confirmable. The context of the notification may end then:
the other payloads are still sent. They stop early when a write fails, the
retained body expires, or the connection closes, and may stop when a newer
notification replaces them or the client deregisters or registers again with the
same token. Those of a final notification, which has ended the observation
already, are still sent when another client registers with the token. The result
of `WriteMessage` does not tell about a failure: the connection passes it to the
handler set with `options.WithErrors`, unless the payloads were replaced or
dropped before the failure was noticed.
To let a Reset to a Q-Block2 notification cancel the observation (RFC 7641
section 4.5), the server records the message ID of each notification payload.
The record of a confirmable payload is always kept and lives as long as its
exchange, however long the configured retransmissions take, rather than expiring
by time: a Reset to a confirmable notification MUST remove the observer, so a
confirmable notification that cannot be recorded (more than 4,096 in flight on a
connection) is not sent. These records are neither counted in nor limited by the
process budget of the non-confirmable ones: each belongs to a live exchange,
which already holds far more state (the sending goroutine and the retransmission
entry with a copy of the message), so they are bounded by the exchanges a
connection can have, and a peer with many connections can neither starve the
confirmable notifications of others nor use up the room for their
non-confirmable records. The records of non-confirmable payloads expire after
EXCHANGE_LIFETIME and are bounded to 4,096 per connection and 262,144 per
process, apart from the Q-Block exchange tokens; when a body with a new Observe
value is sent, the records of the earlier bodies on that token are dropped
(Observe values compare by the serial arithmetic of RFC 7641 section 3.4, so a
late payload of an older body drops nothing). When no record can be kept for a
non-confirmable payload, it is still sent, and a Reset to it does not cancel the
Q-Block observation: RFC 7641 section 4.5 lets a server treat such a Reset as
lost. The client can still deregister with Observe 1. Applications that want
cancellation to be prompt should send some notifications as confirmable, at
least one every 24 hours (RFC 7641 section 4.5).

Block2 response transfers are scoped by the authenticated OSCORE identity, so
requests from different identities can safely share an endpoint and token.
Recipient ID and ID Context are part of that identity; an absent ID Context is
distinct from a present, empty one. If a Block2 continuation cannot use a cached
response because its identity differs, the legacy Block2 handler regenerates the
representation as specified by RFC 7959 section 2.4. Q-Block2 cannot regenerate
a requested nonzero NUM and returns `qblock.ErrQBlockInvalidNUM` when no response
transfer for that identity can be recovered. If more than one unexpired response
transfer matches the identity, recovery is ambiguous and returns
`qblock.ErrInvalidOptionBlock2` (a 4.00 Bad Request on the wire) rather than
choosing a cached response.
For Block2 methods with a request body, an identity collision is rejected rather
than advertised as a partial response; the application operation must not be
replayed by a continuation.

Experimental limits are 16 MiB and 65,536 blocks per body, with separate
per-peer and process-wide body, transfer, and token budgets. A connection has
a combined 40 MiB retained-body budget and 128 transfer slots for the bodies
that its peer starts, the uploads it receives and the responses it retains;
process-wide limits are 256 MiB and 8,192 slots. Client bodies, the responses
and notifications received for the application's own requests, are counted
against separate budgets of the same size, 40 MiB and 128 slots per
connection, 256 MiB and 8,192 slots per process, because a datagram forged
with the address of the peer starts a body of the first kind, which must not
take the room of a client body. A notification, or the response to a Q-Block1
request, is acknowledged when it comes, so it needs no transfer slot. Observe
registrations have slots of their own, 128 per connection and 8,192 per
process, so that idle subscriptions cannot take the transfer slots that bodies
of this or other peers need. Retained terminal notification bodies that hold
an observation slot count towards these limits too. A registration (Observe 0)
claims its observation slot before the handler runs; a registration that
refreshes one with the same token, or follows a terminal notification of that
token, takes over that slot instead of competing for a new one. The token and
the remote alone identify the observation, so this holds for a registration of
another resource and for a Q-Block1 registration with a new Request-Tag too;
the terminal body is then retired. A registration response that carries
Observe is retained with the claimed observation slot, so it needs no free
transfer slot; a response the handler sends without Observe is retained like
any other response and needs one. The upload of a Q-Block1 registration
still takes one while its body is received, like any other body. When no
observation slot is left, the registration falls back to a normal request (RFC
7641 section 4.1): the handler gets the request without the Observe option, so
the application adds no observer, and the response is sent without it. Partial
assemblies charge each retained block's payload plus 96 bytes for bookkeeping.
A retained response or notification is charged for its body and for its
options: 64 bytes per option plus its value, less 512 bytes, once for every
copy its transfer keeps, which is two for NON and four for CON, whose payload
waits for its ACK. The final response kept for a completed Q-Block1 body is
charged one such copy and its payload beyond 1 KiB; when that does not fit,
the response is sent once and later payloads of the body get no answer. The
first 1 KiB of a body that shares or holds an observation slot is not charged, so
a notification in one block can always be retained.
Failed reservations roll back both counters. Each client body (route) queues up to
2 × MaxPayloads received responses, or at least 32, of 2 KiB on average with
their options and bookkeeping. Beyond the first 2 KiB of each, all queues of
the process together hold at most 64 MiB. A queue that does not fit gives up
the responses its body needs least. Each client body (route) keeps its own
token and its newest request tokens: those of the current and the previous
set of payloads and one more, 2 × MaxPayloads + 1, or at least 255. A 2.31
(Continue) or 4.08 (Request Entity Incomplete) response must carry the token
of a request of the latest set (RFC 9177 Section 4.3). A newer request token
takes the place of the oldest one, so a body that already has a request token
never runs out of them, and a late response to a retired token is not routed.
A body that has none yet is refused one only when the process-wide budget is
exhausted. With at most 128 bodies, a connection holds at most 32,768 tokens up to
MaxPayloads 127 (65,792 at the largest, 256), and the process at most 262,144.
Replacing a partial observation representation releases that body's recovery
tokens. An active observation, its retained
registration response, and its latest Q-Block2 notification share one
observation slot. If a replacement notification cannot reserve its full body alongside the
old one, it borrows the old body's byte quota and requires budget only for
growth; one replacement at a time can borrow a given body's quota. A newer
notification that arrives while a replacement is copied keeps that older
replacement from being retained, so the newest state is never overtaken by a
stale one; the newer one is retained if it can reserve its full body, and
otherwise returns `qblock.ErrQBlockTooLarge`. While such a
replacement copies its body, the old and the new body are both in memory but
only the larger is charged, so transiently a connection's notification bodies
can use up to about twice the retained-body budget. The bodies are supplied by
the application, which controls their size and how many observations it
notifies at once. A terminal notification (one without Observe) keeps the
observation slot until its retained body expires, is replaced, is dropped or
taken over by a new registration with its token, or the connection closes. When
its first payload was certainly not sent (`client.RequestNotSentError`), the
observation goes on, unless the client ended it meanwhile or, with OSCORE, the
error also wraps `oscore.ErrOSCORERequired`. The slot is kept until that is
known; the body and its budget are released when it expires. Another notification
written before that is known is not sent either: wait for the result of the final
one before writing it again. Once the final one may have been sent, it fails with
`qblock.ErrQBlockObservationCanceled`.
The body of a confirmable notification can expire while one of its payloads
still waits for its acknowledgment. The body and its budget are released then, but
that payload is retransmitted to the end, as its result tells whether the client
still observes (RFC 7641 section 4.5). When it is the first payload and the client
acknowledges it that late, `WriteMessage` returns an error, as the rest of the
body is not sent, and the observation goes on.
When a notification still cannot be retained, `WriteMessage` returns `qblock.ErrQBlockTooLarge` and the observation
stays registered, but the client may not have its current state (RFC 7641
section 1.3 aims at eventual consistency). The application should soon send
a notification with the current state again, or end the observation with a
non-2.xx notification, which carries no Observe option (RFC 7641 section
3.2). A notification overtaken by a newer one returns
`qblock.ErrQBlockNotificationSuperseded` (of two that are written at the same time,
either may count as the newer one), and so does one, final or not, that may
have been sent before the client registered again; write a new final notification
if the new registration is to end too. A notification, final or not, that was not
sent because the client registered again, also while the handler of the new
registration still runs, fails with `client.RequestNotSentError`. Write it again
only once that handler has returned, not in a loop within it:

- If the handler accepted the registration, the notification is sent for the new
  one, and a final notification ends it. Write it only if it suits that one, which
  may be for another resource, and with OSCORE with the context of its request:
  with that of the earlier one it fails with `oscore.ErrOSCORERequired` when
  another OSCORE identity registered.
- If the handler refused the registration and none that overlapped it was accepted,
  the observation has ended, and the notification fails with
  `qblock.ErrQBlockObservationCanceled`. A refused registration of another OSCORE
  identity leaves the observation as it is.

An accepted registration without Q-Block with the token replaces the Q-Block observation too: the payloads that are left of a
notification are not sent, and later notifications are sent without Q-Block. A
refused one leaves it as it is, and a Q-Block registration that comes later stays.
Without OSCORE, the first response with Observe that is written once the handler
of the registration returned without answering it is taken for its answer; one
written while that handler runs is still a notification of the Q-Block
observation. The table in
[the OSCORE documentation](../oscore/oscore.md) lists all errors of a written
notification, in the order to check them. Q transfer state uses its own
recovery/retention lifetime, not the legacy `WithBlockwise` timeout.
`options.WithBlockwiseMaxReceiveBodySize` lowers the Q-Block1 body limit as
well as the classic Block1 limit; a nonpositive value keeps the 16 MiB Q-Block1
default. Q-Block1 bodies are also bounded by the 40 MiB
retained-body budget, which charges 96 bytes of bookkeeping per block: a Q-Block1
body is admitted only up to 34 MiB (40 MiB less the bookkeeping of 65,536
blocks), and the Size1 of a 4.13 response advertises at most 34 MiB, or the
configured limit if it is lower. With a limit above 16 MiB, a large upload and a
16 MiB response may not fit in the budget at the same time.
Congestion and recovery defaults can be customized as described above.
Proxy and tokenless Q operations are unsupported. Reliable-transport Q is
outside this implementation. UDP Q-Block1 uploads and Q-Block2 downloads can
be protected end to end with OSCORE; Q-Block options remain encrypted as
Class E options. This implementation supports the same OSCORE flow over DTLS.
RFC 9177 Q-Block applies to datagram transports; TCP/TLS use reliable-transport
Blockwise instead. Proxy forwarding remains unsupported.

## Why this remains experimental

Configurable parameters and successful libcoap transfers are not proof of full
RFC conformance. The [RFC requirements audit](qblockwise-rfc-audit.md) distinguishes
implemented behavior, gaps, unverified clauses, and intentionally unsupported
surfaces. In particular:

- Incomplete CON Q-Block1 payloads receive only empty transport ACKs; the sender
  advances across acknowledged sets and waits for the final application
  response. NON set Continue and missing-block recovery remain separate. Dropped
  and duplicated empty ACK/final Q2 response fault tests verify retransmission,
  exact body delivery, and single application dispatch. Retry exhaustion now
  returns an error rather than leaving a CON send waiter blocked.
- Q1 missing-block reports are shortened to the largest ascending CBOR prefix
  that fits the datagram budget, including token/options and the configured MTU
  (with DTLS and OSCORE overhead reserves). Further reports progress as blocks arrive.
  Q2 repeated-option recovery requests are similarly split to fit the datagram
  budget; tests cover out-of-order responses, exhaustion, and a small-MTU
  transfer requiring multiple recovery requests.
- Q2 server retention has a `NonReceiveTimeout` minimum even for Max-Age=0
  and is capped by `NonPartialTimeout`; freshness
  and retransmission retention are separate policies. Zero-age assembly and
  terminal Observe cleanup have regression tests, but broader freshness and
  expiry-during-recovery coverage remain release work.
- Exhaustive body-method interoperability coverage, prolonged asymmetric loss,
  timer exhaustion, concurrent discovery/scheduler scaling, retained-heap
  profiling, and unchanged-legacy-path performance thresholds remain release
  gates.
- Proxy, tokenless Q, and reliable-transport Q are outside the current scope.
  UDP/DTLS endpoint-to-endpoint Q-Block with OSCORE is supported; TCP/TLS use
  reliable-transport Blockwise and do not claim RFC 9177 support.

The audit includes the maintained
[follow-up checklist and acceptance criteria](qblockwise-rfc-audit.md#prioritized-remaining-work).
Local body/resource limits are policy, not
in themselves RFC violations. Do not treat successful legacy fallback as evidence
of Q-Block interoperability.

## libcoap interoperability tests

The [Q-Block CI workflow](../../.github/workflows/test-qblock.yml) builds pinned
libcoap references with Q enabled and disabled, including the OpenSSL DTLS
backend. It runs both endpoint roles, CON/NON, upload/download, UDP/DTLS-PSK,
and block sizes 16 through 1024, plus Observe and selective-loss recovery.
Required CI fails if tools are missing or interoperability tests skip.

To run against a Q-enabled libcoap client and server on `PATH`:

```sh
LIBCOAP_QBLOCK_REQUIRED=1 LIBCOAP_QBLOCK_MODE=enabled \
  go test ./udp -run '^TestQBlockLibcoap' -count=1 -timeout=15m
```

Use `LIBCOAP_QBLOCK_MODE=disabled` against a libcoap build with Q disabled
to test automatic legacy fallback and Q-only rejection. Without the required
environment variable, local interoperability tests skip when binaries are
unavailable. The test PSK is public, used only for loopback interoperability,
and must not be used by applications.
