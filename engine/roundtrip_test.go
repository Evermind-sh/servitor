package engine

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archive/tar"
)

// opensslKeys writes an Ed25519 pair the way `openssl genpkey` / `openssl pkey -pubout` do: PKCS#8 and SPKI PEM.
func opensslKeys(t *testing.T, dir string) (secret, public string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	secret, public = filepath.Join(dir, "signing.pem"), filepath.Join(dir, "update.pub")
	if err := os.WriteFile(secret, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(public, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	return secret, public
}

func tarRelease(t *testing.T, version string) string {
	t.Helper()
	return writeArchive(t, tarGzOf(t, []tarEntry{
		{name: "VERSION", body: version + "\n", typ: tar.TypeReg},
		{name: "app/main.py", body: "print('" + version + "')\n", typ: tar.TypeReg},
	}))
}

// staticDevice is a device on 1.0.0 reading a static feed at `base`, trusting the PEM key.
func staticDevice(t *testing.T, base, public string) Config {
	t.Helper()
	c := newDevice(t, "1.0.0")
	c.BaseURL, c.Static, c.TrustList = base, true, public
	c.Product, c.Platform, c.Channel = "table", "pi5", "stable"
	return c
}

func publishTo(t *testing.T, out, secret, version string) Step {
	t.Helper()
	step, err := Publish(PublishOptions{Key: secret, Archive: tarRelease(t, version), Version: version,
		Product: "table", Platform: "pi5", Channel: "stable", Out: out})
	if err != nil {
		t.Fatalf("publish %s: %v", version, err)
	}
	return step
}

func roundTrip(t *testing.T, c Config, out, secret string) {
	t.Helper()
	u := New(c)
	if err := u.Check(); err != nil {
		t.Fatal(err)
	}
	if s := u.ReadState(); s.Phase != PhaseUpToDate {
		t.Fatalf("an empty feed = %+v, want up-to-date", s)
	}
	publishTo(t, out, secret, "1.1.0")
	if err := u.Check(); err != nil {
		t.Fatal(err)
	}
	if s := u.ReadState(); s.Phase != PhaseAvailable || s.Available != "1.1.0" || !s.Signed {
		t.Fatalf("check = %+v", s)
	}
	if err := u.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := u.Installed(); got != "1.1.0" {
		t.Fatalf("installed = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(c.CurrentDir(), "app", "main.py")); !strings.Contains(string(got), "1.1.0") {
		t.Fatalf("current/app/main.py = %q", got)
	}
	if u.TrialRelease() != "1.1.0" {
		t.Fatal("apply opened no trial")
	}
	if err := u.Apply(); !errors.Is(err, ErrNoUpdate) || ExitCode(err) != ExitNoUpdate {
		t.Fatalf("a second apply = %v, want ErrNoUpdate", err)
	}
	// A deliberate rollback rejects what it leaves: the feed still offers 1.1.0 and it is not reinstalled.
	if err := u.Rollback("1.0.0", RollbackOptions{Reject: true}); err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(); !errors.Is(err, ErrNoUpdate) || u.Installed() != "1.0.0" {
		t.Fatalf("after rollback apply = %v on %s, want no update on 1.0.0", err, u.Installed())
	}
	if s := u.ReadState(); s.Rejected != "1.1.0" {
		t.Fatalf("status rejected = %q", s.Rejected)
	}
	// A newer release ends the refusal.
	publishTo(t, out, secret, "1.2.0")
	if err := u.Apply(); err != nil || u.Installed() != "1.2.0" {
		t.Fatalf("apply 1.2.0 = %v on %s", err, u.Installed())
	}
	if fileExists(c.VersionDir("1.1.0")) || !fileExists(c.VersionDir("1.0.0")) {
		t.Fatal("prune did not keep exactly the new release and the one it replaced")
	}
}

func TestStaticFeedFromADirectory(t *testing.T) {
	keys := t.TempDir()
	secret, public := opensslKeys(t, keys)
	out := t.TempDir()
	roundTrip(t, staticDevice(t, "file://"+out, public), out, secret)
}

func TestStaticFeedOverHTTP(t *testing.T) {
	keys := t.TempDir()
	secret, public := opensslKeys(t, keys)
	out := t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(out)))
	defer srv.Close()
	roundTrip(t, staticDevice(t, srv.URL+"/", public), out, secret)
}

func TestStaticFeedForAnotherProductIsRefused(t *testing.T) {
	secret, public := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	c.Product = "other"
	if err := New(c).Apply(); !errors.Is(err, ErrBadFeed) {
		t.Fatalf("another product's feed = %v, want ErrBadFeed", err)
	}
}

func TestPublishRefusals(t *testing.T) {
	secret, _ := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	opts := PublishOptions{Key: secret, Archive: tarRelease(t, "1.1.0"), Version: "1.1.0", Product: "table", Platform: "pi5", Channel: "stable", Out: out}
	if _, err := Publish(opts); err == nil {
		t.Fatal("republished the same version")
	}
	opts.Version = "1.3.0"
	if _, err := Publish(opts); err == nil || !strings.Contains(err.Error(), "VERSION") {
		t.Fatalf("a mislabelled archive = %v", err)
	}
	opts.Archive, opts.Product = tarRelease(t, "1.3.0"), "other"
	if _, err := Publish(opts); err == nil {
		t.Fatal("published another product into the feed")
	}
	opts.Product, opts.Version, opts.Archive = "table", "7", tarRelease(t, "7")
	if _, err := Publish(opts); err == nil {
		t.Fatal("published a version outside the grammar")
	}
}

// The seed format keygen writes signs too, and a wrong key is refused on the device.
func TestPublishWithAKeygenKeyAndAnUntrustedOne(t *testing.T) {
	dir := t.TempDir()
	secret, public := filepath.Join(dir, "s"), filepath.Join(dir, "p")
	if _, err := Keygen(secret, public); err != nil {
		t.Fatal(err)
	}
	if _, err := Keygen(secret, public); err == nil {
		t.Fatal("keygen overwrote a secret key")
	}
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	if err := New(c).Apply(); err != nil || New(c).Installed() != "1.1.0" {
		t.Fatalf("apply = %v", err)
	}
	_, other := opensslKeys(t, t.TempDir())
	c2 := staticDevice(t, "file://"+out, other)
	if err := New(c2).Apply(); !errors.Is(err, ErrSignature) {
		t.Fatalf("an untrusted signature = %v, want ErrSignature", err)
	}
}

type calls []string

func (c *calls) hook(name string, fail bool) func(v, p string) error {
	return func(v, p string) error {
		*c = append(*c, name+" "+v+" "+p)
		if fail {
			return errors.New(name + " failed")
		}
		return nil
	}
}

func TestHealthFailureMovesBackAndRestarts(t *testing.T) {
	secret, public := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	var got calls
	c.Hooks.Stop = got.hook("stop", false)
	c.Hooks.Health = got.hook("health", true)
	c.Hooks.Start = got.hook("start", false)
	c.Hooks.Committed = got.hook("committed", false)
	u := New(c)
	if err := u.Apply(); err == nil {
		t.Fatal("a failed health check applied")
	}
	if u.Installed() != "1.0.0" || u.TrialRelease() != "" {
		t.Fatalf("after a failed health check: installed %s, trial %q", u.Installed(), u.TrialRelease())
	}
	want := "stop 1.1.0 1.0.0|health 1.1.0 1.0.0|stop 1.0.0 1.1.0|start 1.0.0 1.1.0"
	if strings.Join(got, "|") != want {
		t.Fatalf("hooks = %q, want %q", strings.Join(got, "|"), want)
	}
	// Passing health accepts the release and ends the trial at once.
	got = nil
	c.Hooks.Health = got.hook("health", false)
	u = New(c)
	if err := u.Apply(); err != nil || u.Installed() != "1.1.0" || u.TrialRelease() != "" {
		t.Fatalf("apply = %v, installed %s, trial %q", err, u.Installed(), u.TrialRelease())
	}
	if strings.Join(got, "|") != "stop 1.1.0 1.0.0|health 1.1.0 1.0.0|committed 1.1.0 1.0.0" {
		t.Fatalf("hooks = %v", got)
	}
}

func TestRollbackChecksHealth(t *testing.T) {
	secret, public := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	if err := New(c).Apply(); err != nil {
		t.Fatal(err)
	}
	var got calls
	c.Hooks.Stop = got.hook("stop", false)
	c.Hooks.Start = got.hook("start", false)
	c.Hooks.Health = got.hook("health", false)
	if err := New(c).Rollback("1.0.0", RollbackOptions{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "stop 1.0.0 1.1.0|health 1.0.0 1.1.0" {
		t.Fatalf("hooks = %v", got)
	}
	// A rollback whose release fails its check says so, and stays where it moved.
	got = nil
	c.Hooks.Health = got.hook("health", true)
	u := New(c)
	if err := u.Rollback("1.1.0", RollbackOptions{}); err == nil || u.Installed() != "1.1.0" {
		t.Fatalf("rollback = %v, installed %s", err, u.Installed())
	}
	// Without a health check, Start alone runs.
	got = nil
	c.Hooks.Health = nil
	if err := New(c).Rollback("1.0.0", RollbackOptions{}); err != nil || strings.Join(got, "|") != "stop 1.0.0 1.1.0|start 1.0.0 1.1.0" {
		t.Fatalf("rollback = %v, hooks = %v", err, got)
	}
}

func TestPreflightRefusal(t *testing.T) {
	secret, public := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	c.Hooks.Preflight = func(op string) error { return errors.New("a game is running") }
	err := New(c).Apply()
	if !errors.Is(err, ErrRefused) || ExitCode(err) != ExitBusy || New(c).Installed() != "1.0.0" {
		t.Fatalf("a refused apply = %v (exit %d)", err, ExitCode(err))
	}
}

func TestTrialBoot(t *testing.T) {
	secret, public := opensslKeys(t, t.TempDir())
	out := t.TempDir()
	publishTo(t, out, secret, "1.1.0")
	c := staticDevice(t, "file://"+out, public)
	u := New(c)
	if r := u.TrialBoot(2); r.Outcome != "none" {
		t.Fatalf("no trial = %+v", r)
	}
	if err := u.Apply(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if r := u.TrialBoot(2); r.Outcome != "counted" || r.Boots != i {
			t.Fatalf("start %d = %+v", i, r)
		}
	}
	if r := u.TrialBoot(2); r.Outcome != "rolled-back" || u.Installed() != "1.0.0" {
		t.Fatalf("third start = %+v on %s", r, u.Installed())
	}
	if !rejected(c)["1.1.0"] || u.TrialRelease() != "" {
		t.Fatal("the rolled-back release was not rejected, or the trial stayed")
	}
	if err := u.Apply(); !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("apply after a boot rollback = %v", err)
	}
	// TrialOK ends a trial before it counts out.
	publishTo(t, out, secret, "1.2.0")
	if err := u.Apply(); err != nil {
		t.Fatal(err)
	}
	u.TrialOK()
	if r := u.TrialBoot(2); r.Outcome != "none" || u.Installed() != "1.2.0" {
		t.Fatalf("after TrialOK = %+v", r)
	}
	// A trial naming a release that is not current is stale and discarded.
	openTrial(c, "9.9.9", "1.2.0")
	if r := u.TrialBoot(2); r.Outcome != "stale" || u.TrialRelease() != "" {
		t.Fatalf("stale trial = %+v", r)
	}
}
