package updater

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTrust(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	msg := []byte("abc")
	sig := ed25519.Sign(key, msg)
	keys := []TrustedKey{{}, {Key: pub}}
	if i, ok := Signer(keys, msg, sig); !ok || i != 1 {
		t.Fatal("rotation")
	}
	if _, ok := Signer(keys, []byte("bad"), sig); ok {
		t.Fatal("tamper")
	}
	file := filepath.Join(t.TempDir(), "archive")
	if _, err := Digest(file); err == nil {
		t.Fatal("missing")
	}
	if err := os.WriteFile(file, msg, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := Digest(file); err != nil || got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got, err)
	}
}
func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updates", "lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Lock(path); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	release()
	release, err = Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
func TestLifecycle(t *testing.T) {
	link := filepath.Join(t.TempDir(), "current")
	fail := errors.New("failed")
	order := ""
	hooks := Hooks{Prepare: func() error { order += "p"; return nil }, Sync: func() { order += "s" }, Abort: func() { order += "a" }, Health: func() error { order += "h"; return fail }, Committed: func() error { order += "c"; return nil }}
	if Activate(link, "next", hooks) == nil || order != "" {
		t.Fatal(order)
	}
	if err := Activate(link, "first", Hooks{}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(Activate(link, "next", hooks), fail) || order != "pshsa" {
		t.Fatal(order)
	}
	if got, _ := os.Readlink(link); got != "first" {
		t.Fatal(got)
	}
	order = ""
	hooks.Health = nil
	if err := Activate(link, "next", hooks); err != nil || order != "psc" {
		t.Fatal(order, err)
	}
	order = ""
	if Activate(link, "bad\x00name", hooks) == nil || order != "pa" {
		t.Fatal(order)
	}
	hooks.Prepare = func() error { return fail }
	if !errors.Is(Activate(link, "bad", hooks), fail) {
		t.Fatal("prepare")
	}
}
