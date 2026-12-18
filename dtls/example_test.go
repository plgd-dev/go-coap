package dtls_test

import (
	"context"
	"fmt"
	"io"
	"log"
	"time"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/ciphersuite"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/net"
)

func ExampleConn_Get() {
	conn, err := dtls.Dial("pluggedin.cloud:5684", dtls.NewDTLSv4ClientOptions(
		piondtlsv4.WithPSK(func() ([]piondtlsv4.PSK, error) {
			return []piondtlsv4.PSK{{Identity: []byte("Pion DTLS Client"), Key: []byte{0xAB, 0xC1, 0x23}}}, nil
		}, nil),
		piondtlsv4.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
	))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := conn.Get(ctx, "/oic/res")
	if err != nil {
		log.Fatal(err)
	}
	data, err := io.ReadAll(res.Body())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%v", data)
}

// ExampleDial_withPionDTLSv3 uses the deprecated pion/dtls v3 options.
func ExampleDial_withPionDTLSv3() {
	conn, err := dtls.Dial("pluggedin.cloud:5684", dtls.NewDTLSClientOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %q\n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		}),
		piondtls.WithPSKIdentityHint([]byte("Pion DTLS Server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := conn.Get(ctx, "/oic/res")
	if err != nil {
		log.Fatal(err)
	}
	data, err := io.ReadAll(res.Body())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%v", data)
}

func ExampleServer() {
	l, err := net.NewDTLSListener("udp", "0.0.0.0:5683", net.NewDTLSv4ServerOptions(
		piondtlsv4.WithPSK(nil, func(identities [][]byte) (*piondtlsv4.PSK, error) {
			fmt.Printf("Identity: %q\n", identities[0])
			return &piondtlsv4.PSK{Identity: identities[0], Key: []byte{0xAB, 0xC1, 0x23}}, nil
		}),
		piondtlsv4.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
	))
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	s := dtls.NewServer()
	defer s.Stop()
	log.Fatal(s.Serve(l))
}

// ExampleNewDTLSListener_withPionDTLSv3 uses the deprecated pion/dtls v3
// options.
func ExampleNewDTLSListener_withPionDTLSv3() {
	l, err := net.NewDTLSListener("udp", "0.0.0.0:5683", net.NewDTLSServerOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %q\n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		}),
		piondtls.WithPSKIdentityHint([]byte("Pion DTLS Server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	))
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	s := dtls.NewServer()
	defer s.Stop()
	log.Fatal(s.Serve(l))
}
