package engine

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	updater "github.com/Evermind-sh/servitor"
)

// TestMain takes the backoff sleeps and sync(2) out of the suite.
func TestMain(m *testing.M) {
	Sleep = func(time.Duration) {}
	Sync = func() {}
	os.Exit(m.Run())
}

// The shims below let the tests read as plain commands against a Config.

func cmdCheck(c Config) error    { return New(c).Check() }
func cmdDownload(c Config) error { return New(c).Download() }
func cmdApply(c Config) error    { return New(c).Apply() }
func installedVersion(c Config) string {
	return New(c).Installed()
}
func readState(c Config) State            { return New(c).ReadState() }
func writeState(c Config, s State) error  { return New(c).WriteState(s) }
func flip(c Config, version string) error { return New(c).activate(version, updater.Hooks{}) }
func lockFile(c Config) (func(), error)   { return New(c).Lock() }
func holdLock(t *testing.T, c Config) func() {
	t.Helper()
	release, err := lockFile(c)
	if err != nil {
		t.Fatalf("holdLock: %v", err)
	}
	return release
}

func writeEnvelope(w http.ResponseWriter, data any) error {
	return json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
}

func freshPrivateKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func newDevice(t *testing.T, installed string) Config {
	t.Helper()
	root := t.TempDir()
	c := Config{Root: root, Platform: "test", Channel: "stable", TrustList: filepath.Join(root, "update.pub"), Logf: func(string, string, ...any) {}}
	releaseOnDisk(t, c, installed)
	if err := flip(c, installed); err != nil {
		t.Fatal(err)
	}
	return c
}

func releaseOnDisk(t *testing.T, c Config, version string) {
	t.Helper()
	dir := c.VersionDir(version)
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func trustDevice(t *testing.T, c Config) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeTrustList(t, c, pub)
	return priv
}

func writeTrustList(t *testing.T, c Config, pubKeys ...ed25519.PublicKey) {
	t.Helper()
	var b strings.Builder
	for _, k := range pubKeys {
		b.WriteString(base64.StdEncoding.EncodeToString(k) + "\n")
	}
	if err := os.WriteFile(c.TrustList, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func releaseFiles(version string) map[string]string {
	return map[string]string{
		"VERSION":     version + "\n",
		"run.sh":      "#!/bin/sh\necho " + version + "\n",
		"app/main.py": "# app " + version + "\n",
	}
}

func signedManifest(t *testing.T, priv ed25519.PrivateKey, version, sum string) string {
	t.Helper()
	m := Manifest{Version: version, SHA256: sum}
	if priv != nil {
		m.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sum)))
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func buildRelease(t *testing.T, version string) (artifact []byte, sum string) {
	t.Helper()
	artifact = zipOf(t, releaseFiles(version), nil)
	return artifact, sha256hex(artifact)
}

func buildSignedRelease(t *testing.T, priv ed25519.PrivateKey, version string) (Step, []byte) {
	t.Helper()
	artifact := zipOf(t, release(priv, releaseFiles(version)), nil)
	sum := sha256hex(artifact)
	return Step{
		ID: version + "-full", Version: version, Kind: "full",
		SizeBytes: int64(len(artifact)), SHA256: sum,
		Manifest: signedManifest(t, priv, version, sum),
	}, artifact
}

func zipOf(t *testing.T, files map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, body string, mode os.FileMode) {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for n, body := range files {
		mode := os.FileMode(0o644)
		if strings.HasPrefix(n, "bin/") || strings.HasSuffix(n, ".sh") {
			mode = 0o755
		}
		add(n, body, mode)
	}
	for n, target := range links {
		add(n, target, os.ModeSymlink|0o777)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sumsOf(files map[string]string) string {
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(sha256hex([]byte(files[n])) + "  ./" + n + "\n")
	}
	return b.String()
}

func release(priv ed25519.PrivateKey, files map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range files {
		out[k] = v
	}
	sums := sumsOf(files)
	out["SHA256SUMS"] = sums
	out["SHA256SUMS.sig"] = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sums))) + "\n"
	return out
}

// newFeed is a backend answering /v1/updates with `steps` and serving their artifacts.
func newFeed(t *testing.T, steps []Step, artifacts map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/v1/updates", func(w http.ResponseWriter, r *http.Request) {
		feed := Feed{Current: r.URL.Query().Get("version"), Steps: append([]Step(nil), steps...)}
		feed.Latest = feed.Current
		if len(steps) > 0 {
			feed.Latest = steps[len(steps)-1].Version
		}
		for i := range feed.Steps {
			feed.Steps[i].Download = base + "/artifacts/" + feed.Steps[i].ID
		}
		_ = writeEnvelope(w, feed)
	})
	mux.HandleFunc("/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		body, ok := artifacts[strings.TrimPrefix(r.URL.Path, "/artifacts/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	t.Cleanup(srv.Close)
	return srv
}

func mustTrustedKeys(t *testing.T, c Config) []TrustedKey {
	t.Helper()
	keys, err := LoadTrustList(c.TrustList)
	if err != nil {
		t.Fatalf("loading the trust list: %v", err)
	}
	return keys
}

const goodSum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
