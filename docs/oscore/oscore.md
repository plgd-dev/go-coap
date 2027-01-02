# OSCORE (RFC 8613)

OSCORE protects CoAP request and response messages end to end using
application-provisioned security contexts. It supports the four AES-CCM
algorithm suites with a 13-byte nonce described below. Contexts are
pre-established; OSCORE does not perform key establishment or identity
provisioning.

The [RFC requirements audit](oscore-rfc-audit.md) records implementation
evidence, known gaps, and unsupported features. The repository
[threat model](../../.oss-scanner/threat_model.md) describes the security
boundaries and test scope.

## Algorithm selection

Set `ContextConfig.Algorithm` to the same COSE algorithm on both peers. Its
zero value preserves the existing AES-CCM-16-64-128 default:

| Go constant | COSE ID | Key | Tag |
|---|---:|---:|---:|
| `AEADAlgorithmAESCCM16_64_128` | 10 | 128 bits | 64 bits |
| `AEADAlgorithmAESCCM16_64_256` | 11 | 256 bits | 64 bits |
| `AEADAlgorithmAESCCM16_128_128` | 30 | 128 bits | 128 bits |
| `AEADAlgorithmAESCCM16_128_256` | 31 | 256 bits | 128 bits |

For example, select `oscore.AEADAlgorithmAESCCM16_128_256` in both peers'
`ContextConfig` values. Algorithm 10 is the default. Algorithm 11 has a
64-bit authentication tag and therefore
offers less forgery resistance than the 128-bit-tag variants. Peers must use
matching algorithms; mismatches fail authentication. Other COSE AEAD suites
and AES-CCM variants that require a nonce other than 13 bytes are unsupported.

AES-256 with a 128-bit CCM tag (algorithm 31) is the strongest supported
choice against generic quantum search over the symmetric key: Grover's
algorithm is commonly estimated to reduce AES-256's effective key-search
strength to about 128 bits. This is not a claim that the complete OSCORE
deployment is post-quantum secure. OSCORE here uses HKDF-SHA-256 and
application-provisioned master secrets, not a post-quantum key-establishment
protocol; the security of provisioning and any external key exchange remains
separate.

## Context provisioning

The two peers must provision matching master secret, master salt, and optional
ID Context values. Each peer's Sender ID is the other peer's Recipient ID.
Provision these values through a trusted mechanism; do not embed production
secrets in source code or logs.

This example uses public test-only material:

```go
import (
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

func newOSCOREProcessor(senderID, recipientID string) (*oscore.Processor, error) {
	ctx, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret:                 []byte("0123456789abcdef"),
		MasterSalt:                   []byte("salt1234"),
		SenderID:                     []byte(senderID),
		RecipientID:                  []byte(recipientID),
		UnsafeVolatileSenderSequence: true, // Unsafe: restart can reuse Partial IVs/nonces (RFC 8613 Appendix B.2).
		AcceptReplayStateLoss:        true, // Use only for examples or deliberate volatile-state deployments.
	})
	if err != nil {
		return nil, err
	}
	return oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{ctx},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
}
```

For this example, configure the server with
`newOSCOREProcessor("server", "client")` and the client with
`newOSCOREProcessor("client", "server")`.

## Direct `net/oscore` API

The public API separates state by responsibility:

- `Context` owns derived keys, sender sequence allocation, recipient replay
  state, algorithm, and identifiers.
- `Processor` selects configured contexts and enforces the endpoint's
  plaintext policy.
- `Exchange` binds a request to response protection and replay handling.
  Keep the returned value with its request; copies share lifecycle state.
  Read request metadata through `RequestIdentifier()`,
  `RequestPartialIVBytes()`, and `IsObserve()`.
- Transports attach `RequestInfo` to the handler context. Use
  `oscore.RequestInfoFromContext(req.Context())` to distinguish protected
  requests and inspect the inbound Recipient ID and ID Context without
  exposing key material or the Exchange. A function set with
  `options.WithProcessReceivedMessageFunc` or a handler may give the message
  another context: once the message is back in the transport, it restores
  these values, and the response is protected all the same. Until then
  `req.Context()` is the context that was set, so read `RequestInfo` before
  replacing it. The documentation of that option tells what applies
  to a request that the function builds itself.
- A transport owns CoAP retransmission, Token/MID tracking, Observe delivery,
  and Blockwise/Q-Block integration. Direct `net/oscore` calls do not provide
  those transport services.

`ContextConfig` byte slices are consumed during construction; retained
identifiers are copied. The master secret must be high-entropy provisioned
material, not a password. Go does not guarantee complete zeroization of all
temporary secret copies. `Processor.RemoveContext(recipientID, idContext)`
prevents future context selection but is not immediate key zeroization or hard
revocation: already-bound Exchanges and operations holding a pre-removal
context snapshot may complete, and the original Context remains available to
them. Removing a context does not make it safe to restart or reuse its sender
sequence numbers.
The Processor retains sender key/common-IV fingerprints after removal to
prevent nonce reuse. Therefore, after `RemoveContext`, calling `AddContext`
with a newly constructed Context that has the same sender security context
fails with `ErrInvalidContext` ("duplicate sender key and common IV") by
design. Re-adding the exact same Context instance is allowed; restarting it
with reset sender sequence state is not.

`Processor.UnprotectResponse(response, context, exchange)` accepts only the
same Context instance that created the supplied Exchange. An Exchange remains
usable for an in-flight response after that Context is removed from the
Processor.

Low-level primitives such as `SealResponseWithRequestNonce`,
`OpenResponseForExchange`, `BuildAAD`, and `EncodeInner` remain exported for
advanced use. Encryption/decryption primitives do not provide the same
Exchange binding, one-shot response, replay, and ordering guarantees as the
high-level message methods. In particular, repeated direct use of a request
nonce can reuse an AEAD nonce. Prefer the high-level `ProtectRequest`,
`ProtectResponse`, `UnprotectRequest`, and `UnprotectResponse` methods for
message processing.

### API stability

The OSCORE API is new and has not been released. Its API may therefore evolve
before stabilization without preserving compatibility with intermediate
unreleased revisions. This does not authorize changes to APIs that already
exist in the repository's `master` branch; those remain unchanged.

`Exchange` is intentionally opaque. Read its request metadata through
`RequestIdentifier()`, `RequestPartialIVBytes()`, and `IsObserve()` rather than
mutable fields. The endpoint plaintext booleans are replaced by
`ProcessorConfig.PlaintextPolicy`: use `PlaintextDisabled` instead of
`RequireOSCORE: true`, and `PlaintextAllowed` instead of
`AllowUnprotected: true`. `SenderSequenceReserver` is the current name for the
sequence-reservation interface.

