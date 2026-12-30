package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Evermind-sh/servitor/engine"
)

func init() {
	engine.Sync = func() {}
}

func zipRelease(t *testing.T, version string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{"VERSION": version + "\n", "app/run": "#!/bin/sh\n"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), version+".zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func call(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := cli(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

// hook writes a script that appends its name and environment to log, failing when the file `fail` exists.
func hook(t *testing.T, dir, name, log string) []string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\necho \"" + name + " VERSION=$VERSION PREVIOUS=$PREVIOUS OPERATION=$OPERATION TARGET=$TARGET HOME=$HOME\" >> " + log + "\n" +
		"[ ! -e " + filepath.Join(dir, name+".fail") + " ]\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

func TestConfigModeRoundTrip(t *testing.T) {
	work := t.TempDir()
	root := filepath.Join(work, "root")
	feed := filepath.Join(work, "feed")
	secret, public := filepath.Join(work, "signing.key"), filepath.Join(work, "update.pub")
	if code, out, errOut := call(t, "keygen", secret, public); code != 0 || len(strings.TrimSpace(out)) != 16 {
		t.Fatalf("keygen = %d %q %q", code, out, errOut)
	}
	// The install starts on 1.0.0.
	if err := os.MkdirAll(filepath.Join(root, "v1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "v1.0.0", "VERSION"), []byte("1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "v1.0.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(work, "hooks.log")
	hooks := filepath.Join(work, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	fc := engine.FileConfig{
		Product: "table", Platform: "pi5", Channel: "stable", Root: root, Feed: "file://" + feed, PublicKey: public,
		TrialBoots: 1,
		Hooks: engine.FileHooks{
			Preflight: hook(t, hooks, "preflight", log), Stop: hook(t, hooks, "stop", log), Start: hook(t, hooks, "start", log),
			Health: hook(t, hooks, "health", log), Committed: hook(t, hooks, "committed", log),
		},
	}
	raw, _ := json.Marshal(fc)
	config := filepath.Join(work, "update.json")
	if err := os.WriteFile(config, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	if code, _, errOut := call(t, "--config", config, "apply"); code != engine.ExitNoUpdate {
		t.Fatalf("apply with nothing published = %d %s", code, errOut)
	}
	code, out, errOut := call(t, "publish", "--key", secret, "--archive", zipRelease(t, "1.1.0"), "--version", "1.1.0",
		"--product", "table", "--platform", "pi5", "--channel", "stable", "--out", feed)
	if code != 0 || !strings.HasPrefix(out, "published 1.1.0 1.1.0-full.zip ") {
		t.Fatalf("publish = %d %q %q", code, out, errOut)
	}
	// verify --manifest checks what was published with the device's own code.
	var env struct {
		Data engine.Feed `json:"data"`
	}
	body, _ := os.ReadFile(filepath.Join(feed, "v1", "updates.json"))
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data.Steps) != 1 {
		t.Fatalf("updates.json = %s", body)
	}
	manifest := filepath.Join(work, "manifest.json")
	_ = os.WriteFile(manifest, []byte(env.Data.Steps[0].Manifest), 0o644)
	if code, out, _ := call(t, "verify", "--manifest", public, manifest); code != 0 || len(strings.TrimSpace(out)) != 16 {
		t.Fatalf("verify --manifest = %d %q", code, out)
	}

	// The preflight hook refuses: nothing runs, exit 69.
	_ = os.WriteFile(filepath.Join(hooks, "preflight.fail"), nil, 0o644)
	if code, _, _ := call(t, "--config", config, "apply"); code != engine.ExitBusy {
		t.Fatalf("a refused apply = %d, want 69", code)
	}
	_ = os.Remove(filepath.Join(hooks, "preflight.fail"))

	if code, _, errOut := call(t, "--config", config, "check"); code != 0 {
		t.Fatalf("check = %d %s", code, errOut)
	}
	_, out, _ = call(t, "--config", config, "status")
	var s engine.State
	if err := json.Unmarshal([]byte(out), &s); err != nil || s.Phase != engine.PhaseAvailable || s.Available != "1.1.0" {
		t.Fatalf("status = %s", out)
	}
	if code, _, errOut := call(t, "--config", config, "apply"); code != 0 {
		t.Fatalf("apply = %d %s", code, errOut)
	}
	if _, out, _ := call(t, "--config", config, "version"); strings.TrimSpace(out) != "1.1.0" {
		t.Fatalf("version = %q", out)
	}
	logged, _ := os.ReadFile(log)
	want := []string{
		"preflight VERSION= PREVIOUS= OPERATION=apply TARGET= HOME=",
		"preflight VERSION= PREVIOUS= OPERATION=apply TARGET= HOME=",
		"stop VERSION=1.1.0 PREVIOUS=1.0.0 OPERATION= TARGET=" + root + "/v1.1.0 HOME=",
		"start VERSION=1.1.0 PREVIOUS=1.0.0 OPERATION= TARGET=" + root + "/v1.1.0 HOME=",
		"health VERSION=1.1.0 PREVIOUS=1.0.0 OPERATION= TARGET=" + root + "/v1.1.0 HOME=",
		"committed VERSION=1.1.0 PREVIOUS=1.0.0 OPERATION= TARGET=" + root + "/v1.1.0 HOME=",
	}
	// The first preflight line is the no-update apply, then the refused one.
	got := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if strings.Join(got[1:], "\n") != strings.Join(want, "\n") {
		t.Fatalf("hooks ran:\n%s\nwant (after the first):\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// rollback with no version goes back to the release this one replaced, and rejects 1.1.0.
	if code, _, errOut := call(t, "--config", config, "rollback"); code != 0 {
		t.Fatalf("rollback = %d %s", code, errOut)
	}
	if _, out, _ := call(t, "--config", config, "version"); strings.TrimSpace(out) != "1.0.0" {
		t.Fatalf("after rollback version = %q", out)
	}
	if code, _, _ := call(t, "--config", config, "apply"); code != engine.ExitNoUpdate {
		t.Fatalf("apply of a rejected release = %d, want 75", code)
	}

	// A failing health check leaves 1.0.0 current.
	call(t, "publish", "--key", secret, "--archive", zipRelease(t, "1.2.0"), "--version", "1.2.0",
		"--product", "table", "--platform", "pi5", "--channel", "stable", "--out", feed)
	_ = os.WriteFile(filepath.Join(hooks, "health.fail"), nil, 0o644)
	if code, _, _ := call(t, "--config", config, "apply"); code != engine.ExitFailed {
		t.Fatalf("apply with a failing health check = %d, want 1", code)
	}
	if _, out, _ := call(t, "--config", config, "version"); strings.TrimSpace(out) != "1.0.0" {
		t.Fatalf("after a failed health check version = %q", out)
	}
	if code, out, _ := call(t, "--config", config, "trial-boot"); code != 0 || !strings.HasPrefix(out, "none") {
		t.Fatalf("trial-boot = %d %q", code, out)
	}
}

func TestConfigModeRefusesBadConfig(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"relative root": `{"root":"opt","feed":"file:///x","public_key":"/k"}`,
		"unknown field": `{"root":"/opt","feed":"file:///x","public_key":"/k","shell":"rm -rf /"}`,
		"relative hook": `{"root":"/opt","feed":"file:///x","public_key":"/k","hooks":{"stop":["systemctl","stop"]}}`,
		"no key":        `{"root":"/opt","feed":"file:///x"}`,
		"ftp feed":      `{"root":"/opt","feed":"ftp://x","public_key":"/k"}`,
	} {
		path := filepath.Join(dir, "c.json")
		_ = os.WriteFile(path, []byte(body), 0o644)
		if code, _, _ := call(t, "--config", path, "check"); code != engine.ExitUsage {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}

func TestReleaseTools(t *testing.T) {
	dir := t.TempDir()
	secret, public := filepath.Join(dir, "s"), filepath.Join(dir, "p")
	if code, _, _ := call(t, "keygen", secret, public); code != 0 {
		t.Fatal("keygen")
	}
	_, id, _ := call(t, "keygen", "--id", public)
	_, idSecret, _ := call(t, "keygen", "--id-secret", secret)
	if id != idSecret || len(strings.TrimSpace(id)) != 16 {
		t.Fatalf("ids %q %q", id, idSecret)
	}
	file, sig := filepath.Join(dir, "SHA256SUMS"), filepath.Join(dir, "SHA256SUMS.sig")
	_ = os.WriteFile(file, []byte("sums\n"), 0o644)
	if code, _, _ := call(t, "sign", "--file", secret, file, sig); code != 0 {
		t.Fatal("sign")
	}
	if code, out, _ := call(t, "verify", "--file", public, file, sig); code != 0 || out != id {
		t.Fatalf("verify --file = %d %q", code, out)
	}
	_ = os.WriteFile(file, []byte("changed\n"), 0o644)
	if code, _, _ := call(t, "verify", "--file", public, file, sig); code != 1 {
		t.Fatal("a changed file verified")
	}
	if code, _, _ := call(t, "publish", "--key", secret); code != engine.ExitUsage {
		t.Fatal("publish without its flags")
	}
	if code, out, _ := call(t, "--version"); code != 0 || strings.TrimSpace(out) != "dev" {
		t.Fatalf("--version = %q", out)
	}
}
