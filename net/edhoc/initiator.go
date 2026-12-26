package edhoc

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
)

type initiatorState int

const (
	initiatorStart initiatorState = iota
	initiatorWroteMessage1
	initiatorReadMessage2
	initiatorWroteMessage3
	initiatorReadMessage4
	initiatorFailed
	initiatorClosed
)

// An Initiator runs the Initiator side of one EDHOC session. Call
// WriteMessage1, ReadMessage2, WriteMessage3 and, if the application uses
// it, ReadMessage4, in that order. After any error the session is over and
// every later call fails. An EAD item with a label that cannot be encoded
// is the exception: the Write method that rejects it changes nothing and can
// be called again.
//
// An Initiator is not safe for concurrent use.
type Initiator struct {
	h       handshake
	suitesI []Suite
	state   initiatorState
	session *Session
}

// NewInitiator returns an Initiator for a new session. connID is C_I, this
// side's connection identifier. It is also this side's OSCORE Recipient ID, so
// it must differ from that of any other active session using the same OSCORE
// endpoint, and Session.OSCORE fails if it is longer than the suite's AEAD
// nonce length minus 6 bytes (RFC 8613, Section 3.3).
//
// The Initiator offers its most preferred suite from cfg.Suites. To start
// again after the Responder rejected that choice, pass the suites from the
// *PeerError as peerSuites; the Initiator then selects its most preferred
// suite among them. peerSuites can also be suites known in advance to be
// supported by the Responder.
func NewInitiator(cfg *Config, connID []byte, peerSuites ...Suite) (*Initiator, error) {
	if err := cfg.check(true); err != nil {
		return nil, err
	}
	i := 0
	if len(peerSuites) > 0 {
		i = slices.IndexFunc(cfg.Suites, func(s Suite) bool {
			return slices.Contains(peerSuites, s)
		})
		if i < 0 {
			return nil, errors.New("edhoc: no cipher suite in common with the Responder")
		}
	}
	if !cfg.keyFits(cfg.Suites[i], cfg.Method.initiatorSigns()) {
		return nil, fmt.Errorf("edhoc: Key cannot be used with %v", cfg.Suites[i])
	}
	suite, _ := suiteByID(cfg.Suites[i])
	return &Initiator{
		h: handshake{
			cfg:   cfg,
			suite: suite,
			cI:    bytes.Clone(connID),
		},
		suitesI: slices.Clone(cfg.Suites[:i+1]),
	}, nil
}

// fail ends the session.
func (i *Initiator) fail(err error) error {
	i.state = initiatorFailed
	i.h.erase()
	if i.session != nil {
		i.session.Close()
	}
	return err
}

// Close erases the handshake's keying material and ends the handshake. Every
// later call fails, except Session, which still returns a session completed
// before Close. An application that does not use message_4 calls Close once
// it has the session; Close has no effect on the Session.
func (i *Initiator) Close() {
	i.h.closed = true
	i.h.erase()
	if i.state != initiatorFailed {
		i.state = initiatorClosed
	}
}

// Suite returns the cipher suite the Initiator selected and offers in
// message_1.
func (i *Initiator) Suite() Suite {
	return i.suitesI[len(i.suitesI)-1]
}

// PeerConnID returns C_R, the Responder's connection identifier, once
// ReadMessage2 has decrypted it, also when ReadMessage2 then failed, or nil.
// When ReadMessage2 failed, C_R may not be authentic.
// A transport that identifies the session by C_R, such as CoAP (RFC 9528,
// Appendix A.2.1), sends an error message for message_2 or message_4 with it.
func (i *Initiator) PeerConnID() []byte {
	return bytes.Clone(i.h.cR)
}

// Session returns the session once WriteMessage3 has succeeded.
func (i *Initiator) Session() (*Session, error) {
	if i.session == nil || i.state == initiatorFailed {
		return nil, ErrWrongState
	}
	return i.session, nil
}
