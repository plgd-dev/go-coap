package edhoc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/subtle"
	"errors"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/suites"
)

// handshake is the protocol state shared by the Initiator and the Responder.
type handshake struct {
	cfg   *Config
	suite *suites.Suite

	eph     *ecdh.PrivateKey // X or Y
	peerEph *ecdh.PublicKey  // G_Y or G_X
	cI, cR  []byte

	message1 []byte
	th2      []byte
	th3      []byte
	th4      []byte
	prk2e    []byte
	prk3e2m  []byte
	prk4e3m  []byte

	peer Credential

	// closed is set by Close, which a callback may call.
	closed bool
}

// erase drops all keying material, once the session has failed, message_4
// has been sent or received, or Close has been called.
func (h *handshake) erase() {
	for _, k := range [][]byte{h.prk2e, h.prk3e2m, h.prk4e3m} {
		clear(k)
	}
	h.eph, h.prk2e, h.prk3e2m, h.prk4e3m = nil, nil, nil, nil
}

// eraseAfterMessage2 drops PRK_2e, and the ephemeral key unless message_3 needs
// it (RFC 9528, Section 9.8). PRK_3e2m is PRK_2e when the Responder signs.
func (h *handshake) eraseAfterMessage2(keepEphemeral bool) {
	if !h.cfg.Method.responderSigns() {
		clear(h.prk2e)
	}
	h.prk2e = nil
	if !keepEphemeral {
		h.eph = nil
	}
}

// eraseBeforeMessage4 drops the keying material that message_4 does not need.
// PRK_3e2m and PRK_2e may share memory with PRK_4e3m, which is kept.
func (h *handshake) eraseBeforeMessage4() {
	for _, k := range [][]byte{h.prk2e, h.prk3e2m} {
		if len(k) > 0 && len(h.prk4e3m) > 0 && &k[0] == &h.prk4e3m[0] {
			continue
		}
		clear(k)
	}
	h.eph, h.prk2e, h.prk3e2m = nil, nil, nil
}

// ephemeral returns this side's ephemeral key, generating it on first use.
func (h *handshake) ephemeral() (*ecdh.PrivateKey, error) {
	if h.eph == nil {
		k, err := h.suite.GenerateKey()
		if err != nil {
			return nil, err
		}
		h.eph = k
	}
	return h.eph, nil
}

// staticKey returns this side's static DH key. Config.check has made sure it
// is on the curve of every configured suite.
func (h *handshake) staticKey() DHKey {
	return h.cfg.Key.(DHKey) //nolint:forcetypeassert // Config.check accepts only a DHKey here.
}

// signer returns this side's signature key.
func (h *handshake) signer() crypto.Signer {
	return h.cfg.Key.(crypto.Signer) //nolint:forcetypeassert // Config.check accepts only a crypto.Signer here.
}

// plaintext holds the fields that PLAINTEXT_2 and PLAINTEXT_3 share.
type plaintext struct {
	idCred   IDCred
	sigOrMAC []byte
	ead      []EAD
	eadRaw   []byte
}

// readPlaintext reads ID_CRED_x, Signature_or_MAC_n and EAD_n from
// PLAINTEXT_n, where n is "2" or "3" and x is "R" or "I".
func readPlaintext(d *cbor.Decoder, n, x string) (plaintext, error) {
	var p plaintext
	var err error
	if p.idCred, err = readIDCred(d); err != nil {
		return p, wrapf(err, "malformed PLAINTEXT_%s: ID_CRED_%s", n, x)
	}
	if p.sigOrMAC, err = d.Bytes(); err != nil {
		return p, wrapf(err, "malformed PLAINTEXT_%s: Signature_or_MAC_%s", n, n)
	}
	if p.ead, p.eadRaw, err = readEAD(d); err != nil {
		return p, wrapf(err, "malformed PLAINTEXT_%s: EAD_%s", n, n)
	}
	return p, nil
}

// staticDH computes the shared secret named name from this side's ephemeral
// key and the peer's static DH key, which lookupPeer returned.
func staticDH(eph *ecdh.PrivateKey, peerKey crypto.PublicKey, name string) ([]byte, error) {
	s, err := eph.ECDH(peerKey.(*ecdh.PublicKey)) //nolint:forcetypeassert // lookupPeer returns an *ecdh.PublicKey when the peer does not sign.
	if err != nil {
		return nil, wrapf(err, "computing %s", name)
	}
	return s, nil
}

// checkSigOrMAC verifies Signature_or_MAC of message msg: a signature over
// MAC if the peer signs, otherwise MAC itself.
func (h *handshake) checkSigOrMAC(signs bool, peerKey crypto.PublicKey, p plaintext, th, mac []byte, msg string) error {
	if signs {
		if !h.suite.Verify(peerKey, toBeSigned(p.idCred, th, h.peer.Raw, p.eadRaw, mac), p.sigOrMAC) {
			return authFailed(msg+" signature verification failed", nil)
		}
	} else if !macEqual(p.sigOrMAC, mac) {
		return authFailed(msg+" MAC verification failed", nil)
	}
	return nil
}

