package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLI(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "current")
	if err := os.Symlink("first", link); err != nil {
		t.Fatal(err)
	}
	for _, reply := range []string{"", "no\n", "ok\n"} {
		var out bytes.Buffer
		err := run([]string{"activate", link, "next"}, strings.NewReader(reply), &out)
		got, _ := os.Readlink(link)
		if out.String() != "health\n" || (reply == "ok\n") != (err == nil) || (got == "next") != (err == nil) {
			t.Fatal(got, err)
		}
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(pub)
	path := filepath.Join(root, "key")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte("approved")))
	for _, msg := range []string{"approved", "other"} {
		err := run([]string{"verify", path, sig}, strings.NewReader(msg), nil)
		if (msg == "approved") != (err == nil) {
			t.Fatal(err)
		}
	}
	if run([]string{"digest", path, "wrong"}, nil, nil) == nil {
		t.Fatal("digest")
	}
}
