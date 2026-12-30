// Package coap runs EDHOC over CoAP (RFC 9528, Appendix A.2) and turns each
// completed session into an OSCORE session context (RFC 9528, Appendix A.1).
//
// The Responder side is a Responder: its Handler answers EDHOC messages at
// /.well-known/edhoc on the application's mux.Router, and its
// IncomingRequestHook accepts message_3 combined with the first OSCORE
// request (RFC 9668). The Initiator side is Initiate, which runs a handshake
// over any client that can send a POST, such as a UDP or TCP client
// connection, and with InitiatorConfig.Combined leaves message_3 to the first
// OSCORE request.
//
// Both sides add the context with oscore.Processor.AddSessionContext, so the
// processor needs SessionContextLimit and SessionContextLifetime, and
// oscore.IsWellKnownEDHOC as its PlaintextAllowlist, which lets the EDHOC
// messages through without OSCORE.
package coap

import (
	"context"
	"crypto"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/net/edhoc"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// Path is the path of the EDHOC resource (RFC 9528, Section 10.10).
const Path = "/.well-known/edhoc"

// connIDLength is the length of a generated connection identifier. It is the
// shortest that makes a collision with another live session unlikely, and
// fits the OSCORE Sender ID of every suite (at most 6 bytes for AEADs with a
// 12-byte nonce).
const connIDLength = 4

// newConnID returns a random connection identifier.
func newConnID() ([]byte, error) {
	id := make([]byte, connIDLength)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return id, nil
}

// hkdfHashes maps the COSE identifiers of the application hash algorithms of
// the EDHOC cipher suites to the HKDF hashes of net/oscore.
var hkdfHashes = map[int]crypto.Hash{
	-16: crypto.SHA256,
	-43: crypto.SHA384,
	-44: crypto.SHA512,
}

// addSessionContext derives the OSCORE context of session, adds it to
// processor as a session context, with message3 as its pending EDHOC
// message_3 if set, and passes it to established, if set. It closes session.
func addSessionContext(
	ctx context.Context,
	processor *oscore.Processor,
	session *edhoc.Session,
	message3 []byte,
	established func(context.Context, *edhoc.Session, *oscore.Context),
) (*oscore.Context, error) {
	defer session.Close()
	params, err := session.OSCORE()
	if err != nil {
		return nil, err
	}
	defer clear(params.MasterSecret)
	defer clear(params.MasterSalt)
	hash, ok := hkdfHashes[params.HashAlg]
	if !ok || params.AEADAlg <= 0 {
		return nil, fmt.Errorf("edhoc: %v has no OSCORE algorithms", session.Suite())
	}
	securityContext, err := processor.AddSessionContext(oscore.ContextConfig{
		Algorithm:     oscore.AEADAlgorithm(params.AEADAlg),
		HKDFHash:      hash,
		MasterSecret:  params.MasterSecret,
		MasterSalt:    params.MasterSalt,
		SenderID:      params.SenderID,
		RecipientID:   params.RecipientID,
		EDHOCMessage3: message3,
	})
	if err != nil {
		return nil, err
	}
	if established != nil {
		established(ctx, session, securityContext)
	}
	return securityContext, nil
}

// errorMessage returns the EDHOC error message for err, or one with ERR_CODE
// 1 and info when err is not an *edhoc.Error. It returns nil when err is an
// error message received from the peer, which is never answered with one
// (RFC 9528, Section 6).
func errorMessage(err error, info string) []byte {
	var peerErr *edhoc.PeerError
	if errors.As(err, &peerErr) {
		return nil
	}
	var e *edhoc.Error
	if errors.As(err, &e) {
		return edhoc.ErrorMessage(e)
	}
	return edhoc.ErrorMessage(&edhoc.Error{Code: edhoc.ErrCodeUnspecified, Info: info})
}

// isErrorMessage reports whether msg, received in place of message_3 or
// message_4, is an EDHOC error message: those messages start with a byte
// string and an error message with an integer (RFC 9528, Section 6). A
// malformed error message is one too.
func isErrorMessage(msg []byte) bool {
	major, ok := cbor.NewDecoder(msg).Major()
	return ok && (major == 0 || major == 1)
}

// checkOSCOREIDLength fails if a connection identifier that suite would turn
// into an OSCORE ID is too long for it.
func checkOSCOREIDLength(suite edhoc.Suite, connID []byte, name string) error {
	if n := suite.MaxOSCOREIDLength(); len(connID) > n {
		return &edhoc.Error{
			Code: edhoc.ErrCodeUnspecified,
			Info: fmt.Sprintf("%s is longer than %d bytes and cannot be an OSCORE ID", name, n),
		}
	}
	return nil
}
