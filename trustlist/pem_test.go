package trustlist

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
)

// Every way a PEM block can fail to be an Ed25519 public key is refused, naming the line the block starts on.
func TestParsePEMRefusals(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	block := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	cases := map[string]struct{ text, want string }{
		"private key":  {block("PRIVATE KEY", []byte{1, 2, 3}), "want a PEM PUBLIC KEY block"},
		"bad encoding": {"-----BEGIN PUBLIC KEY-----\n%%%%\n-----END PUBLIC KEY-----\n", "want a PEM PUBLIC KEY block"},
		"not PKIX":     {block("PUBLIC KEY", []byte("not a key")), "asn1"},
		"not Ed25519":  {block("PUBLIC KEY", ecDER), "not Ed25519"},
	}
	for name, tc := range cases {
		_, err := Parse("# keys\n" + tc.text)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		if !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want line 2 and %q", name, err, tc.want)
		}
	}
}
