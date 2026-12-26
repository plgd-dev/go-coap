package edhoc

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
)

// ccsWithUsage returns a CWT Claims Set for pub whose COSE_Key also has the
// given encoded 'alg' and 'key_ops' values, each left out when nil.
func ccsWithUsage(t testing.TB, kid byte, pub crypto.PublicKey, alg, keyOpsVal []byte) []byte {
	t.Helper()
	return buildCCS(t, kid, pub, alg, keyOpsVal, false)
}

// buildCCS is ccsWithUsage that, if compressed, encodes the y of an EC2 key
// as a sign bit (RFC 9053, Section 7.1.1), which ParseCCS does not decode.
func buildCCS(t testing.TB, kid byte, pub crypto.PublicKey, alg, keyOpsVal []byte, compressed bool) []byte {
	t.Helper()
	kty, crv, x, y, err := coseKeyParams(pub)
	if err != nil {
		t.Fatal(err)
	}
	n := 4
	for _, v := range [][]byte{alg, keyOpsVal, y} {
		if v != nil {
			n++
		}
	}
	b := cbor.AppendMap(nil, 1)
	b = cbor.AppendInt(b, claimCnf)
	b = cbor.AppendMap(b, 1)
	b = cbor.AppendInt(b, cnfCOSEKey)
	b = cbor.AppendMap(b, n)
	b = cbor.AppendInt(b, keyKty)
	b = cbor.AppendInt(b, kty)
	b = cbor.AppendInt(b, keyKID)
	b = cbor.AppendBytes(b, []byte{kid})
	if alg != nil {
		b = cbor.AppendInt(b, keyAlg)
		b = append(b, alg...)
	}
	if keyOpsVal != nil {
		b = cbor.AppendInt(b, keyOps)
		b = append(b, keyOpsVal...)
	}
	b = cbor.AppendInt(b, keyCrv)
	b = cbor.AppendInt(b, crv)
	b = cbor.AppendInt(b, keyX)
	b = cbor.AppendBytes(b, x)
	if y != nil {
		b = cbor.AppendInt(b, keyY)
		if compressed {
			b = append(b, 0xf5) // true
		} else {
			b = cbor.AppendBytes(b, y)
		}
	}
	return b
}

// ops encodes a key_ops array of integer values.
func ops(values ...int64) []byte {
	b := cbor.AppendArray(nil, len(values))
	for _, v := range values {
		b = cbor.AppendInt(b, v)
	}
	return b
}