With the current API, a plaintext request rejected by
`PlaintextDisabled` returns `oscore.ErrPlaintextDisabled`;
`oscore.ErrOSCORERequired` continues to identify a plaintext response where a
client transport requires an OSCORE-protected response. Match these errors
with `errors.Is`.

The following is a complete direct message-processing example. Application
errors are protected in the same way as successful responses. A second attempt
to protect an ordinary response on the same Exchange returns `oscore.ErrReplay`;
retransmission must resend the already protected message instead of encrypting
different plaintext.

```go
import (
	"errors"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

func directOSCOREExample() error {
	masterSecret := []byte("public test-only secret")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret:                  masterSecret,
		SenderID:                      []byte("client"),
		RecipientID:                   []byte("server"),
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
	})
	if err != nil {
		return err
	}
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		MasterSecret:                  masterSecret,
		SenderID:                      []byte("server"),
		RecipientID:                   []byte("client"),
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
	})
	if err != nil {
		return err
	}
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{clientContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	if err != nil {
		return err
	}
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	if err != nil {
		return err
	}

	protectedRequest, exchange, err := clientProcessor.ProtectRequest(
		message.Message{Code: codes.GET, Token: message.Token{1}},
	)
	if err != nil {
		return err
	}
	request, _, serverExchange, err := serverProcessor.ProcessIncomingRequest(protectedRequest)
	if err != nil {
		return err
	}
	// Dispatch the authenticated request to the application.
	protectedResponse, err := serverContext.ProtectResponse(
		message.Message{Code: codes.NotFound, Token: request.Token, Payload: []byte("not found")},
		serverExchange,
	)
	if err != nil {
		return err
	}
	_, duplicateErr := serverContext.ProtectResponse(
		message.Message{Code: codes.NotFound, Token: request.Token, Payload: []byte("different plaintext")},
		serverExchange,
	)
	if !errors.Is(duplicateErr, oscore.ErrReplay) {
		return errors.New("duplicate response protection was not rejected")
	}
	response, err := clientProcessor.UnprotectResponse(protectedResponse, clientContext, exchange)
	if err != nil {
		return err
	}
	// The application receives the authenticated 4.04 response.
	_ = response
	return nil
}
```

The matching executable example is `ExampleContext_directAPI` in
[`net/oscore/example_test.go`](../../net/oscore/example_test.go).

For Observe and Q-Block exchanges, use a fresh Partial IV for each subsequent
notification or response with `ProtectResponseWithPartialIV`. The Context
allocates unique Partial IVs; applications producing notifications
concurrently should serialize them in intended notification order.
The first Observe response may omit a Partial IV and is treated as the oldest
notification; any Outer Observe value on that response is ignored for ordering.

## Configure endpoints

Pass the processor through `options.WithOSCORE`. The option is available for
UDP, DTLS, TCP, and TLS clients and servers. For example:

```go
import (
	"log"

	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
)

processor, err := newOSCOREProcessor("client", "server")
if err != nil {
	log.Fatal(err)
}
cc, err := udp.Dial("127.0.0.1:5683", options.WithOSCORE(processor))
if err != nil {
	log.Fatal(err)
}
defer cc.Close()
```

OSCORE is opt-in. Endpoints that do not configure it retain their existing
behavior. `ProcessorConfig.PlaintextPolicy` controls incoming requests only: its
zero value, `PlaintextDisabled`, rejects plaintext requests with
`oscore.ErrPlaintextDisabled`; `PlaintextAllowed` accepts both plaintext and
OSCORE-protected requests; and `PlaintextOnly` accepts only plaintext requests,
rejecting protected requests with `oscore.ErrOSCOREDisabled`. Every message with
a request code (0.01-0.31) is a request for this policy, including the codes no
method is assigned to; over TCP, so is a message of the reserved classes 1.xx
and 6.xx or with a 7.xx code that is not a signal. When the policy lets such a
message through, it is handled and answered as any request, including with 4.02
Bad Option for an unrecognized critical option. Over UDP and DTLS a message of a
reserved class is a message format error: a Confirmable one is answered with a
Reset and a Non-confirmable one is ignored. Over TCP an Empty message (0.00) is
ignored. OSCORE protects only GET to iPATCH, so a request with another code is
rejected when it arrives protected, and an endpoint with OSCORE does not send
one, nor a message of a reserved class: `WriteMessage` fails. Incoming responses
are handled according to their originating exchange, not this policy; for
example, a plaintext response to an outgoing request that requires OSCORE is
rejected with `oscore.ErrOSCORERequired`. A connection with OSCORE protects
every request it sends, so a plaintext response never answers one, also between
the blocks of a block-wise transfer and with
`options.WithOSCOREOuterBlockwise()`, except for the unprotected error responses
that `oscore.IsUnprotectedError` reports. With `PlaintextDisabled`, a plaintext
response that answers no request is rejected with `oscore.ErrOSCORERequired`
too; with another policy, it goes only to the handler of the connection over
TCP, and to the `UnmatchedResponseHandler` of the connection over UDP and DTLS.
A refused Confirmable response gets a Reset over UDP and DTLS, which ends an
observation the peer still notifies in plaintext, unless its token is in use by
the connection or its Message ID is that of a message the connection still
remembers; with `options.WithOSCOREOuterBlockwise()`, a refused Confirmable
response with a Block1 or Block2 option always gets a Reset, unless it is a 2.31
with the token of a protected request that waits for a response, which is only
acknowledged. The discovery of a UDP server is sent without protection, so its
plaintext responses are accepted, unless a protected request of the connection
waits for a response with the same token: the server tells its connections their
tokens with `AwaitsPlaintextResponse` of the UDP client configuration. A
Confirmable one that is repeated after the discovery ended, as its Empty ACK was
lost, gets that ACK again; it may be reported only if a protected request uses
its token by then. Such a response must fit in one message: a server with OSCORE
cannot ask for the rest of one sent in several blocks, so it refuses each block
with `oscore.ErrOSCORERequired`.
`PlaintextPolicy` is an endpoint-wide request policy. The UDP and TCP transport
handlers receive the decrypted request without its outer OSCORE option, so
handlers cannot use that option to identify protected requests. To enforce a
per-resource policy on a mixed-mode endpoint, call
`Processor.ProcessIncomingRequest` directly and check the returned context
before dispatching: it is non-nil for a successfully authenticated OSCORE
request and nil for a plaintext request. Otherwise, use separate endpoints when
some resources must not accept plaintext.

