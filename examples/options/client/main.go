package main

import (
	"context"
	"log"
	"os"
	"time"

	piondtls "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/ciphersuite"
	coapdtls "github.com/plgd-dev/go-coap/v3/dtls"
)

func main() {
	co, err := coapdtls.Dial("localhost:5688", coapdtls.NewDTLSv4ClientOptions(
		piondtls.WithPSK(func() ([]piondtls.PSK, error) {
			return []piondtls.PSK{{Identity: []byte("Pion DTLS Client"), Key: []byte{0xAB, 0xC1, 0x23}}}, nil
		}, nil),
		piondtls.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
	))
	if err != nil {
		log.Fatalf("Error dialing: %v", err)
	}
	defer co.Close()

	path := "/a"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := co.Get(ctx, path)
	if err != nil {
		log.Fatalf("Error sending request: %v", err)
	}
	log.Printf("Response payload: %+v", resp)
}