// staticDH computes the static Diffie-Hellman secret with the application's
// DHKey, which may call Close: the handshake then ends with ErrWrongState
// and the secret is erased.
func (h *handshake) staticDH() ([]byte, error) {
	secret, err := h.staticKey().ECDH(h.peerEph)
	if h.closed {
		clear(secret)
		return nil, ErrWrongState
	}
	return secret, err
}

// sign signs msg with the application's key, which may call Close: the
// handshake then ends with ErrWrongState.
func (h *handshake) sign(msg []byte) ([]byte, error) {
	sig, err := h.suite.Sign(h.signer(), msg)
	if h.closed {
		return nil, ErrWrongState
	}
	return sig, err
}

// lookupPeer asks the application for the peer's credential and returns the
// authentication key in it: a signature key if the peer signs, otherwise a
// static DH key.
func (h *handshake) lookupPeer(ctx context.Context, id IDCred, ead []EAD, ownConnID, peerConnID []byte, peerSigns bool) (crypto.PublicKey, error) {
	cred, err := h.cfg.PeerCredential(ctx, &PeerInfo{
		ID:         id,
		EAD:        cloneEAD(ead),
		ConnID:     bytes.Clone(ownConnID),
		PeerConnID: bytes.Clone(peerConnID),
	})
	if h.closed {
		return nil, ErrWrongState
	}
	if errors.Is(err, ErrUnknownCredential) {
		return nil, &Error{Code: ErrCodeUnknownCredential, Info: "looking up the peer credential", err: err}
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		// Only message_1 may be answered with it (RFC 9528, Section 6.3).
		return nil, appErr.without(ErrCodeWrongSelectedSuite)
	}
	if err != nil {
		return nil, wrapf(err, "looking up the peer credential")
	}
	// Copy the credential so that the application may reuse its buffers once
	// ReadMessage2 or ReadMessage3 has returned. The copies are made here,
	// after the callback, so Config.PeerCredential asks the application to
	// keep them unchanged until then.
	cred.Raw = bytes.Clone(cred.Raw)
	own, err := clonePublicKey(cred.PublicKey)
	if err != nil {
		return nil, wrapf(err, "peer credential has an unusable key")
	}
	cred.PublicKey = own
	if len(cred.Raw) == 0 {
		return nil, failf("peer credential is empty")
	}
	var pub crypto.PublicKey
	var ok bool
	if peerSigns {
		pub, ok = signaturePublicKey(cred.PublicKey, h.suite)
	} else {
		pub, ok = dhPublicKey(cred.PublicKey, h.suite.Curve)
	}
	if !ok {
		return nil, failf("peer credential has no key usable with method %d and cipher suite %d",
			h.cfg.Method, h.suite.ID)
	}
	// The COSE_Key may restrict the key to signatures or to key derivation.
	if err := checkCredentialUsage(cred.Raw, peerSigns, true); err != nil {
		return nil, wrapf(err, "peer credential cannot be used with method %d", h.cfg.Method)
	}
	h.peer = cred
	return pub, nil
}

// derivePRK2e computes TH_2 and PRK_2e (RFC 9528, Sections 4.1.1.1 and
// 5.3.2).
func (h *handshake) derivePRK2e(gY []byte) error {
	h.th2 = th2(h.suite, gY, h.message1)
	gXY, err := h.eph.ECDH(h.peerEph)
	if err != nil {
		return wrapf(err, "computing G_XY")
	}
	defer clear(gXY)
	h.prk2e, err = extract(h.suite, h.th2, gXY)
	return err
}

// derivePRK3e2m computes PRK_3e2m from G_RX (RFC 9528, Section 4.1.1.2) and
// overwrites gRX.
func (h *handshake) derivePRK3e2m(gRX []byte) error {
	defer clear(gRX)
	salt, err := kdf(h.suite, h.prk2e, labelSalt3e2m, h.th2, h.suite.HashLength())
	if err != nil {
		return err
	}
	defer clear(salt)
	h.prk3e2m, err = extract(h.suite, salt, gRX)
	return err
}

// derivePRK4e3m computes PRK_4e3m from G_IY (RFC 9528, Section 4.1.1.3) and
// overwrites gIY.
func (h *handshake) derivePRK4e3m(gIY []byte) error {
	defer clear(gIY)
	salt, err := kdf(h.suite, h.prk3e2m, labelSalt4e3m, h.th3, h.suite.HashLength())
	if err != nil {
		return err
	}
	defer clear(salt)
	h.prk4e3m, err = extract(h.suite, salt, gIY)
	return err
}