A response that the application writes with `WriteMessage` outside the
handler, such as a separate response (RFC 7252 section 5.2.2) or an Observe
notification, is protected for the protected request it answers. The
connection remembers, for EXCHANGE_LIFETIME, the tokens of requests whose
handler has not answered them, of protected requests that were answered, and
of protected observations that ended: deregistered, canceled with
`CancelObservation` or ended by a final notification. The end of an observation
stays remembered when a later request with its token is answered. It keeps up to
`MaxOSCOREProtectedTokens` of each kind per connection, the oldest being
forgotten first. Such a response is never sent in plaintext: `WriteMessage`
returns an error wrapping `oscore.ErrOSCORERequired` when the protected
exchange of its token has ended, and, with `PlaintextDisabled`, when it
answers no protected request the connection knows. With `PlaintextAllowed`, a
response whose token the connection no longer remembers is refused too when it
has the context of the protected request with that token, `r.Context()` in the
handler of the request `r`. With any other context the connection cannot tell
that it answers a protected request, and sends it as it is: write a separate
response with the context of its request.
With `options.WithOSCOREOuterBlockwise()`, a separate response that needs several
blocks is not supported: `WriteMessage` sends it in Inner Block-wise blocks and
may return no error, but a client that uses Outer Block-wise cannot retrieve the
rest. A response in several blocks reaches such a client only when the handler
sets it, e.g. with `SetResponse`, and the request came in Outer Block-wise blocks
itself. Otherwise, keep the response within one block, or use Inner Block-wise,
the default, at both endpoints.
A peer may reuse the token of a request once the exchange of that request is
over for it. A response written late with the context of the earlier request is
refused while a later protected request with the token waits for its answer or
is observed: it would be taken for the answer to that one. So is one without
Observe with the context of an earlier plaintext request. With any other
context, the response goes to the later request, unless the token belonged to an
observation (see below). A notification written with the context of an earlier
registration of the same resource goes to the later registration, and one for
another resource, or for another FETCH payload, is refused. A response with the
context of a request of one OSCORE identity, that is, its Recipient ID and ID
Context, is never protected for another one. A request of another identity, or
for another resource, with the token of an observation does not end it: only a
registration replaces it, once its handler has accepted it. Until such a request
is answered, a response is protected for the identity whose request its context
has. Without the
context of a request with the token, a response that may be for either is not
sent, but may be written again; nor is one with Observe and the context of a
later request that registers nothing. A request that is never answered keeps the
token shared: responses to later requests of the other identity are then refused
too, until the first one sends a request again or the record expires, so write
each response with `WriteMessage` with `r.Context()` of its request `r`. Whose response it is
is decided when `WriteMessage` is called: it is not sent when the token comes to
belong to another identity before the response, or a later payload of its Q-Block body,
is written.

**Write each notification with the context of its registration**,
`context.WithoutCancel(r.Context())` in the handler of the registration `r`. This
is required, also when only one client uses the connection: OSCORE does not
protect the token, so the token alone does not tell which registration a
notification is for. Only the context does.
Once a registration of another identity, for another resource or for another
FETCH payload is accepted with the token of an observation, it replaces that
observation, as RFC 7641 section 4.1 requires, but the application is not told
and may go on to notify the earlier observer. So, from then on:

- a response with the token that has the context of the current registration is
  sent to its observer;
- one with the context of the earlier registration is refused with
  `oscore.ErrOSCORERequired`: drop that observer;
- one without the context of a registration with the token is not sent, with an
  error that wraps only `client.RequestNotSentError`.

The last also holds when the earlier registration still waits for its answer, or
when the application refused to refresh it: it may still have that observer. It
also holds when the application refuses the earlier registration only after the
later one was accepted. It lasts as long as the token is observed or remembered
as described above. An earlier observer no longer counts once the application
knows that its observation is over: when it accepts its deregistration with a
2.xx response, which must drop the observer, writes its final notification or
calls `CancelObservation`. Until the application gets the next request with the
token, a response without a context is still taken for that observer, and
refused. A deregistration that block-wise answers with the next block of an
earlier response does not reach the application, so it does not count.
A deregistration that the application answers with 4.02, 4.08, 4.13, 4.29 or
5.03 was not processed: the observation goes on, its notifications are still
protected and sent, and the client can call `Cancel` again. Any other answer
ends the observation, also if the connection replaces it with 4.13 because it
is too large. To refuse a deregistration of an observation with Q-Block, or of
a FETCH with large notifications, answer it in the handler: a handler that
answers later ends the observation there.
The connection remembers at most four such observers of a token. Once there were
more, it cannot tell whether all of them are gone, so a response needs its
context for as long as the token is observed or remembered. A registration that
only refreshes an observation, for the same identity, method, resource and
payload, changes nothing: its notifications need no context, also while its
payload still arrives in blocks or when the client starts to send it again.

A peer can register at most 4096 protected observations on one connection,
however many identities share it. `options.WithOSCOREMaxObservations` changes
the limit for a client or a server over UDP, DTLS, TCP and TLS; zero or a
negative value disables it. The response to a registration over the limit is
sent without Observe, so the client knows that it does not observe (RFC 7641
section 4.1), and the error callback of the connection is called. A notification
for it is refused with `oscore.ErrOSCORERequired`: drop that observer. A
registration that refreshes an observation is still accepted. A final
notification or `CancelObservation` makes room for another one. Registrations
answered at the same time may exceed the limit by their number. So may accepted
registrations whose answer was not sent, as they stay accepted until they are
answered again: by at most the number of waiting requests.

`CancelObservation` ends the current observation of the token or, if the token
has none, the last one that a request ended, e.g. a refresh that the application
refused. It does not end that of an earlier observer: when a notification for
such an observer is refused, drop the observer without calling
`CancelObservation`, which would end the observation that replaced it.

A message with the token of another exchange that a handler sets with
`SetMessage`, such as a notification, is written as with `WriteMessage`:
protected for that exchange, or refused. It does not answer the request of the
handler, which may still get a separate response; over UDP, a confirmable one
gets an Empty ACK. A message without a token is the reply to the request. When
the handler of a protected request sets a message whose token belongs to no
protected exchange, the message is refused, never sent in plaintext: it may be
the answer to that request with a wrong token. This includes a notification for
an observer that registered in plaintext, which the connection cannot tell from
it: write such a notification with `WriteMessage`.
A separate response answers its request, and a final notification ends its
observation, once it is handed to the transport. The error of `WriteMessage`
tells what became of a response. Check it in this order; the Q-Block errors
come only for an observation with Q-Block, also without OSCORE:

