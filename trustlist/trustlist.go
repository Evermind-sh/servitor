// Package trustlist reads the signing key format shared by the updater and the release tools: a key's text, its id, and
// a trust list. The device and the tools that sign for it use the same reader, so they cannot disagree about what a line
// means or what a key is called.
//
// A trust list is one `<key> [name]` per line, where a key is base64 or 64 hex characters of the 32 raw Ed25519 public
// key bytes, `#` starts a comment and blank lines are skipped. A PEM `PUBLIC KEY` block (an Ed25519 SubjectPublicKeyInfo,
// what `openssl pkey -pubout` writes) is also accepted, so a product whose key was made with OpenSSL needs no conversion.
//
// It is stdlib only and never decides policy: whether an empty list means "nothing installed yet" or an error is the
// caller's call.
package trustlist

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
)

// IDSize is how many hex characters of the key's sha256 name it.
const IDSize = 16

// ID is the first 16 hex characters of sha256 over the raw public key bytes.
func ID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])[:IDSize]
}

// DecodeKey reads a key's text: 64 hex characters, or base64 of the 32 raw bytes. A public key and a secret seed are both
// 32 bytes, so the caller knows which one it holds; the text cannot say.
func DecodeKey(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if len(text) == 2*ed25519.SeedSize {
		if b, err := hex.DecodeString(text); err == nil {
			return b, nil
		}
	}
	b, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, fmt.Errorf("the key is neither hex nor base64: %w", err)
	}
	if len(b) != ed25519.SeedSize {
		return nil, fmt.Errorf("the key is %d bytes, want %d", len(b), ed25519.SeedSize)
	}
	return b, nil
}

// Entry is one trusted key: the key, its ID, and the label its line carried ("" when it had none).
type Entry struct {
	Key  ed25519.PublicKey
	ID   string
	Name string
}

// Parse reads a trust list. A list with no keys is no entries and no error. A bad line is an error naming it, counted
// from 1.
func Parse(text string) ([]Entry, error) {
	var entries []Entry
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "-----BEGIN ") {
			end := i
			for end < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[end]), "-----END ") {
				end++
			}
			if end == len(lines) {
				return nil, fmt.Errorf("trust list line %d: unterminated PEM block", i+1)
			}
			key, err := parsePEM(strings.Join(lines[i:end+1], "\n"))
			if err != nil {
				return nil, fmt.Errorf("trust list line %d: %w", i+1, err)
			}
			entries = append(entries, Entry{Key: key, ID: ID(key)})
			i = end
			continue
		}
		if cut := strings.IndexByte(line, '#'); cut >= 0 {
			line = line[:cut]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		keyText, name := line, ""
		if sp := strings.IndexAny(line, " \t"); sp >= 0 {
			keyText = line[:sp]
			name = strings.TrimSpace(line[sp:])
		}
		raw, err := DecodeKey(keyText)
		if err != nil {
			return nil, fmt.Errorf("trust list line %d: %w", i+1, err)
		}
		key := ed25519.PublicKey(raw)
		entries = append(entries, Entry{Key: key, ID: ID(key), Name: name})
	}
	return entries, nil
}

// parsePEM reads one PEM PUBLIC KEY block holding an Ed25519 SubjectPublicKeyInfo.
func parsePEM(text string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, fmt.Errorf("want a PEM PUBLIC KEY block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("the PEM key is not Ed25519")
	}
	return pub, nil
}
