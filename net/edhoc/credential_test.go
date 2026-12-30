package edhoc

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
)

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// trace returns a lookup for the values of an RFC 9529 trace in testdata.
func trace(t testing.TB, file string) func(string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return func(name string) []byte {
		t.Helper()
		v, ok := m[name]
		if !ok {
			t.Fatalf("no value %q in trace", name)
		}
		b, err := hex.DecodeString(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

func trace1(t testing.TB) func(string) []byte {
	t.Helper()
	return trace(t, "testdata/rfc9529_trace1.json")
}

func trace2(t testing.TB) func(string) []byte {
	t.Helper()
	return trace(t, "testdata/rfc9529_trace2.json")
}

func check(t testing.TB, name string, got []byte, err error, want []byte) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		t.Fatalf("%s = %x, want %x", name, got, want)
	}
}

// TestNewX509MatchesTrace1 checks the X.509 credentials of RFC 9529, Section
// 2, identified by x5t.
func TestNewX509MatchesTrace1(t *testing.T) {
	tr := trace1(t)
	for _, side := range []string{"I", "R"} {
		cred, err := NewX509(tr("CRED_" + side + " (Raw Value)"))
		if err != nil {
			t.Fatal(err)
		}
		check(t, "ID_CRED_"+side, cred.ID.Bytes(), nil, tr("ID_CRED_"+side+" (CBOR Data Item)"))
		check(t, "CRED_"+side, cred.Raw, nil, tr("CRED_"+side+" (CBOR Data Item)"))
		pub := ed25519.NewKeyFromSeed(tr("SK_" + side + " (Raw Value)")).Public()
		if !pub.(ed25519.PublicKey).Equal(cred.PublicKey) {
			t.Fatalf("CRED_%s public key does not match SK_%s", side, side)
		}
	}
	if _, err := NewX509([]byte{0x30, 0x00}); err == nil {
		t.Error("NewX509 accepted a malformed certificate")
	}
}

func TestNewCCSMatchesTrace2(t *testing.T) {
	tr := trace2(t)
	for _, side := range []struct {
		sk, cred, idCred, subject string
		kid                       byte
	}{
		{"SK_R (Raw Value)", "CRED_R (CBOR Data Item)", "ID_CRED_R (CBOR Data Item)", "example.edu", 0x32},
		{"SK_I (Raw Value)", "CRED_I (CBOR Data Item)", "ID_CRED_I (CBOR Data Item)", "42-50-31-FF-EF-37-32-39", 0x2b},
	} {
		k, err := ecdh.P256().NewPrivateKey(tr(side.sk))
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewCCS(side.subject, []byte{side.kid}, k.PublicKey())
		check(t, side.cred, c.Raw, err, tr(side.cred))
		check(t, side.idCred, c.ID.Bytes(), nil, tr(side.idCred))
		parsed, err := ParseCCS(c.Raw)
		if err != nil {
			t.Fatal(err)
		}
		if !parsed.ID.Equal(c.ID) || !parsed.PublicKey.(*ecdh.PublicKey).Equal(k.PublicKey()) {
			t.Fatalf("ParseCCS(NewCCS(...)) gave a different credential")
		}
	}
}

func TestParseCCSRejects(t *testing.T) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := NewCCS("", []byte{0x07}, k.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	cnf := valid.Raw[1:] // 08 { 1 : COSE_Key }
	x := bytes.Repeat([]byte{1}, 32)
	coseKey := func(kty, crv int64, coords ...[]byte) []byte {
		b := cbor.AppendMap(nil, 2+len(coords))
		b = cbor.AppendInt(b, keyKty)
		b = cbor.AppendInt(b, kty)
		b = cbor.AppendInt(b, keyCrv)
		b = cbor.AppendInt(b, crv)
		for i, c := range coords {
			b = cbor.AppendInt(b, keyX-int64(i))
			b = cbor.AppendBytes(b, c)
		}
		return append(unhex(t, "a1 08 a1 01"), b...)
	}
	for _, tc := range []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, errCCS},
		{"no cnf", unhex(t, "a0"), errCCS},
		{"no COSE_Key", unhex(t, "a1 08 a0"), errCCS},
		{"claims out of order", append(append([]byte{0xa2}, cnf...), 0x02, 0x60), errCCS},
		{"trailing data", append(bytes.Clone(valid.Raw), 0x00), errCCS},
		{"OKP key without x", coseKey(ktyOKP, crvX25519), errUnsupportedCOSEKey},
		{"OKP key with y", coseKey(ktyOKP, crvX25519, x, x), errUnsupportedCOSEKey},
		{"EC2 key without y", coseKey(ktyEC2, crvP256, x), errUnsupportedCOSEKey},
		{"P-256 sizes on P-384", coseKey(ktyEC2, crvP384, x, x), errUnsupportedCOSEKey},
		{"unknown kty", coseKey(3, crvP256, x, x), errUnsupportedCOSEKey},
		{"P-256 point off the curve", coseKey(ktyEC2, crvP256, x, x), errInvalidCOSEKey},
	} {
		if _, err := ParseCCS(tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: ParseCCS(%x) = %v, want %v", tc.name, tc.in, err, tc.want)
		}
	}

	// A claim with a text label is skipped.
	skipped := append(append([]byte{0xa2}, cnf...), 0x61, 'a', 0x00)
	if c, err := ParseCCS(skipped); err != nil || !keyEqual(c.PublicKey, k.PublicKey()) {
		t.Errorf("ParseCCS(%x) = %v", skipped, err)
	}
}