| Error wraps | Was it sent? | What to do |
|---|---|---|
| `oscore.ErrOSCORERequired` (also wraps `client.RequestNotSentError`) | No | Do not write it again: it is refused again. The protected exchange of its token has ended, also while the response was written, or the token belongs to another request. Drop the observer that a notification was for, unless the final notification of the observation is still being written: wait for the result of that one first, as the observation goes on if it was not sent (see below). |
| `blockwise.ErrQBlockObservationCanceled` | Maybe | Do not write it again. The client is no longer an observer: drop it. |
| `blockwise.ErrQBlockNotificationSuperseded` | Maybe | A newer notification, or the response to a new registration of the client, took its place: a notification with Observe needs no writing again. A final one gets this error only when the client registered again: write a new final one if the new registration is to end too. |
| `blockwise.ErrMessageNotAcknowledged`, `blockwise.ErrMessageReset` | Yes | The client did not acknowledge it, or rejected it: drop the observer. |
| `client.RequestNotSentError` and `blockwise.ErrQBlockTooLarge` | No | The body or the datagram does not fit. The observation goes on: write the current state later, or a smaller one. |
| `client.RequestNotSentError` otherwise | No | The request still waits for its answer, or the observation goes on: write a new response, unless the connection is closed or the context of the response is done. |
| Anything else, such as a context or write error | Maybe | It counts as sent. The request is answered; an observation goes on unless the notification was the final one. |

A context that ends is reported as `context.Canceled` or
`context.DeadlineExceeded`. Errors of the rows above the last one may wrap these
too: `blockwise.ErrQBlockObservationCanceled` always wraps `context.Canceled`,
`blockwise.ErrMessageNotAcknowledged` wraps `context.DeadlineExceeded`, and a
`client.RequestNotSentError` wraps the reason the response was not sent. The
specific rows take precedence: treat an error as a context error only when it
matches none of them.

`WriteMessage` protects a response in a copy, so the message may be changed and
written again, e.g. for the next notification. A response that has the OSCORE
option already is refused with `oscore.ErrNestedOSCOREOption`. Do not write a
response that was not sent again in a loop from the handler of a registration with its token: while that handler runs, a
Q-Block notification for the observation that the registration renews is not
sent. Once the handler has returned, it is sent for the new registration, so
write it again only if it suits that one, which may be for another resource and
which a final notification ends. It fails with
`blockwise.ErrQBlockObservationCanceled`, with OSCORE maybe with
`oscore.ErrOSCORERequired`, when the handler refused the registration.

These responses are not sent and may be written again, besides those that the
transport could not write:

- a response whose first block cannot be prepared, e.g. as its body cannot be
  read;
- a response in Block-wise blocks, except a notification of a GET observation,
  whose token came to belong to another OSCORE identity or resource while it was
  prepared;
- a response written without the context of its request while its token belongs
  to exchanges of two OSCORE identities, or came to belong to a request for
  another resource than its observation (see above): write it with that context.
  Writing it again without it helps only if the later request does not replace
  the observation;
- a notification in blocks of a FETCH observation, or any notification of a
  Q-Block observation, final or not, that the client registered again while the
  notification was prepared: the registration dropped its blocks;
- a notification whose observation changed during each of a few attempts to
  protect it. One whose observation is registered again only once meanwhile is
  protected for the new registration;
- a notification in blocks or a final one of a FETCH observation, or any
  notification of a Q-Block observation, that is written while the final
  notification of the observation is being written. Wait for the result of that
  one: only if it was not sent does the observation go on. With OSCORE, any
  notification written meanwhile fails with `oscore.ErrOSCORERequired` instead,
  as the final one has ended the protected exchange: do not drop the observer
  before the result of the final one is known.

When the final notification of a FETCH or Q-Block observation was not sent, the
blocks of the next notifications can be retrieved, but the transfer of the last
notification before is not put back: a client that still retrieves it gets 4.08
Request Entity Incomplete, as after any notification that was not sent.

A response that was not sent leaves its request or observation as it was only
while nothing else changed the token meanwhile. When a later request with the
token came, the observation was canceled, another response was let through for the
observation that the response would have registered, such as a notification or
the answer of the handler, or the record of the request expired or later
requests took its place, as the connection remembers a limited number, the
request stays answered, or the observation ended, as if the response had been
sent. When nothing with the token is left then that a response could be
protected for, neither an observation nor a waiting registration of the client,
the error wraps `oscore.ErrOSCORERequired` besides `client.RequestNotSentError`:
it was not sent, and none can be written instead. The registration for its
notifications in blocks has ended too. A client that already got the final notification
may reuse the token before the write of that notification returns, e.g. as its
ACK was lost: the answer to that request is sent.
Not sent refers to the response with its first block. A continuation that the
peer sent meanwhile is a request of its own, and may have been answered with
its block of the body before the first block failed to be written. If it has
the token of the response, it is a later request with the token: the request
of the response then stays answered, and a response written again is refused with
`oscore.ErrOSCORERequired`.
A response is protected for the request or observation that its token belongs
to, also when it is written with the context of another request, such as one
whose handler notifies the observers.
A response written in Block-wise blocks serves its continuations only once
the connection has protected its first block: a continuation that comes
before gets 4.08 Request Entity Incomplete, and a refused response leaves
nothing that a continuation could read. They are served only to a continuation
that names the method and resource of the request that the response answers, and
has the payload of a FETCH if it carries one: another one with the token of the
response is handled as a request whose transfer is gone. The response of a
handler changes
the state of its token only while the token still belongs to its request:
when a separate response already answered the request and the peer reused
the token, the record and observation of the later request stay, also once
the later request was answered. A late separate response to the earlier
request is then refused. Requests are ordered by their arrival on the
connection: the observation of an earlier request with the token, such as
one that a registration refreshes or a deregistration ends, is still replaced
or ended.

As `WriteMessage` knows a request only by its token, a separate response
answers the latest protected request with that token, so a peer must not reuse
a token while an earlier request with it waits for its answer. With
`PlaintextAllowed` this also covers plaintext requests that someone injects
from the address of the peer: use `PlaintextDisabled` where that is possible. A plaintext
request with the token of a protected request that waits for its answer, or of
a protected observation, is dropped and reported to the error callback, and when a
plaintext and then a protected request with the same token both wait for their
answers, a response written for the token is refused. After a protected
exchange has ended, a plaintext request that reuses its token is answered by
its handler. A separate response to it is refused until the token is
forgotten, as it may be a late response to the protected request, unless it
is written with the context of the plaintext request, has no Observe option
and no protected observation with the token has ended.

Once an OSCORE option is present, malformed messages, unknown contexts,
authentication failures, and replays are rejected; they are never retried as
plaintext. Outgoing requests with multiple configured contexts require an
`OutgoingContextSelector`; without one, protection returns
`oscore.ErrAmbiguousContext`.

For an outstanding protected request, clients may receive the RFC 8613
processing errors 4.00, 4.01, or 4.02 without OSCORE protection. Such responses
are unauthenticated and may be spoofed by an on-path attacker; they can cause
denial of service but must not be treated as authenticated peer statements.
Check `oscore.IsUnprotectedProcessingError(response.Context())` before acting
on one.

An OSCORE request routed with `Proxy-Uri` can also receive an unprotected
proxy-generated error response. Such responses are accepted only for proxied
exchanges and are marked by `oscore.IsUnprotectedProxyError(response.Context())`.
They are not authenticated origin responses and may be spoofed by an on-path
attacker. Direct OSCORE exchanges continue to reject unprotected application
errors.

