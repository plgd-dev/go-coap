package main

import (
	"context"
	"log"
	"net"
	"time"

	piondtls "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/options"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
)

func get(ctx context.Context, co *udpClient.Conn, path string) {
	resp, err := co.Get(ctx, path)
	if err != nil {
		log.Fatalf("Error performing request: %v", err)
	}
	log.Printf("Response payload: %+v", resp)
}

func main() {
	raddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:5688")
	if err != nil {
		log.Fatalf("Error resolving UDP address: %v", err)
	}

	// Create DTLS client with connection IDs. A changed local address is
	// accepted by the server only after a return routability check
	// (RFC 9853). Moving to another local socket requires DTLS 1.3.
	client, err := piondtls.Dial("udp", raddr,
		piondtls.WithPSK(func() ([]piondtls.PSK, error) {
			return []piondtls.PSK{{Identity: []byte("Pion DTLS Client"), Key: []byte{0xAB, 0xC1, 0x23}}}, nil
		}, nil),
		piondtls.WithMinVersion(protocol.Version1_3),
		piondtls.WithMaxVersion(protocol.Version1_3),
		piondtls.WithConnectionID(piondtls.RandomCIDGenerator(8), piondtls.CIDPathMigrationRRC),
	)
	if err != nil {
		log.Fatalf("Error establishing DTLS client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = client.HandshakeContext(ctx); err != nil {
		log.Fatalf("Error performing DTLS handshake: %v", err)
	}
	co := dtls.ClientV4(client, options.WithCloseSocket())
	defer func() {
		_ = co.Close()
		// Wait until the connection, its DTLS association and sockets are closed.
		<-co.Done()
	}()
	get(ctx, co, "/a")
	get(ctx, co, "/b")

	// Move the connection to a new local address, as after a NAT rebinding.
	udpconn, err := net.ListenUDP("udp", nil)
	if err != nil {
		log.Fatalf("Error establishing UDP listener: %v", err)
	}
	path, err := client.AddPath(udpconn)
	if err != nil {
		log.Fatalf("Error adding DTLS path: %v", err)
	}
	// Validate the new path with a return routability check.
	if err = path.Probe(ctx); err != nil {
		log.Fatalf("Error probing DTLS path: %v", err)
	}
	if err = path.Switch(); err != nil {
		log.Fatalf("Error switching DTLS path: %v", err)
	}
	log.Printf("Moved to local address %v", client.LocalAddr())

	// Requests go on without a second handshake.
	get(ctx, co, "/a")
	get(ctx, co, "/b")
}