func mustParseCCS(t testing.TB, ccs []byte) Credential {
	t.Helper()
	c, err := ParseCCS(ccs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCheckCredentialUsage(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p256 := k.PublicKey()
	k384, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384 := k384.PublicKey()
	ed, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	alg := func(v int64) []byte { return cbor.AppendInt(nil, v) }
	text := cbor.AppendText(nil, "custom")
	// Well-formed integers that do not fit in an int64.
	bigUint := []byte{0x1b, 0x80, 0, 0, 0, 0, 0, 0, 0}
	bigNeg := []byte{0x3b, 0x80, 0, 0, 0, 0, 0, 0, 0}
	tests := []struct {
		name        string
		pub         crypto.PublicKey // P-256 if nil
		alg, keyOps []byte
		okOwnSign   bool
		okPeerSign  bool
		okDH        bool
	}{
		{name: "neither", okOwnSign: true, okPeerSign: true, okDH: true},
		{name: "verify", keyOps: ops(opVerify), okOwnSign: true, okPeerSign: true},
		// RFC 9053, Section 2.1: verifying needs "verify".
		{name: "sign", keyOps: ops(opSign), okOwnSign: true},
		{name: "sign and verify", keyOps: ops(opSign, opVerify), okOwnSign: true, okPeerSign: true},
		{name: "deriveKey", keyOps: ops(opDeriveKey), okDH: true},
		{name: "deriveBits", keyOps: ops(opDeriveBits), okDH: true},
		{name: "verify and deriveBits", keyOps: ops(opVerify, opDeriveBits), okOwnSign: true, okPeerSign: true, okDH: true},
		// RFC 9053, Section 6.3.1: an ECDH public key has empty key_ops.
		{name: "empty key_ops", keyOps: ops(), okDH: true},
		{name: "encrypt only", keyOps: ops(3)},
		{name: "text key_ops", keyOps: append(cbor.AppendArray(nil, 1), text...)},
		{name: "ES256", alg: alg(-7), okOwnSign: true, okPeerSign: true},
		{name: "ESP256", alg: alg(-9), okOwnSign: true, okPeerSign: true},
		{name: "ES384 on P-256", alg: alg(-35)},
		{name: "ES512 on P-256", alg: alg(-36)},
		{name: "ES256K on P-256", alg: alg(-47)},
		{name: "EdDSA on P-256", alg: alg(-8)},
		{name: "ES384 on P-384", pub: p384, alg: alg(-35), okOwnSign: true, okPeerSign: true},
		{name: "ES256 on P-384", pub: p384, alg: alg(-7)},
		{name: "EdDSA on Ed25519", pub: ed, alg: alg(-8), okOwnSign: true, okPeerSign: true},
		{name: "Ed25519 on Ed25519", pub: ed, alg: alg(-19), okOwnSign: true, okPeerSign: true},
		{name: "Ed448 on Ed25519", pub: ed, alg: alg(-53)},
		{name: "ES256 on Ed25519", pub: ed, alg: alg(-7)},
		{name: "ECDH-SS+HKDF-256", alg: alg(-27), okDH: true},
		{name: "ECDH-ES+HKDF-256 on P-384", pub: p384, alg: alg(-25), okDH: true},
		{name: "unknown alg", alg: alg(12345), okOwnSign: true, okPeerSign: true, okDH: true},
		{name: "text alg", alg: text, okOwnSign: true, okPeerSign: true, okDH: true},
		{name: "alg above int64", alg: bigUint, okOwnSign: true, okPeerSign: true, okDH: true},
		{name: "alg below int64", alg: bigNeg, okOwnSign: true, okPeerSign: true, okDH: true},
		{name: "alg above int64 and verify", alg: bigUint, keyOps: ops(opVerify), okOwnSign: true, okPeerSign: true},
		{name: "key_ops above int64", keyOps: append(cbor.AppendArray(nil, 1), bigUint...)},
		{
			name: "key_ops above and below int64 and verify", okOwnSign: true, okPeerSign: true,
			keyOps: cbor.AppendInt(slices.Concat(cbor.AppendArray(nil, 3), bigUint, bigNeg), opVerify),
		},
		{name: "ES256 and deriveBits", alg: alg(-7), keyOps: ops(opDeriveBits)},
		{name: "ECDH-SS+HKDF-256 and empty key_ops", alg: alg(-27), keyOps: ops(), okDH: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pub := tt.pub
			if pub == nil {
				pub = p256
			}
			ccs := ccsWithUsage(t, 1, pub, tt.alg, tt.keyOps)
			mustParseCCS(t, ccs)
			if err := checkCredentialUsage(ccs, true, false); (err == nil) != tt.okOwnSign {
				t.Errorf("own signature key: err = %v, want ok %v", err, tt.okOwnSign)
			}
			if err := checkCredentialUsage(ccs, true, true); (err == nil) != tt.okPeerSign {
				t.Errorf("peer signature key: err = %v, want ok %v", err, tt.okPeerSign)
			}
			for _, peer := range []bool{false, true} {
				if err := checkCredentialUsage(ccs, false, peer); (err == nil) != tt.okDH {
					t.Errorf("static DH key (peer %v): err = %v, want ok %v", peer, err, tt.okDH)
				}
			}
		})
	}

	// key_ops that is not an array is malformed.
	bad := ccsWithUsage(t, 1, p256, nil, cbor.AppendInt(nil, opVerify))
	if _, err := ParseCCS(bad); err == nil {
		t.Error("ParseCCS accepted key_ops that is not an array")
	}
	if err := checkCredentialUsage(bad, true, true); err == nil {
		t.Error("checkCredentialUsage accepted key_ops that is not an array")
	}
	// Credentials that are not claims sets are not checked here.
	if err := checkCredentialUsage(cbor.AppendBytes(nil, []byte{1, 2, 3}), false, true); err != nil {
		t.Errorf("X.509 credential: %v", err)
	}
}

// staticPair returns static DH configurations for both sides in which the
// Initiator looks up peerCCS as the Responder's credential.
func staticPair(t *testing.T, peerCCS func(pub crypto.PublicKey) []byte) (*Config, *Config) {
	t.Helper()
	gen := func() *ecdh.PrivateKey {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	keyI, keyR := gen(), gen()
	credI, err := NewCCS("", []byte{0x2b}, keyI.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	credR, err := NewCCS("", []byte{0x18}, keyR.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	cfgI := &Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential: credI, Key: keyI,
		PeerCredential: lookup(mustParseCCS(t, peerCCS(keyR.PublicKey()))),
	}
	cfgR := &Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential: credR, Key: keyR, PeerCredential: lookup(credI),
	}
	return cfgI, cfgR
}

func TestPeerKeyOpsVerifyRejectedForStaticDH(t *testing.T) {
	cfgI, cfgR := staticPair(t, func(pub crypto.PublicKey) []byte {
		return ccsWithUsage(t, 0x18, pub, nil, ops(opVerify))
	})
	i, err := NewInitiator(cfgI, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(cfgR)
	if err != nil {
		t.Fatal(err)
	}
	err = run(t, i, r, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "key_ops") {
		t.Fatalf("Initiator accepted a verify-only peer key for static DH: %v", err)
	}
}

func TestPeerWithoutKeyOpsAcceptedForStaticDH(t *testing.T) {
	cfgI, cfgR := staticPair(t, func(pub crypto.PublicKey) []byte {
		return ccsWithUsage(t, 0x18, pub, nil, nil)
	})
	i, err := NewInitiator(cfgI, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(cfgR)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t, i, r, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestOwnKeyOpsVerifyRejectedForStaticDH(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential:     mustParseCCS(t, ccsWithUsage(t, 1, k.PublicKey(), nil, ops(opVerify))),
		Key:            k,
		PeerCredential: lookup(),
	}
	if _, err := NewResponder(cfg); err == nil || !strings.Contains(err.Error(), "key_ops") {
		t.Fatalf("NewResponder: %v, want a key_ops error", err)
	}
	if _, err := NewInitiator(cfg, pairCI); err == nil || !strings.Contains(err.Error(), "key_ops") {
		t.Fatalf("NewInitiator: %v, want a key_ops error", err)
	}
}

func TestKeyOpsVerifyAcceptedForSignatures(t *testing.T) {
	gen := func(kid byte) (ed25519.PrivateKey, Credential) {
		pub, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k, mustParseCCS(t, ccsWithUsage(t, kid, pub, cbor.AppendInt(nil, -8), ops(opVerify)))
	}
	keyI, credI := gen(0x2b)
	keyR, credR := gen(0x18)
	i, err := NewInitiator(&Config{
		Method: MethodSignSign, Suites: []Suite{Suite0},
		Credential: credI, Key: keyI, PeerCredential: lookup(credR),
	}, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(&Config{
		Method: MethodSignSign, Suites: []Suite{Suite0},
		Credential: credR, Key: keyR, PeerCredential: lookup(credI),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t, i, r, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// A COSE_Key with a compressed y cannot be parsed by ParseCCS, but such a
// credential can be used by filling in Credential directly. Its usage is
// checked without decoding the key.
func TestCompressedCCSWithExplicitKey(t *testing.T) {
	gen := func(kid byte) (*ecdh.PrivateKey, Credential) {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw := buildCCS(t, kid, k.PublicKey(), cbor.AppendInt(nil, -27), ops(), true)
		if _, err := ParseCCS(raw); err == nil {
			t.Fatal("ParseCCS decoded a compressed y")
		}
		return k, Credential{ID: KeyID([]byte{kid}), Raw: raw, PublicKey: k.PublicKey()}
	}
	keyI, credI := gen(0x2b)
	keyR, credR := gen(0x18)
	i, err := NewInitiator(&Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential: credI, Key: keyI, PeerCredential: lookup(credR),
	}, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(&Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential: credR, Key: keyR, PeerCredential: lookup(credI),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = run(t, i, r, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	// The usage is still checked: a signature alg is refused for static DH.
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCredentialUsage(buildCCS(t, 1, k.PublicKey(), cbor.AppendInt(nil, -7), nil, true), false, true); err == nil {
		t.Error("compressed CCS with alg ES256 accepted for static DH")
	}
}

func TestPeerKeyOpsSignOnlyRejectedForVerification(t *testing.T) {
	gen := func(kid byte, keyOpsVal []byte) (ed25519.PrivateKey, Credential) {
		pub, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k, mustParseCCS(t, ccsWithUsage(t, kid, pub, nil, keyOpsVal))
	}
	keyI, credI := gen(0x2b, ops(opSign))
	keyR, credR := gen(0x18, nil)
	// The own sign-only credential is accepted.
	i, err := NewInitiator(&Config{
		Method: MethodSignSign, Suites: []Suite{Suite0},
		Credential: credI, Key: keyI, PeerCredential: lookup(credR),
	}, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(&Config{
		Method: MethodSignSign, Suites: []Suite{Suite0},
		Credential: credR, Key: keyR, PeerCredential: lookup(credI),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = run(t, i, r, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "key_ops") {
		t.Fatalf("Responder accepted a sign-only peer key for verification: %v", err)
	}
}

func TestSignatureAlgCurveCheckedOnlyWithCrv(t *testing.T) {
	// ES256 (-7) is bound to P-256 (1): a key without an integer crv is
	// not held against it, one with P-384 (2) is.
	es256 := keyUsage{alg: -7, hasAlg: true}
	if err := es256.check(true, true); err != nil {
		t.Fatalf("ES256 without crv: %v", err)
	}
	es256.crv, es256.hasCrv = 2, true
	if err := es256.check(true, true); err == nil {
		t.Fatal("ES256 with P-384 accepted")
	}
	es256.crv = 1
	if err := es256.check(true, true); err != nil {
		t.Fatalf("ES256 with P-256: %v", err)
	}
}

func TestSignatureAlgsRejectedForStaticDH(t *testing.T) {
	// IANA COSE Algorithms registry.
	for name, alg := range map[string]int64{
		"ES256": -7, "EdDSA": -8, "ESP256": -9, "Ed25519": -19, "ES384": -35, "ES512": -36,
		"PS256": -37, "PS384": -38, "PS512": -39, "HSS-LMS": -46, "ES256K": -47,
		"ML-DSA-44": -48, "ML-DSA-65": -49, "ML-DSA-87": -50, "ESP384": -51, "ESP512": -52, "Ed448": -53,
		"RS256": -257, "RS384": -258, "RS512": -259, "WalnutDSA": -260,
		"ESB256": -265, "ESB320": -266, "ESB384": -267, "ESB512": -268, "RS1": -65535,
	} {
		if err := (keyUsage{alg: alg, hasAlg: true}).check(false, true); err == nil {
			t.Errorf("%s (%d) accepted for static DH", name, alg)
		}
	}
	// Unassigned, and registered ones that are neither signatures nor ECDH.
	for _, alg := range []int64{-54, -256, -269, -45, -261, -6, 1} {
		if err := (keyUsage{alg: alg, hasAlg: true}).check(false, true); err != nil {
			t.Errorf("alg %d for static DH: %v", alg, err)
		}
	}
}

func TestOtherSignatureAlgsRejectedForSignatures(t *testing.T) {
	for _, alg := range otherSignatureAlgs {
		for _, peer := range []bool{false, true} {
			if err := (keyUsage{alg: alg, hasAlg: true, crv: crvP256, hasCrv: true}).check(true, peer); err == nil {
				t.Errorf("alg %d accepted for signatures, peer %v", alg, peer)
			}
		}
	}
	// Unknown algorithms are ignored.
	if err := (keyUsage{alg: -256, hasAlg: true, crv: crvP256, hasCrv: true}).check(true, true); err != nil {
		t.Errorf("unknown alg for signatures: %v", err)
	}
}

func TestMalformedUsageIntegersRejected(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Integers with a longer head than needed are not deterministic, and
	// those with reserved additional information are not well-formed.
	for _, v := range [][]byte{{0x1b, 0, 0, 0, 0, 0, 0, 0, 1}, {0x1c}} {
		for _, usage := range [][2][]byte{{v, nil}, {nil, append(cbor.AppendArray(nil, 1), v...)}} {
			ccs := ccsWithUsage(t, 1, k.PublicKey(), usage[0], usage[1])
			if _, err := ParseCCS(ccs); err == nil {
				t.Errorf("ParseCCS accepted alg %x, key_ops %x", usage[0], usage[1])
			}
		}
	}
	// The readers themselves fail too, also on a truncated integer.
	for _, v := range [][]byte{{0x1b, 0, 0, 0, 0, 0, 0, 0, 1}, {0x1c}, {0x1b, 0x80}} {
		if _, _, err := readOptionalInt(cbor.NewDecoder(v)); err == nil {
			t.Errorf("readOptionalInt accepted %x", v)
		}
		if _, _, err := readKeyOps(cbor.NewDecoder(append(cbor.AppendArray(nil, 1), v...))); err == nil {
			t.Errorf("readKeyOps accepted %x", v)
		}
	}
}

// The usage parameters are found also in a claims set that is not
// deterministically encoded, which ParseCCS refuses but an application can
// supply with PublicKey.
func TestClaimsSetNotDeterministicChecked(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	responder := func(ccs []byte) error {
		_, err := NewResponder(&Config{
			Method: MethodStaticStatic, Suites: []Suite{Suite2},
			Credential:     Credential{ID: KeyID([]byte{1}), Raw: ccs, PublicKey: k.PublicKey()},
			Key:            k,
			PeerCredential: lookup(),
		})
		return err
	}
	// key_ops [verify] does not allow static DH, however it is encoded.
	for _, keyOps := range [][]byte{{0x81, 0x02}, {0x81, 0x18, 0x02}, {0x9f, 0x02, 0xff}} {
		if err := responder(ccsWithUsage(t, 1, k.PublicKey(), nil, keyOps)); err == nil {
			t.Errorf("key_ops %x accepted for static DH", keyOps)
		}
	}
	// key_ops [derive bits] does.
	for _, keyOps := range [][]byte{{0x81, 0x08}, {0x81, 0x18, 0x08}, {0x9f, 0x08, 0xff}} {
		if err := responder(ccsWithUsage(t, 1, k.PublicKey(), nil, keyOps)); err != nil {
			t.Errorf("key_ops %x: %v", keyOps, err)
		}
	}
	// A valid claims set is used as is: here { 8 : { 1 : COSE_Key },
	// 4 : 1.5 }, with keys out of order and a floating-point exp, and with a
	// COSE_Key { 4 : [verify or derive bits], 1 : 2 }.
	unsorted := func(op byte) []byte {
		return []byte{0xa2, 0x08, 0xa1, 0x01, 0xa2, 0x04, 0x81, op, 0x01, 0x02, 0x04, 0xf9, 0x3e, 0x00}
	}
	if err := responder(unsorted(8)); err != nil {
		t.Errorf("unsorted claims set: %v", err)
	}
	if err := responder(unsorted(2)); err == nil {
		t.Error("unsorted claims set with key_ops verify accepted for static DH")
	}
	// Nor does an unrelated claim that is nested deeply hide the COSE_Key or
	// refuse it: here { 8 : { 1 : { 3 : alg } }, 9 : 100 nested arrays }.
	deep := func(alg []byte) []byte {
		return slices.Concat([]byte{0xa2, 0x08, 0xa1, 0x01, 0xa1, 0x03}, alg, []byte{0x09}, bytes.Repeat([]byte{0x81}, 99), []byte{0x80})
	}
	if err := responder(deep([]byte{0x38, 0x18})); err != nil { // ECDH-ES + HKDF-256 (-25)
		t.Errorf("deeply nested claim: %v", err)
	}
	if err := responder(deep([]byte{0x26})); err == nil { // ES256 (-7)
		t.Error("ES256 key next to a deeply nested claim accepted for static DH")
	}
	for name, raw := range map[string][]byte{
		"truncated":        {0xa1, 0x08},
		"repeated cnf":     {0xa2, 0x08, 0x00, 0x08, 0xa1, 0x01, 0xa1, 0x04, 0x81, 0x02},
		"wrapped COSE_Key": {0xa1, 0x08, 0xa1, 0x01, 0x43, 0xa1, 0x03, 0x26},
		"tagged COSE_Key":  {0xa1, 0x08, 0xa1, 0x01, 0xc1, 0xa1, 0x03, 0x26},
		"repeated key_ops": {0xa1, 0x08, 0xa1, 0x01, 0xa2, 0x04, 0x81, 0x08, 0x04, 0x81, 0x02},
	} {
		if err := responder(raw); !errors.Is(err, errCCS) {
			t.Errorf("%s: %v, want %v", name, err, errCCS)
		}
	}
}

func TestClaimsSetWithTrailingBytesRejected(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ccs := ccsWithUsage(t, 1, k.PublicKey(), cbor.AppendInt(nil, -7), nil)
	trailing := append(slices.Clone(ccs), 0)
	if err := checkCredentialUsage(trailing, false, true); err == nil {
		t.Error("claims set with a trailing byte accepted")
	}
	cfg := &Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential:     Credential{ID: KeyID([]byte{1}), Raw: trailing, PublicKey: k.PublicKey()},
		Key:            k,
		PeerCredential: lookup(),
	}
	if _, err := NewResponder(cfg); !errors.Is(err, errCCS) {
		t.Errorf("NewResponder: %v, want %v", err, errCCS)
	}
	// A map without cnf and credentials that are not maps carry no COSE_Key.
	noCnf := cbor.AppendText(cbor.AppendInt(cbor.AppendMap(nil, 1), claimSub), "subject")
	for _, raw := range [][]byte{noCnf, cbor.AppendBytes(nil, ccs), append(cbor.AppendBytes(nil, ccs), 0), nil} {
		if err := checkCredentialUsage(raw, false, true); err != nil {
			t.Errorf("credential %x: %v", raw, err)
		}
	}
}