With inner block-wise, an unprotected error of either kind is never treated as
a block of a transfer. Its Block2 option is removed before it is delivered and
no further block is requested, because that request would be the original
request sent once more under a new Partial IV.

An observation treats both kinds of unprotected error alike. An unprotected
error answering the registration makes `Observe` fail and sends a
deregistration, because the server may have registered the observation. Once
the observation is active, an unprotected error is not delivered to the
callback, does not end the observation and does not change the Observe
sequence or the ETag sent in the deregistration (RFC 8613 Appendix D.5.3).

RFC 8613 Appendix D.5.3 says this of unprotected OSCORE processing errors;
ignoring an unprotected proxy error during an observation as well is a
deliberate extension of that principle. Its cost is that the client is not
told when the proxy loses the origin server or its upstream connection. An
application that needs to notice it watches the Max-Age of the notifications
and registers again when it passes without a fresh notification (RFC 7641
section 3.3.1).

The same holds for a Q-Block2 response body (RFC 9177), also for a plain
request: once its first payload has arrived, an unprotected error received
before the body is complete is ignored, even a genuine one, such as a 4.01
(Unauthorized) of a server that lost its security context. The caller gets
no 4.01: the transfer ends only when the recovery of the missing payloads
gives up. Ignoring it is consistent with RFC 8613 Appendix D.5.3, which does
not let a client act on an unprotected error. Before the first payload, an
unprotected error answers the request as usual.

Server endpoints can opt into sending ordinary OSCORE processing-error
responses with `options.WithOSCOREErrorResponses()`. It is disabled by default;
when enabled, UDP/DTLS replies only to Confirmable requests, while TCP responds
on the stream. Unknown contexts and replays map to 4.01, malformed OSCORE
options to 4.02, and other OSCORE processing failures to 4.00. Responses contain
no diagnostic payload and failed requests are never dispatched to the
application handler. A context configured with `RequireEchoRecovery` always
sends its authenticated Echo challenge, independently of this option.

## Sender sequence and receiver replay state

Partial IV values must never be reused with the same sender key. When no
`SenderSequenceStore` is configured, `NewContext` requires the explicit
`UnsafeVolatileSenderSequence: true` opt-in. The package does not log; make this
risk visible in application configuration and observability. This mode is for
development and deliberate volatile-state deployments only; restarting with
the same sender key and configuration reuses sequence numbers and can reuse
AEAD nonces. RFC 8613 Appendix B.2 describes the sender sequence number
requirements that prevent nonce reuse. For durable deployments, configure a
`SenderSequenceStore` whose `Reserve` operation atomically reserves and durably
persists a unique value before returning it. Coordinate reservations across all
processes and `Context` instances that share a sender key. A reserved value
remains consumed even if protection or transmission later fails.

The file store reserves sender values in windows, so file locking prevents
reuse but does not guarantee that independently active stores transmit in
sequence order. For example, one instance may send sequence 256 before another
sends sequence 1; a receiver with the default 32-entry replay window will
reject the later low sequence as stale. Use a single active sender/store
instance for each sender context, or coordinate transmission so messages arrive
in sequence order.

Alternatively, restore `SenderSequenceNumber` to the next unused value before
constructing a context and set `UnsafeVolatileSenderSequence: true`. This
restored value is only an in-memory starting point; after using it, persist and
restore the next unused value again before any restart. Never restore an old or
guessed value. The receiver
replay window is independent of sender sequence persistence. To preserve it
across receiver restarts, configure a `ReplayWindowStore` on `ContextConfig`.
`NewContext` requires either this store or the explicit
`AcceptReplayStateLoss: true` opt-in. The opt-in permits an in-memory replay
window only; after a restart, recorded requests may be accepted again. An
ordinary response is protected with the nonce of its request, so answering such
a request again with another response would reuse an AEAD nonce, which reveals
the difference of the two responses. To prevent that, a response can have a
sender Partial IV of its own, which costs one sender sequence number and a few
bytes per response:

- With a `SenderSequenceStore`, and neither a `ReplayWindowStore` nor
  `RequireEchoRecovery`, every response has one.
- An application that restores `SenderSequenceNumber` itself sets
  `FreshResponsePartialIV: true`, also when no number was used yet and it
  restores 0. The restored value has to be above every number used before:
  otherwise the nonces of other responses are reused. Do not count the numbers
  in the application, because the library also protects messages that the
  application does not see, such as each block of a response. Instead, once the
  `Context` is no longer used, call `NextPartialIV` and store the returned value
  plus one, as the call uses up a number. This does not survive a crash; use a
  `SenderSequenceStore` if one may happen. Do not set the field when the sender
  sequence starts over after a restart.
- Otherwise, the nonce of a request accepted again is reused.

Use the opt-in
only when that loss is an intentional deployment choice, such as a transient
example. Production receivers should use a durable replay store or follow the
RFC recovery procedure rather than silently accepting state loss.
For deployments recovering a receiver with volatile replay state, configure
`RequireEchoRecovery: true` on the replacement `Context`. When a request
authenticates but has no valid Inner Echo while recovery is pending, the
context returns an OSCORE-protected 4.01 response with a fresh server Partial
IV and an authenticated Inner Echo option, subject to the challenge budget.
Requests that fail authentication do not receive this challenge. The peer must
create a new OSCORE request containing that Echo option inside the protected
request; retransmitting
the old request or adding Echo outside the OSCORE protection does not recover
the context. The first valid response to the challenge seeds the replay window
conservatively, rejecting every sequence up to and including the recovery
request, and newer requests that were answered with a challenge. A newer
request that got no challenge, as the budget was used up, is not rejected by
this and can still be accepted once. Challenges are random and specific to each
`Context`. In a one-second window, a context sends at most eight new challenge
responses per peer (address and port), and 16 to all of them together, not
counting the first one of each peer. So requests that someone else recorded and
sends again from other addresses do not keep the legitimate peer from getting a
challenge; only ones that carry its own address and port use up its eight. A
context counts up to 1024 peers at once; above that, a new one shares the 16. Each
new challenge uses a sender sequence number, so in the worst case these are about
1040 per second, which needs that many different requests from as many addresses or
ports. A copy of a request that was challenged gets the same challenge again,
which is not counted. A request that is too old for the replay window, compared
to the newest one that needed a challenge, gets none. After successful
recovery the Echo value may be reused on a fresh, authenticated request; normal
Partial IV replay checks still reject a repeated request. This mode is mutually exclusive with
`ReplayWindowStore`; after another restart, it must be enabled again if the
replay state remains volatile. Echo recovery does not make volatile replay
state durable, so use persistent replay storage where practical. The peer must
preserve its sender sequence across restarts; if sender sequence state was also
lost, establish a fresh security context instead of recovering with Echo.
The required Echo challenge is sent independently of
`options.WithOSCOREErrorResponses()`, which only controls ordinary OSCORE
processing-error responses.
The store must load the state for that recipient context and persist it before
returning success; otherwise the protected request is not accepted. Use one
store per context and coordinate access if multiple receiver processes use
that context. A custom `ReplayWindowStore` that persists every complete
window advance can limit throughput. The file-backed `HighWaterFileStore`
implements the optional `ReplayWindowHighWaterStore` and instead persists one
exclusive cutoff per 256 accepted sequence advances by default. Configure a
different margin with `oscorestore.WithReplayHighWaterMargin` (1..1024). A
smaller margin increases durable-write/fsync frequency but reduces the number of
legitimate, previously unseen requests rejected after restart; a larger margin
reduces writes while increasing that rejection range. The margin is a sequence-
number range, not a count of lost requests: after a high-water write, normally up to
`margin-1` subsequent sequence values can be below the persisted cutoff and
rejected after a crash, even if those values had not reached the receiver.
`Context.ReplayMessagesRejectedBelowCutoff()` exposes a counter for messages
rejected below the cutoff loaded at context creation; server applications can
sample it as a metric to observe this availability tradeoff. Omitting a replay
store avoids that write cost but loses replay state after restart; do not
continue using that context without restoring replay protection. Follow RFC
8613 Appendix B.1.2 recovery (for example, Echo) or establish a fresh security
context.
With `oscorestore.WithReplayHighWaterMargin(1)`, each accepted request costs
about ten fsync-class operations to persist the replay cutoff.

