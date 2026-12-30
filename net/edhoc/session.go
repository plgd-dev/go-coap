package edhoc

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/suites"
)

// Exporter labels for OSCORE (RFC 9528, Appendix A.1).
const (
	exporterOSCOREMasterSecret = 0
	exporterOSCOREMasterSalt   = 1
)

const labelKeyUpdate = 11

// A Session is the result of a completed EDHOC handshake. Keys for the
// application are derived from it with Exporter or OSCORE.
//
// The Initiator has authenticated the Responder once WriteMessage3
// succeeds, and may then send protected application data, as the combined
// request does (RFC 9668). It should not store the session or its keys
// persistently until it has received message_4 or a message protected with
// a derived key from the Responder, which confirms that the Responder has
// the keys (RFC 9528, Section 5.4.2).
//
// Call Close once the application no longer needs to derive keys from the
// session. A Session is safe for concurrent use.
type Session struct {
	mu          sync.RWMutex
	suite       *suites.Suite
	initiator   bool
	prkOut      []byte
	prkExporter []byte
	cI, cR      []byte
	peer        Credential
}

func (s *Session) setPRKOut(prkOut []byte) error {
	e, err := kdf(s.suite, prkOut, labelPRKExporter, nil, s.suite.HashLength())
	if err != nil {
		return err
	}
	s.prkOut, s.prkExporter = prkOut, e
	return nil
}

// Exporter derives length bytes of keying material for the application
// (EDHOC_Exporter, RFC 9528, Section 4.2.1). The pair of label and context
// must not be used for two different purposes.
func (s *Session) Exporter(label int, context []byte, length int) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.exporter(label, context, length)
}

func (s *Session) exporter(label int, context []byte, length int) ([]byte, error) {
	if s.prkExporter == nil {
		return nil, ErrWrongState
	}
	if label < 0 {
		return nil, errors.New("edhoc: exporter label must not be negative")
	}
	if length < 0 {
		return nil, errors.New("edhoc: exporter length must not be negative")
	}
	return kdf(s.suite, s.prkExporter, label, context, length)
}

// KeyUpdate replaces PRK_out with one derived from it and context
// (EDHOC_KeyUpdate, RFC 9528, Appendix H). Both sides must use the same
// context. Keys exported before the update stay valid until the application
// deletes them, which it should do as soon as they are no longer needed.
func (s *Session) KeyUpdate(context []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prkOut == nil {
		return ErrWrongState
	}
	prkOut, err := kdf(s.suite, s.prkOut, labelKeyUpdate, context, s.suite.HashLength())
	if err != nil {
		return err
	}
	old, oldExporter := s.prkOut, s.prkExporter
	if err := s.setPRKOut(prkOut); err != nil {
		clear(prkOut)
		return err
	}
	clear(old)
	clear(oldExporter)
	return nil
}

// OSCOREParams holds the input parameters for an OSCORE security context
// (RFC 8613, Section 3.2) derived from an EDHOC session.
type OSCOREParams struct {
	MasterSecret []byte
	MasterSalt   []byte
	SenderID     []byte
	RecipientID  []byte
	// AEADAlg is the COSE identifier of the AEAD algorithm, such as 10 for
	// AES-CCM-16-64-128.
	AEADAlg int
	// HashAlg is the COSE identifier of the hash used with HKDF, such as -16
	// for SHA-256.
	HashAlg int
}

// OSCORE returns the OSCORE parameters for this session with the default
// lengths from RFC 9528, Appendix A.1: a Master Secret as long as the
// application AEAD key and an 8-byte Master Salt. Use Exporter with labels 0
// and 1 if the application has agreed on other lengths. It fails if a
// connection identifier is too long to be an OSCORE Sender ID: longer than
// the application AEAD nonce minus 6 bytes (RFC 8613, Section 3.3), which is
// 7 bytes for AES-CCM and 6 for the other algorithms.
func (s *Session) OSCORE() (*OSCOREParams, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.prkExporter == nil {
		return nil, ErrWrongState
	}
	if n := Suite(s.suite.ID).MaxOSCOREIDLength(); len(s.cI) > n || len(s.cR) > n {
		return nil, fmt.Errorf("edhoc: a connection identifier is longer than %d bytes and cannot be an OSCORE ID", n)
	}
	secret, err := s.exporter(exporterOSCOREMasterSecret, nil, s.suite.AppKeySize)
	if err != nil {
		return nil, err
	}
	salt, err := s.exporter(exporterOSCOREMasterSalt, nil, 8)
	if err != nil {
		return nil, err
	}
	c := &OSCOREParams{
		MasterSecret: secret,
		MasterSalt:   salt,
		SenderID:     bytes.Clone(s.cR),
		RecipientID:  bytes.Clone(s.cI),
		AEADAlg:      s.suite.AppAEAD,
		HashAlg:      s.suite.AppHash,
	}
	if !s.initiator {
		c.SenderID, c.RecipientID = c.RecipientID, c.SenderID
	}
	return c, nil
}

// Close erases the session's keying material. Exporter, KeyUpdate and OSCORE
// then return ErrWrongState. Keys already exported are not affected.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.prkOut)
	clear(s.prkExporter)
	s.prkOut, s.prkExporter = nil, nil
}

// Suite returns the selected cipher suite.
func (s *Session) Suite() Suite {
	return Suite(s.suite.ID)
}

// ConnIDs returns the connection identifiers C_I and C_R.
func (s *Session) ConnIDs() (cI, cR []byte) {
	return bytes.Clone(s.cI), bytes.Clone(s.cR)
}

// PeerCredential returns a copy of the credential the peer authenticated
// with. Its PublicKey is shared with the session and must not be changed.
func (s *Session) PeerCredential() Credential {
	c := s.peer
	c.Raw = bytes.Clone(c.Raw)
	return c
}
