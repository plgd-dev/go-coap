package coap_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	edhoccoap "github.com/plgd-dev/go-coap/v3/net/edhoc/coap"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
)

// exampleParty returns an EDHOC configuration with a new static DH key and
// raw public key credential, and the credential.
func exampleParty(kid byte) (*edhoc.Config, edhoc.Credential) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	cred, err := edhoc.NewCCS("", []byte{kid}, key.PublicKey())
	if err != nil {
		log.Fatal(err)
	}
	return &edhoc.Config{
		Method:     edhoc.MethodStaticStatic,
		Suites:     []edhoc.Suite{edhoc.Suite2},
		Credential: cred,
		Key:        key,
	}, cred
}

// trust makes cfg accept only the peer credential cred.
func trust(cfg *edhoc.Config, cred edhoc.Credential) {
	cfg.PeerCredential = func(_ context.Context, p *edhoc.PeerInfo) (edhoc.Credential, error) {
		if _, ok := p.ID.KeyID(); !ok {
			return edhoc.Credential{}, errors.New("only credentials identified by kid are supported")
		}
		if !p.ID.Equal(cred.ID) {
			return edhoc.Credential{}, edhoc.ErrUnknownCredential
		}
		return cred, nil
	}
}

// A server and a client that start with no shared keys run EDHOC over UDP
// and then exchange an OSCORE-protected request.
func Example() {
	serverConfig, serverCred := exampleParty(0x02)
	clientConfig, clientCred := exampleParty(0x01)
	trust(serverConfig, clientCred)
	trust(clientConfig, serverCred)

	// Server: the Responder answers at /.well-known/edhoc, which the
	// processor lets through without OSCORE, and its hook accepts message_3
	// combined with the first OSCORE request.
	responder, err := edhoccoap.NewResponder(edhoccoap.ResponderConfig{
		Config:           serverConfig,
		MaxHandshakes:    64,
		HandshakeTimeout: time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist:     oscore.IsWellKnownEDHOC,
		IncomingRequestHook:    responder.IncomingRequestHook,
		SessionContextLimit:    1000,
		SessionContextLifetime: time.Hour,
	})
	if err != nil {
		log.Fatal(err)
	}
	router := mux.NewRouter()
	if err = router.Handle(edhoccoap.Path, responder.Handler(serverProcessor)); err != nil {
		log.Fatal(err)
	}
	router.HandleFunc("/hello", func(w mux.ResponseWriter, r *mux.Message) {
		info, _ := oscore.RequestInfoFromContext(r.Context())
		reply := fmt.Sprintf("hello, OSCORE: %v", info.Protected)
		if setErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(reply))); setErr != nil {
			log.Print(setErr)
		}
	})
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	server := udp.NewServer(options.WithMux(router), options.WithOSCORE(serverProcessor))
	go func() {
		if serveErr := server.Serve(listener); serveErr != nil {
			log.Print(serveErr)
		}
	}()
	defer server.Stop()

	// Client: Initiate runs the handshake and adds the OSCORE context to the
	// connection's processor.
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextAllowlist:     oscore.IsWellKnownEDHOC,
		SessionContextLimit:    1,
		SessionContextLifetime: time.Hour,
	})
	if err != nil {
		log.Fatal(err)
	}
	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(clientProcessor))
	if err != nil {
		log.Fatal(err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err = edhoccoap.Initiate(ctx, cc, edhoccoap.InitiatorConfig{
		Config:    clientConfig,
		Processor: clientProcessor,
	}); err != nil {
		log.Fatal(err)
	}

	resp, err := cc.Get(ctx, "/hello")
	if err != nil {
		log.Fatal(err)
	}
	body, err := resp.ReadBody()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(body))
	// Output: hello, OSCORE: true
}