A peer may skip Partial IVs: it takes them from the same sequence for its
notifications, for example. If it skips many, each of its requests can need a new
cutoff, and over UDP each write stops the server from reading the datagrams of all
peers meanwhile. No request is refused for that. Instead, a context has a budget of
eight writes at once and five per second, and each write beyond it doubles the
distance to the cutoff, which starts at the margin. So the distance grows to about
the sequence numbers that the peer uses in half a second, and a restart can reject
that many instead of `margin-1`. It is never more than 2^32, and it goes back to
the margin step by step while the budget is full. Writes that come after at least
half a margin of accepted requests are not limited, so a peer that does not skip
keeps the configured margin.

In the worst case, a peer that always skips as far as it can causes about ten
writes per second over time, some hundred more once until its sequence numbers are
used up, and one for each half margin of accepted requests. With margins 1 and 2
the last means one for each request, so do not use them with peers that you do not
trust. The budget does not apply to a store that does not implement
`ReplayWindowHighWaterStore`, as it persists each request anyway.

The `net/oscore/store` package provides `HighWaterFileStore`, which durably
reserves sender sequence windows of 256 values and atomically persists one
exclusive receiver replay cutoff per configured margin (256 by default).
Margins from 1 through 1024 are supported. After restart,
every sequence below the cutoff is treated as replay, including requests that
may not have arrived before shutdown; this intentionally trades availability
for fewer durable writes. Use only one active receiver `Context` for this
store. A type that wraps the store must also forward
`ReplayWindowHighWaterStore` and `ReplayWindowHighWaterMarginProvider`, for
example by embedding `*HighWaterFileStore`. With a wrapper that has only `Load`
and `Save`, `NewContext` fails as soon as a cutoff has been persisted.
The replay cutoff has a matching guard and a pending transaction record;
startup completes an interrupted pair update before loading or saving the
cutoff. Deletion of either individual cutoff/guard file or an invalid
transaction fails closed. Deleting or rolling back both replay files together,
including rolling back the whole directory, cannot be detected without an
external monotonic trust anchor. To explicitly reset
replay state while replacing a security context, first stop all users of the
store and call `HighWaterFileStore.ResetReplayState()`. Do not reset and reuse
the same OSCORE keys, because previously accepted requests could then be
replayed. Sender reservations use a rollback guard and pending transaction so
startup can finish an interrupted reservation while consuming its entire
reserved window. Missing individual sender-state files, corrupt files, and
mismatched files are rejected. User-specified directory symlinks are rejected
by default on Unix-like and Windows platforms. On platforms using the fallback
filesystem validation, symlink components are not inspected; provision and
protect the entire store path and its ancestors against untrusted modification.
On macOS, the system `/var` alias and sticky `/tmp` alias are
accepted. On Unix-like systems, `WithAllowedSymlinks` can permit specific
directory components when their resolved targets are owned by the current user
or root and are not group- or world-writable. A listed symlink that is missing
from the store path is an error; no directory is created in its place. In a
Linux user namespace, all users and groups without a mapping share one overflow
ID, so for a process that runs with that user or group these checks cannot tell
it from other unmapped ones: map its IDs to others, or keep the store below
directories that only root and the application can write. On Unix-like systems,
a store is also rejected when other users can open its lock files. A file system
that ignores `chmod`, such as vfat, must therefore be mounted with a private
mask, such as `umask=0077`. Windows rejects all reparse points. For Windows
filesystem operations, each path ancestor is opened without
delete sharing and its ACL is checked while state files, lock files, temporary
files, and renames are accessed. This blocks path-component replacement by
untrusted principals during an operation. Trusted administrators and the
store-owning account remain trusted and can alter the directory between
operations; deployments must protect those accounts and the directory ACL.

```go
import (
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	oscorestore "github.com/plgd-dev/go-coap/v3/net/oscore/store"
)

state, err := oscorestore.NewHighWaterFileStore(
	"/var/lib/myapp/oscore",
	"peer-17",
	oscorestore.WithReplayHighWaterMargin(16),
)
if err != nil {
	return err
}
ctx, err := oscore.NewContext(oscore.ContextConfig{
	MasterSecret:        masterSecret,
	SenderID:            senderID,
	RecipientID:         recipientID,
	SenderSequenceStore: state,
	ReplayWindowStore:   state,
})
```