func TestNewCCSRejects(t *testing.T) {
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p521, err := ecdh.P521().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		subject string
		pub     crypto.PublicKey
	}{
		{"\xff", p256.PublicKey()}, // subject is not UTF-8
		{"", p521.PublicKey()},
		{"", "key"},
		{"", ed25519.PublicKey{1, 2, 3}},
		{"", (*ecdh.PublicKey)(nil)},
		{"", (*ecdsa.PublicKey)(nil)},
	} {
		if _, err = NewCCS(tc.subject, nil, tc.pub); err == nil {
			t.Errorf("NewCCS(%q, nil, %T) succeeded", tc.subject, tc.pub)
		}
	}
}

func TestIDCredByValue(t *testing.T) {
	a, b := []byte{0x30, 0x01}, []byte{0x30, 0x02}
	for _, certs := range [][][]byte{{a}, {a, b}} {
		id := X5Chain(certs[0], certs[1:]...)
		got, ok := id.X5Chain()
		if !ok || len(got) != len(certs) || !bytes.Equal(got[0], a) {
			t.Errorf("X5Chain round trip of %d certificates: %x, %v", len(certs), got, ok)
		}
		if _, ok := id.KeyID(); ok {
			t.Error("KeyID accepted an x5chain")
		}
	}
	// RFC 9360 sends one certificate as a byte string, not in an array.
	one, err := ParseIDCred([]byte{0xa1, 0x18, 0x21, 0x81, 0x42, 0x30, 0x01})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := one.X5Chain(); ok {
		t.Errorf("X5Chain accepted a one-element array: %x", got)
	}
	if got := X5Chain(a).Bytes(); !bytes.Equal(got, []byte{0xa1, 0x18, 0x21, 0x42, 0x30, 0x01}) {
		t.Errorf("X5Chain(a) = %x", got)
	}

	ccs := []byte{0xa1, 0x02, 0x60}
	id := KCCS(ccs)
	if !bytes.Equal(id.Bytes(), []byte{0xa1, 0x0e, 0xa1, 0x02, 0x60}) {
		t.Errorf("KCCS = %x", id.Bytes())
	}
	if got, ok := id.KCCS(); !ok || !bytes.Equal(got, ccs) {
		t.Errorf("KCCS round trip: %x, %v", got, ok)
	}
	if _, ok := id.X5Chain(); ok {
		t.Error("X5Chain accepted a kccs")
	}

	for _, raw := range []string{
		"a1182180",           // { 33 : [] }
		"a11821824230010a",   // { 33 : [h'3001', 10] }
		"a10e42a100",         // { 14 : h'a100' }
		"a20441011821423001", // { 4 : h'01', 33 : h'3001' } is not a single entry
	} {
		id, err := ParseIDCred(unhex(t, raw))
		if err != nil {
			t.Fatalf("ParseIDCred(%s): %v", raw, err)
		}
		if _, ok := id.X5Chain(); ok {
			t.Errorf("X5Chain accepted %s", raw)
		}
		if _, ok := id.KCCS(); ok {
			t.Errorf("KCCS accepted %s", raw)
		}
	}
}

func TestReadIDCred(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    IDCred
		wantErr error
	}{
		{"32", KeyID([]byte{0x32}), nil},
		{"4118", KeyID([]byte{0x18}), nil},
		{"a118214230 01", X5Chain([]byte{0x30, 0x01}), nil},
		// A map holding only a kid must be sent as the bare kid (RFC 9528,
		// Section 3.5.3.2).
		{"a1044132", IDCred{}, cbor.ErrNotDeterministic},
		// A one-byte kid that is a CBOR integer must be sent as that integer
		// (RFC 9528, Section 3.3.2).
		{"4132", IDCred{}, cbor.ErrNotDeterministic},
	} {
		got, err := readIDCred(cbor.NewDecoder(unhex(t, tc.raw)))
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("readIDCred(%s) error = %v, want %v", tc.raw, err, tc.wantErr)
		}
		if err == nil && !got.Equal(tc.want) {
			t.Fatalf("readIDCred(%s) = %x, want %x", tc.raw, got.Bytes(), tc.want.Bytes())
		}
	}
}

