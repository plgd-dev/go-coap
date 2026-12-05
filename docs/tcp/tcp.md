# CoAP over TCP and TLS

See the [simple server](../../examples/simple/server/main.go) and
[client](../../examples/simple/client/main.go) examples.

## Protocol diagnostics

TCP and TLS clients and servers accept `options.WithDebug` for API consistency,
but currently ignore it and do not emit protocol diagnostics.

## Incoming option limits

The shared message decoder accepts at most 1,024 options per message on TCP,
TLS, UDP, and DTLS. Messages exceeding this limit are rejected as malformed.

## Server handshake limits

TCP-TLS servers allow at most 1,024 concurrent handshakes by default, with a
30-second handshake timeout. At the limit, the oldest pending handshake is
canceled and its connection starts closing. A new handshake is admitted when
any pending handshake releases a slot; the evicted handshake remains counted
until its cleanup finishes.

`options.WithMaxPendingHandshakes` and `options.WithHandshakeTimeout` configure
these settings; a zero limit removes the bound and a nonpositive timeout
disables the timeout. Unlimited handshakes can exhaust server resources.
Evicted handshakes and failures other than cancellation or closed-connection
errors are reported through the configured error callback with
`handshake failed`.

TCP-TLS completes the handshake before creating the CoAP session and calling
`OnNewConn`. Plain TCP is unaffected. A sustained flood can still prevent slow
handshakes from completing; large fleets may need a higher limit for
simultaneous reconnects.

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