Use the same stable store ID when recreating the same local OSCORE context and
a different ID for each distinct context. The store creates files with
restrictive permissions and atomically syncs updates. On Unix it coordinates
multiple processes with file locks, and opening a store syncs the directories
that lead to it, also those of allowed symlinks. A directory that the process
may not read, or whose file system cannot sync directories, is skipped, so
whatever creates an entry in it must make the entry durable before the store is
used. Windows also uses an OS file lock.
On platforms without process locks, construction fails unless the caller
explicitly passes `oscorestore.WithSingleProcessOnly()` and guarantees that no
other process accesses the directory; those platforms cannot sync directory
metadata. FAT cannot replace a file atomically, so a power loss during an update
may leave a store that does not open: prefer a journaling file system. On
Windows, the store
rejects reparse points and checks directory and state-file ownership and ACLs.
The trusted-principal policy allows write-capable allow ACEs only for the
current process account, SYSTEM, and Administrators; the directory owner must
also be one of those principals. Arbitrary local or foreign account grants are
rejected. The store creates its files with an ACL for these principals only,
whatever the directory passes on, and restricts files that others can read when
it opens them. Keep the directory
writable only by the trusted application account. The store does not persist
master secrets or encrypt state at rest. It detects sender-state
corruption, missing individual sender-state files, and mismatches caused by
individual sender-state file rollback. Restoring matching older sender-state and
guard files can reuse Partial IVs under the same key. Rolling back the complete
directory, including both sender files or both replay files, is also
undetectable. Detecting either rollback requires an external monotonic trust
anchor outside the store directory. Reserved but unused sender values are
intentionally skipped after restart. Applications can implement
`SenderSequenceStore` and
`ReplayWindowHighWaterStore` for a database or remote transactional store.

## Minimal forward proxy

The `net/oscore/proxy` package provides a basic `mux.Handler` and a
transport-neutral `RoundTripper` interface for one-request/one-response
forwarding. A proxy does not need the OSCORE context: it routes using the
outer authority and forwards the OSCORE option and ciphertext unchanged. The
origin server performs OSCORE verification and decryption.

On the OSCORE client, provide the full target URI only as a `Proxy-Uri` option.
`Context.ProtectRequest` follows RFC 8613 by moving the URI path and query into
the encrypted inner message and retaining only the scheme and authority in the
outer `Proxy-Uri`. Do not combine `Proxy-Uri` with separate `Uri-*` options.
For example, build a GET with an empty path and a Proxy-Uri option, then send it
with `Do`:

```go
import (
	"github.com/plgd-dev/go-coap/v3/message"
)

req, err := cc.NewGetRequest(ctx, "", message.Option{
	ID:    message.ProxyURI,
	Value: []byte("coap://origin.example/sensors/temp"),
})
if err != nil {
	return err
}
defer cc.ReleaseMessage(req)
resp, err := cc.Do(req)
if err != nil {
	return err
}
defer cc.ReleaseMessage(resp)
```

Configure the proxy with a `RoundTripper` for the target transport and an
explicit allowlist `AllowTarget` policy. The policy receives the request
context and parsed destination; a nil policy rejects all forwarding. Do not
expose an unrestricted proxy, since arbitrary targets can create an SSRF path.
If hostnames are allowed, resolve them in the policy and pin the selected IP in
the `RoundTripper`; validating one DNS answer and dialing a later answer permits
DNS rebinding. `AllowPublicIPLiteralTarget` accepts only literal public IP
addresses on ports 5683 and 5684. Use
`AllowPublicIPLiteralTargetWithPorts` to configure the port allowlist. Both
helpers reject private/special-use ranges, including IPv4-mapped forms,
well-known and local-use NAT64 prefixes, documentation prefixes,
IPv4/IPv6 benchmarking ranges, IETF protocol assignments, and IPv6 addresses
outside `2000::/3`. This helper is not a substitute for an
application-specific allowlist. An optional `RateLimit` hook can reject
authorized requests before the round trip; rejection maps to 4.29 Too Many
Requests. The forwarder invokes `Forwarder.OnError` for errors; when it is nil,
the package does not log. Applications can use the callback with their own
logging framework.
The round tripper receives the context, parsed target, and a copied
CoAP message whose OSCORE option and ciphertext are unchanged. It should use a
fresh connection per request unless it safely handles token collisions.
Register `Forwarder.ServeCOAP` as a mux handler, for example as the router's
default handler. The errors of the forwarder have no payload, except for the proxy
identifier in 5.08 Hop Limit Reached.

This minimal path does not implement caching, Observe subscriptions, blockwise
session management, proxy authentication, or cross-protocol HTTP forwarding.
Applications are responsible for DNS/IP allowlisting, transport security,
timeouts, and response-size limits.

## Supported scope and limitations

- HKDF-SHA-256 and AES-CCM-16-64-128, AES-CCM-16-64-256,
  AES-CCM-16-128-128, and AES-CCM-16-128-256. The default remains
  AES-CCM-16-64-128.
- UDP, DTLS, TCP, and TLS transports.
- Decrypted inner messages store at most 1,024 options
  (`message.MaxDecodedOptions`), the same library limit as for outer messages.
  The limit applies per decode: after unprotecting, the outer Class U options
  are merged with the inner options, so the handler can see up to twice that
  many options. An inner message over the limit fails with
  `ErrInvalidInnerMessage` wrapping `message.ErrTooManyOptions`; like other
  OSCORE processing failures of a request it maps to 4.00, sent unprotected
  only when `options.WithOSCOREErrorResponses()` is enabled.
- TCP non-Observe OSCORE exchanges are removed when their request consumer
  (`Do`) returns, is canceled, or times out. Standalone protected writes expire
  after 247 seconds by default; configure `options.WithOSCOREExchangeTimeout`
  to change that backstop. Observe exchanges remain available for the
  observation lifetime while a live Observe consumer owns them. A live `Do`
  request likewise retains its exchange until it returns, is canceled, or
  times out. This also applies to the first response to an Observe request.
  This is a local exchange-retention policy, not an RFC-defined TCP
  lifetime. Canceling an Observe registration with no deregistration request
  in flight removes the requirement of a protected response immediately, but
  retains its exchange, for responses still in flight, until it expires after
  247 seconds by default, or after `options.WithOSCOREExchangeTimeout`. If
  deregistration is in flight, the exchange is retained until its response
  arrives or the timeout expires.
  A protected response that answers no request in flight anymore, e.g. one to
  the deregistration after `Cancel` returned, or one to a `Do`, or to a
  block-wise continuation for it, that is handled after that `Do` returned,
  goes to the handler of the connection as received: block-wise transfer does
  not pair it with a later request that reuses the token, so a Block2 block
  arrives alone, and its remaining blocks are not fetched. The same holds for a
  Block2 block that arrives once the deadline of the context of its `Do` has
  passed, even if that `Do` is still to return. The exception is a response to
  an Observe registration sent with `Do`. Its first Block2 block may be reported
  as an error and dropped if it arrives once that deadline has passed. The rest
  of a response with Observe is fetched by block-wise transfer with a token of
  its own: once that `Do` returned, its remaining blocks may still be fetched,
  but the response is dropped.