// macLength returns the length of MAC_2 or MAC_3: the EDHOC MAC length when
// the sender uses static DH, the hash length when it signs.
func (h *handshake) macLength(signs bool) int {
	if signs {
		return h.suite.HashLength()
	}
	return h.suite.MACLength
}

// mac2 computes MAC_2 with context_2 = << C_R, ID_CRED_R, TH_2, CRED_R,
// ? EAD_2 >>.
func (h *handshake) mac2(idCredR IDCred, credR, ead []byte) ([]byte, error) {
	ctx := cbor.AppendID(nil, h.cR)
	ctx = append(ctx, idCredR.raw...)
	ctx = cbor.AppendBytes(ctx, h.th2)
	ctx = append(ctx, credR...)
	ctx = append(ctx, ead...)
	return kdf(h.suite, h.prk3e2m, labelMAC2, ctx, h.macLength(h.cfg.Method.responderSigns()))
}

// mac3 computes MAC_3 with context_3 = << ID_CRED_I, TH_3, CRED_I, ? EAD_3 >>.
func (h *handshake) mac3(idCredI IDCred, credI, ead []byte) ([]byte, error) {
	ctx := []byte(idCredI.raw)
	ctx = cbor.AppendBytes(ctx, h.th3)
	ctx = append(ctx, credI...)
	ctx = append(ctx, ead...)
	return kdf(h.suite, h.prk4e3m, labelMAC3, ctx, h.macLength(h.cfg.Method.initiatorSigns()))
}

// toBeSigned returns the Sig_structure of the COSE_Sign1 whose signature is
// Signature_or_MAC_2 or Signature_or_MAC_3 (RFC 9528, Sections 5.3.2 and
// 5.4.2):
//
//	[ "Signature1", << ID_CRED_x >>, << TH_x, CRED_x, ? EAD_x >>, MAC_x ]
func toBeSigned(idCred IDCred, th, cred, ead, mac []byte) []byte {
	aad := cbor.AppendBytes(nil, th)
	aad = append(aad, cred...)
	aad = append(aad, ead...)
	b := cbor.AppendArray(nil, 4)
	b = cbor.AppendText(b, "Signature1")
	b = cbor.AppendBytes(b, []byte(idCred.raw))
	b = cbor.AppendBytes(b, aad)
	return cbor.AppendBytes(b, mac)
}

// macEqual compares a received MAC in constant time.
func macEqual(got, want []byte) bool {
	return subtle.ConstantTimeCompare(got, want) == 1
}

// encrypt0 seals or opens PLAINTEXT_3 or PLAINTEXT_4 as a COSE_Encrypt0 with
// an empty protected header and TH as external_aad (RFC 9528, Sections 5.4.2
// and 5.5.2).
func (h *handshake) encrypt0(seal bool, prk []byte, keyLabel, ivLabel int, th, in []byte) ([]byte, error) {
	key, err := kdf(h.suite, prk, keyLabel, th, h.suite.KeySize)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	iv, err := kdf(h.suite, prk, ivLabel, th, h.suite.NonceSize)
	if err != nil {
		return nil, err
	}
	defer clear(iv)
	aead, err := h.suite.AEAD(key)
	if err != nil {
		return nil, err
	}
	if seal && len(in) > h.suite.MaxPlaintextSize() {
		return nil, failf("plaintext is too long for the EDHOC AEAD algorithm")
	}
	// Enc_structure = [ "Encrypt0", h'', TH ]
	aad := cbor.AppendArray(nil, 3)
	aad = cbor.AppendText(aad, "Encrypt0")
	aad = cbor.AppendBytes(aad, nil)
	aad = cbor.AppendBytes(aad, th)
	if seal {
		return aead.Seal(nil, iv, in, aad), nil
	}
	return aead.Open(nil, iv, in, aad)
}

// readCiphertext decodes message_2, message_3 or message_4: a single byte
// string.
func readCiphertext(msg []byte, name string) ([]byte, error) {
	d := cbor.NewDecoder(msg)
	ct, err := d.Bytes()
	if err != nil {
		return nil, wrapf(err, "malformed %s", name)
	}
	if !d.Done() {
		return nil, failf("malformed %s: trailing data", name)
	}
	return ct, nil
}

// finish computes PRK_out and returns the session.
func (h *handshake) finish(initiator bool) (*Session, error) {
	prkOut, err := kdf(h.suite, h.prk4e3m, labelPRKOut, h.th4, h.suite.HashLength())
	if err != nil {
		return nil, err
	}
	s := &Session{
		suite:     h.suite,
		initiator: initiator,
		cI:        h.cI,
		cR:        h.cR,
		peer:      h.peer,
	}
	if err := s.setPRKOut(prkOut); err != nil {
		clear(prkOut)
		return nil, err
	}
	h.eraseBeforeMessage4()
	return s, nil
}
