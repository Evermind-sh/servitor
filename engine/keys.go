package engine

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"strings"

	"github.com/Evermind-sh/servitor/trustlist"
)

// ReadSecret reads a signing key file: the base64 (or 64-hex) Ed25519 seed keygen writes, or a PEM PKCS#8 private key
// (`openssl genpkey -algorithm ED25519`).
func ReadSecret(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, "-----BEGIN ") {
		block, _ := pem.Decode([]byte(text))
		if block == nil || block.Type != "PRIVATE KEY" {
			return nil, fmt.Errorf("reading %s: want a PEM PRIVATE KEY block", path)
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		priv, ok := key.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("reading %s: the key is not Ed25519", path)
		}
		return priv, nil
	}
	if text == "" {
		return nil, fmt.Errorf("reading %s: the key file is empty", path)
	}
	seed, err := trustlist.DecodeKey(text)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// PublicLine is a key's trust-list line: base64 of the raw public key.
func PublicLine(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

// Keygen writes a new key pair: the base64 seed (0600) and its trust-list line. It never overwrites a secret key.
func Keygen(secretPath, publicPath string) (ed25519.PublicKey, error) {
	if _, err := os.Stat(secretPath); err == nil {
		return nil, fmt.Errorf("%s already exists; refusing to overwrite the signing key", secretPath)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(secretPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(priv.Seed()) + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return pub, os.WriteFile(publicPath, []byte(PublicLine(pub)+"\n"), 0o644)
}

// SignBytes is one base64 Ed25519 signature.
func SignBytes(key ed25519.PrivateKey, data []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, data))
}