- Classic Block1/Block2 and Observe flows. Inner Blockwise remains the default.
  Blocks of the final response to an Observe registration and of the response to
  its deregistration, which have the same token, are not combined: while the
  deregistration is in flight, its Block2 response replaces a partly received
  final response, whose later blocks are dropped, or refused if they can no
  longer be verified. Over UDP and DTLS, a response to the deregistration that
  arrives only after the next block of the final response was requested is
  refused instead, and the final response completes the deregistration. This
  holds only for a registration that the server accepted, with a response with
  Observe: a response that refuses a registration not accepted yet, such as a
  refresh of it, never completes a deregistration. If the first block of the
  final response was handled before the deregistration is sent, but the next one
  is not requested yet, it is not requested anymore. If that deregistration was
  sent with `Do` and fails, the final response is lost and the observation stays
  registered at the client, so cancel it again. UDP
  and DTLS also support opt-in Outer Blockwise fragmentation and reassembly with
  `options.WithOSCOREOuterBlockwise()`. Its blocks are verified only once they
  are reassembled, so blocks of these two responses may still be combined: the
  result then fails verification and is not delivered, and the deregistration
  may fail.
  Reassembled payloads
  default to a 65,536-byte limit. Configure a different cap with
  `options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(size)`; a size
  of zero selects the default. For responses,
  `options.WithBlockwiseMaxReceiveResponseBodySize` (16 MiB by default)
  applies too, and the lower limit wins, so raise both to receive larger
  protected responses. A protected response block over the limit is
  reported to the error handler and dropped, as it is verified only once
  reassembled, and the request waits until its context ends. The cap applies
  only to messages carrying the OSCORE option; plaintext Blockwise transfers
  are unaffected. The existing
  Block1 body-size limit remains independent, and the stricter cap applies to
  Block1 uploads. Protected client requests exceeding the cap are rejected
  locally. UDP/DTLS endpoints replace a protected response that is over the cap
  or too large for the cipher with a protected 4.13 response, and one that
  cannot be protected for another reason with a protected 5.00 response. No
  error response is sent if the No-Response option of the request suppresses it,
  or if the error cannot be protected either; a Confirmable request still gets an
  Empty ACK. Proxies reject oversized protected responses
  locally because they cannot create a protected error response. The option
  does not automatically fall back to Inner Blockwise when an Outer
  reassembled payload would exceed the cap; this is a documented deviation
  from RFC 8613's SHOULD to use Inner Blockwise for such messages. Inner and
  Outer Blockwise are not combined either: a request that comes with outer Block
  options and is one block of an Inner Blockwise or Q-Block transfer gets a
  protected 4.02 response, as one with an unrecognized critical option does. A
  non-confirmable request, or one whose No-Response option suppresses 4.xx, gets
  no 4.02. A POST, PUT, FETCH, PATCH or iPATCH request that only asks for a later
  Block2 block gets a 4.08 response instead. A response that is one block of an
  Inner Block2 transfer is refused, which ends the request with an error. A
  refused notification does not end its observation; a confirmable one is still
  acknowledged. The option requires Blockwise to be enabled and OSCORE
  processing or proxy mode.
  Observe notifications use fresh Partial IVs; stale or duplicate
  notifications are rejected. A protected Q-Block2 Observe transfer accepts
  unique fragment Partial IVs out of arrival order while rejecting duplicates;
  representation freshness remains ordered by authenticated sequence. Once a
  representation is assembled, its fragment replay entries are released and
  its highest authenticated Partial IV remains as a high-water mark. The
  number of fragments tracked before completion defaults to 327,680 and can be
  configured with `ContextConfig.QBlock2ObserveWindowSize` (maximum 1<<20);
  exceeding the limit fails closed. A Q-Block request without Observe
  remembers at most 64 response Partial IVs: the lowest one and the 63 highest
  ones. A response whose Partial IV lies among those no longer remembered is
  rejected as a replay and is recovered in the same way as a lost payload.
- No-Response suppression is preserved for protected requests over UDP, DTLS,
  TCP, and TLS; the application processes each request while the suppressed
  response is not sent.
- Receiver replay-state policy is explicit: use `ReplayWindowStore` for
  durable persistence or set `AcceptReplayStateLoss` to opt into volatile
  replay state, with a `SenderSequenceStore` or `FreshResponsePartialIV` so that
  no response nonce is reused; storage durability and coordination are application
  responsibilities.
- Sender sequence policy is explicit: use `SenderSequenceStore` for durable
  reservations or set `UnsafeVolatileSenderSequence` for development-only,
  in-memory sender state. The package does not log when volatile sequence state
  is enabled; restarting with the same sender key can reuse Partial IVs and
  AEAD nonces (RFC 8613 Appendix B.2).
- Q-Block1 uploads and Q-Block2 downloads over OSCORE-protected UDP and DTLS.
  Q-Block options are encrypted as Class E options. Q-Block is a datagram
  protocol (RFC 9177); TCP/TLS use reliable-transport Blockwise instead.
  UDP integration tests cover protected Q-Block2 Observe fragment loss,
  recovery, reordering, and duplication.
  A Q-Block transfer does not reassemble responses that a proxy splits in
  Outer Blockwise blocks: a block of one cannot be verified alone and is
  dropped, so the request ends with its context.
- Pre-established unicast contexts only. Group OSCORE, automatic context
  establishment (including EDHOC), and multicast OSCORE are unsupported. The
  `net/oscore/proxy` package provides only the minimal forwarding scope above;
  the surrounding UDP/DTLS Blockwise transport handles Outer Blockwise
  fragments. A `RoundTripper` forwarding large envelopes must likewise use a
  Blockwise-enabled transport; the package is not a full-featured CoAP proxy.
- Sender sequence and optional receiver replay-state persistence are provided
  by the application; safe operation depends on the stores' atomicity and
  durability.

Do not interpret the supported feature list as a claim of complete RFC
conformance. See the [RFC audit](oscore-rfc-audit.md) for known gaps and
verification status.

## Tests and interoperability

Run the OSCORE core, file store, and transport tests with:

```sh
go test ./net/oscore/... ./udp/client ./udp ./tcp ./dtls
```

The OSCORE libcoap tests require a libcoap build with OSCORE enabled. The
dedicated CI and OSS scanner jobs build a pinned libcoap and set the required
flag so missing tools or OSCORE support fail instead of silently skipping:

```sh
GOCOAP_REQUIRE_LIBCOAP_OSCORE=1 \
LIBCOAP_QBLOCK_REQUIRED=1 \
LIBCOAP_QBLOCK_MODE=enabled \
  go test ./udp/client -run 'TestLibCoAP(Server|Client).*OSCORE' -count=1
```

Without that flag, local libcoap interoperability tests skip when the required
OSCORE-enabled binaries are not available. The interoperability credentials are
public and loopback-only; do not reuse them in applications.

The pinned libcoap server test covers a multi-block Q-Block1 upload and
single-block Q-Block2 response. Its multi-block Q-Block2 echo response is not
used because it does not interoperate: at least one response lacks OSCORE
protection, which go-coap correctly rejects. A multi-block OSCORE-protected
Q-Block2 response is covered in the reverse direction, from go-coap to the
libcoap client.