func FuzzReadIDCred(f *testing.F) {
	f.Add([]byte{0x32})
	f.Add([]byte{0x41, 0x18})
	f.Add([]byte{0xa1, 0x22, 0x82, 0x2e, 0x48, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Fuzz(func(t *testing.T, data []byte) {
		id, err := readIDCred(cbor.NewDecoder(data))
		if err != nil {
			return
		}
		again, err := readIDCred(cbor.NewDecoder(id.appendCompact(nil)))
		if err != nil || !again.Equal(id) {
			t.Fatalf("ID_CRED %x did not survive a round trip: %v", id.raw, err)
		}
	})
}

func FuzzParseCCS(f *testing.F) {
	for _, pub := range seedKeys(f) {
		cred, err := NewCCS("", []byte{0x07}, pub)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(cred.Raw)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		cred, err := ParseCCS(data)
		if err != nil {
			return
		}
		kid, _ := cred.ID.KeyID()
		again, err := NewCCS("", kid, cred.PublicKey)
		if err != nil {
			t.Fatalf("NewCCS with the key from %x: %v", data, err)
		}
		back, err := ParseCCS(again.Raw)
		if err != nil || !keyEqual(back.PublicKey, cred.PublicKey) {
			t.Fatalf("key from %x did not survive a round trip: %v", data, err)
		}
	})
}

// seedKeys returns one public key of each kind NewCCS supports.
func seedKeys(t testing.TB) []crypto.PublicKey {
	t.Helper()
	keys := make([]crypto.PublicKey, 0, 5)
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys = append(keys, edPub)
	for _, c := range []ecdh.Curve{ecdh.X25519(), ecdh.P256()} {
		k, err := c.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.PublicKey())
	}
	for _, c := range []elliptic.Curve{elliptic.P256(), elliptic.P384()} {
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, &k.PublicKey)
	}
	return keys
}

// keyEqual reports whether a and b are the same public key.
func keyEqual(a, b crypto.PublicKey) bool {
	k, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && k.Equal(b)
}

func TestNewCCSKeepsACopyOfTheKey(t *testing.T) {
	for _, pub := range seedKeys(t) {
		cred, err := NewCCS("", []byte{0x07}, pub)
		if err != nil {
			t.Fatal(err)
		}
		if !keyEqual(cred.PublicKey, pub) {
			t.Fatalf("NewCCS changed the %T key", pub)
		}
		if got, want := fmt.Sprintf("%T", cred.PublicKey), fmt.Sprintf("%T", pub); got != want {
			t.Errorf("NewCCS returned a %s key for a %s key", got, want)
		}
		if k, ok := pub.(ed25519.PublicKey); ok {
			k[0] ^= 0xff
			if keyEqual(cred.PublicKey, pub) {
				t.Error("NewCCS kept the caller's Ed25519 key")
			}
		}
	}
}

func TestNewX509RejectsUnsupportedKeys(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p521, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		pub  crypto.PublicKey
		priv crypto.Signer
	}{
		{"RSA", &rsaKey.PublicKey, rsaKey},
		{"P-521", &p521.PublicKey, p521},
	} {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, tc.pub, tc.priv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewX509(der); err == nil {
			t.Errorf("NewX509 accepted a certificate with a %s key", tc.name)
		}
	}
}

func TestNewX509AcceptsECDSAP256(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := NewX509(der)
	if err != nil {
		t.Fatal(err)
	}
	if !keyEqual(cred.PublicKey, &key.PublicKey) {
		t.Errorf("NewX509 returned the key %T, not the certificate's", cred.PublicKey)
	}
	if !bytes.Equal(cred.ID.Bytes(), X5T(der).Bytes()) {
		t.Errorf("NewX509 ID = %x, want the x5t of the certificate", cred.ID.Bytes())
	}
}

// A zero-value, partly set or wrong-length public key is rejected, not a
// panic.
func TestNewCCSZeroKey(t *testing.T) {
	for _, pub := range []crypto.PublicKey{
		&ecdh.PublicKey{}, &ecdsa.PublicKey{}, &ecdsa.PublicKey{Curve: elliptic.P256()},
		ed25519.PublicKey(make([]byte, 10)),
	} {
		if _, err := NewCCS("", []byte{1}, pub); err == nil {
			t.Fatalf("NewCCS accepted an invalid %T", pub)
		}
	}
}
