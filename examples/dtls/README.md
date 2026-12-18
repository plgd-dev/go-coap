# DTLS Examples

This directory contains examples of how to use go-coap with DTLS, based on [pion/dtls/v4](https://github.com/pion/dtls).

## PKI

The `pki` example demonstrates how to use DTLS with Public Key Infrastructure (PKI). The client and server generate their own certificates and use them to authenticate each other.

To run the example:

```bash
# run the server
go run examples/dtls/pki/server/main.go
```

```bash
# run the client
go run examples/dtls/pki/client/main.go
```

## PSK

The `psk` example demonstrates how to use DTLS with a Pre-Shared Key (PSK). The client and server use a pre-shared key to authenticate each other.

To run the example:

```bash
# run the server
go run examples/dtls/psk/server/main.go
```

```bash
# run the client
go run examples/dtls/psk/client/main.go
```

## CID

The `cid` example demonstrates how to use DTLS 1.3 with Connection ID (CID) of pion/dtls/v4. The client and server use a connection ID to identify the connection, which allows the client to move to a different local address without a new handshake. The server accepts the new address only after a return routability check (`piondtls.CIDPathMigrationRRC`, [RFC 9853](https://datatracker.ietf.org/doc/html/rfc9853)); the client validates the new path with `Path.Probe` before it switches to it with `Path.Switch`.

To run the example:

```bash
# run the server
go run examples/dtls/cid/server/main.go
```

```bash
# run the client
go run examples/dtls/cid/client/main.go
```
