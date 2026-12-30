package trustlist

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"strings"
	"testing"
)

// RFC 8032 section 7.1, test 1's public key as hex and as base64, and its id computed with `openssl dgst -sha256` over the
// 32 raw bytes: independent values, so a change to the id or the key format fails here.
const (
	rfcHex = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	rfcB64 = "11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo="
	rfcID  = "21fe31dfa154a261"
)

func TestIDIsTheFirst16HexOfSHA256(t *testing.T) {
	raw, _ := hex.DecodeString(rfcHex)
	if got := ID(raw); got != rfcID || len(got) != IDSize {
		t.Fatalf("ID = %q, want %q", got, rfcID)
	}
}

func TestDecodeKeyShapes(t *testing.T) {
	for _, text := range []string{rfcHex, rfcB64, "  " + rfcB64 + "\n", strings.ToUpper(rfcHex)} {
		b, err := DecodeKey(text)
		if err != nil || hex.EncodeToString(b) != rfcHex {
			t.Fatalf("DecodeKey(%q) = %x, %v", text, b, err)
		}
	}
	for text, want := range map[string]string{
		"":                  "the key is 0 bytes, want 32",
		"AAAA":              "the key is 3 bytes, want 32",
		"not base64!":       "the key is neither hex nor base64: ",
		rfcHex[:63] + "g":   "the key is 48 bytes, want 32",
		rfcB64[:40] + "===": "the key is neither hex nor base64: ",
	} {
		if _, err := DecodeKey(text); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("DecodeKey(%q) err = %v, want %q", text, err, want)
		}
	}
}

func TestParseLinesCommentsAndNames(t *testing.T) {
	entries, err := Parse("# header\n" + rfcB64 + " release # note\n\n" + rfcHex + "\tsample  2026-12 \n" + rfcB64 + "#x\n")
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"release", "sample  2026-12", ""}
	if len(entries) != len(names) {
		t.Fatalf("parsed %d entries", len(entries))
	}
	for i, e := range entries {
		if e.ID != rfcID || hex.EncodeToString(e.Key) != rfcHex || e.Name != names[i] {
			t.Fatalf("entry %d = %+v", i, e)
		}
	}
}

func TestParseEmptyAndBadLines(t *testing.T) {
	if entries, err := Parse("# only a comment\n\n"); err != nil || len(entries) != 0 {
		t.Fatalf("an empty list = %v, %v; want none and no error", entries, err)
	}
	_, err := Parse(rfcB64 + "\nnot-a-key name\n")
	if err == nil || !strings.HasPrefix(err.Error(), "trust list line 2: ") {
		t.Fatalf("a bad line = %v", err)
	}
}

func TestParsePEMPublicKey(t *testing.T) {
	raw, _ := hex.DecodeString(rfcHex)
	der, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(raw))
	if err != nil {
		t.Fatal(err)
	}
	text := "# openssl key\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})) + rfcB64 + " second\n"
	entries, err := Parse(text)
	if err != nil || len(entries) != 2 || entries[0].ID != rfcID || entries[1].Name != "second" {
		t.Fatalf("Parse = %+v, %v", entries, err)
	}
	if _, err := Parse("-----BEGIN PUBLIC KEY-----\nAAAA\n"); err == nil {
		t.Fatal("an unterminated block parsed")
	}
}
