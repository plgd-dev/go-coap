# CoAP over DTLS

## Options-based API (pion/dtls v3)

> **Deprecation notice:** `*dtls.Config` is [deprecated in pion/dtls v3](https://github.com/pion/dtls) in favour of immutable options-based configurations. Its use in go-coap is consequently deprecated as well and may be removed in a future major version. Migrate to `net.NewDTLSServerOptions` / `dtls.NewDTLSClientOptions` as shown below.

In addition to the legacy `*dtls.Config`, go-coap supports the options-based API
introduced in pion/dtls v3. Both approaches are accepted by the same generic
functions (`ListenAndServeDTLS`, `Dial`, `NewDTLSListener`).

Use `net.NewDTLSServerOptions(...)` / `dtls.NewDTLSClientOptions(...)` to
compose DTLS configurations from individual options:

```go
import (
    coap   "github.com/plgd-dev/go-coap/v3"
    coapnet "github.com/plgd-dev/go-coap/v3/net"
    coapdtls "github.com/plgd-dev/go-coap/v3/dtls"
    piondtls "github.com/pion/dtls/v3"
)

// Server
serverOpts := coapnet.NewDTLSServerOptions(
    piondtls.WithPSK(func(hint []byte) ([]byte, error) {
        return []byte{0xAB, 0xC1, 0x23}, nil
    }),
    piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
)
log.Fatal(coap.ListenAndServeDTLS("udp", ":5688", serverOpts, r))

// Client
clientOpts := coapdtls.NewDTLSClientOptions(
    piondtls.WithPSK(func(hint []byte) ([]byte, error) {
        return []byte{0xAB, 0xC1, 0x23}, nil
    }),
    piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
)
co, err := coapdtls.Dial("localhost:5688", clientOpts)
```

See the [options-based server](../../examples/options/server/) and
[client](../../examples/options/client/) for complete working examples.

## Server handshake limits

DTLS servers allow at most 1,024 concurrent handshakes by default, with a
30-second handshake timeout. At the limit, the oldest pending handshake is
canceled and its connection starts closing. A new handshake is admitted when
any pending handshake releases a slot; the evicted handshake remains counted
until its cleanup finishes.

`options.WithMaxPendingHandshakes` and `options.WithHandshakeTimeout` configure
these settings; a zero limit removes the bound and a nonpositive timeout
disables the timeout. Unlimited handshakes can exhaust server resources.
Evicted handshakes and failures other than cancellation or closed-connection
errors are reported through the configured error callback with
`handshake failed`. A sustained flood can still prevent slow handshakes from
completing; large fleets may need a higher limit for simultaneous reconnects.

## Write deadlines

Server writes use a five-second timeout by default, configurable with
`options.WithServerWriteTimeout`. The value must be positive; `Serve` rejects a
hand-built server `Config` with a zero `WriteTimeout`. The timeout includes
waiting for the connection's write gate.

If cancellation or timeout is handled after the write worker has started but
before its result is available, the connection is made unusable even if the
underlying write has not yet started. If the worker's result is received and
shows that the underlying write never started, it does not itself close the
connection.
Any error reported after the underlying DTLS write starts makes the connection
unusable, even if it reports zero bytes written and regardless of whether the
context can be canceled. When a cancellable write is interrupted, the call
returns without waiting for Pion's underlying write or close to finish; those
operations can remain blocked until the shared UDP socket write completes.
Errors from the asynchronous close are reported through the configured
`options.WithErrors` callback.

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

## Observe and transfers

The default handlers reject unclaimed Confirmable responses, including
notifications for unknown tokens, with an empty Reset. Custom handlers can
handle unsolicited responses themselves.

The UDP server's endpoint message ID cache does not apply to DTLS. A reconnect
establishes a new DTLS session and CoAP connection, so the prior connection's
duplicate-response cache is not retained; this does not imply MID reuse is
generally harmless.

See the [Q-Blockwise](../qblockwise/qblockwise.md) and
[OSCORE](../oscore/oscore.md) guides for configuration and limitations.
