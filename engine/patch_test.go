package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func baseFiles() map[string]string {
	return map[string]string{
		"VERSION":           "0.1.0\n",
		"supervisor.sh":     "#!/bin/sh\n",
		"game/main.lua":     "-- game 0.1.0\n",
		"game/old.lua":      "-- dropped in 0.2.0\n",
		"frontend/main.lua": "-- launcher\n",
		"bin/run":           "#!/bin/sh\n",
		"bin/runtime":       "\x7fELF runtime",
	}
}

func nextFiles() map[string]string {
	f := baseFiles()
	f["VERSION"] = "0.2.0\n"
	f["game/main.lua"] = "-- game 0.2.0\n"
	f["game/new.lua"] = "-- added in 0.2.0\n"
	delete(f, "game/old.lua")
	return f
}

// patchDevice is a device on a signed 0.1.0 (installed from a full archive, so its tree verifies) and a feed offering
// the 0.1.0 -> 0.2.0 patch built by `build`, which gets the full 0.2.0 file set and returns the patch's files.
func patchDevice(t *testing.T, build func(full map[string]string) map[string]string) (Config, Step) {
	t.Helper()
	c := newDevice(t, "0.0.9")
	priv := trustDevice(t, c)
	links := map[string]string{"game/assets": "../../assets/current"}
	baseZip := filepath.Join(t.TempDir(), "base.zip")
	if err := os.WriteFile(baseZip, zipOf(t, release(priv, baseFiles()), links), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.VersionDir("0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(baseZip, c.VersionDir("0.1.0"), c.limits()); err != nil {
		t.Fatal(err)
	}
	if err := flip(c, "0.1.0"); err != nil {
		t.Fatal(err)
	}
	artifact := zipOf(t, build(release(priv, nextFiles())), links)
	from := "0.1.0"
	sum := sha256hex(artifact)
	step := Step{ID: "0.2.0-patch-0.1.0", Version: "0.2.0", Kind: KindPatch, FromVersion: &from,
		SizeBytes: int64(len(artifact)), SHA256: sum, Manifest: signedManifest(t, priv, "0.2.0", sum)}
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	return c, step
}

// onlyChanged is what make-patch.sh ships: the files whose hash changed or that are new, plus the signed sums and VERSION.
func onlyChanged(full map[string]string) map[string]string {
	base := baseFiles()
	out := map[string]string{}
	for n, body := range full {
		if old, ok := base[n]; !ok || old != body || n == "SHA256SUMS" || n == "SHA256SUMS.sig" || n == "VERSION" {
			out[n] = body
		}
	}
	return out
}

func TestApplyInstallsAPatch(t *testing.T) {
	c, _ := patchDevice(t, onlyChanged)
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if installedVersion(c) != "0.2.0" {
		t.Fatalf("installed %q, want 0.2.0", installedVersion(c))
	}
	if status, _ := VerifyTree(c.CurrentDir(), mustTrustedKeys(t, c)); status != TreeVerified {
		t.Fatalf("the patched tree is %s, want verified", status)
	}
	dir := c.VersionDir("0.2.0")
	for name, want := range nextFiles() {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q %v, want %q", name, got, err, want)
		}
	}
	if fileExists(filepath.Join(dir, "game", "old.lua")) {
		t.Fatal("a file 0.2.0 dropped is still there")
	}
	if link, err := os.Readlink(filepath.Join(dir, "game", "assets")); err != nil || link != "../../assets/current" {
		t.Fatalf("game/assets = %q %v", link, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil || info.Mode()&0o111 == 0 {
		t.Fatalf("bin/run lost its executable bit: %v", err)
	}
	// the rollback target is untouched, including the file the patch replaced (it was hardlinked, then unlinked)
	if got, _ := os.ReadFile(filepath.Join(c.VersionDir("0.1.0"), "game", "main.lua")); string(got) != "-- game 0.1.0\n" {
		t.Fatalf("the patch rewrote the base release's game/main.lua: %q", got)
	}
	if status, _ := VerifyTree(c.VersionDir("0.1.0"), mustTrustedKeys(t, c)); status != TreeVerified {
		t.Fatalf("the base release is %s after the patch, want verified", status)
	}
}

// A base that does not verify is refused, not patched into a damaged release, and nothing moves.
func TestApplyRefusesAPatchOverADamagedBase(t *testing.T) {
	c, _ := patchDevice(t, onlyChanged)
	if err := os.WriteFile(filepath.Join(c.VersionDir("0.1.0"), "bin", "runtime"), []byte("damaged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cmdApply(c); !errors.Is(err, ErrPatchBase) {
		t.Fatalf("apply = %v, want ErrPatchBase", err)
	}
	if installedVersion(c) != "0.1.0" || fileExists(c.VersionDir("0.2.0")) || fileExists(c.StagingDir()) {
		t.Fatal("a refused patch left something behind or moved current")
	}
	if s := readState(c); s.Reason != DefaultReason(ErrPatchBase) {
		t.Fatalf("reason %q", s.Reason)
	}
}

// A patch that leaves out a file it changed produces a tree whose hashes do not match its signature: refused.
func TestApplyRefusesAPatchMissingAChangedFile(t *testing.T) {
	c, _ := patchDevice(t, func(full map[string]string) map[string]string {
		out := onlyChanged(full)
		delete(out, "game/new.lua")
		return out
	})
	if err := cmdApply(c); !errors.Is(err, ErrTreeChanged) {
		t.Fatalf("apply = %v, want ErrTreeChanged", err)
	}
	if installedVersion(c) != "0.1.0" {
		t.Fatal("current moved")
	}
}

// A patch with no signed SHA256SUMS cannot vouch for the files it did not carry: refused.
func TestApplyRefusesAnUnsignedPatch(t *testing.T) {
	c, _ := patchDevice(t, func(full map[string]string) map[string]string {
		out := onlyChanged(full)
		delete(out, "SHA256SUMS.sig")
		return out
	})
	if err := cmdApply(c); !errors.Is(err, ErrTreeChanged) {
		t.Fatalf("apply = %v, want ErrTreeChanged", err)
	}
}

// The base must be installed at all.
func TestApplyPatchWithoutItsBase(t *testing.T) {
	c, _ := patchDevice(t, onlyChanged)
	keys := mustTrustedKeys(t, c)
	from := "0.1.0"
	err := New(c).applyPatch(Step{ID: "x", Version: "0.2.0", Kind: KindPatch, FromVersion: &from}, "unused", t.TempDir(), keys)
	if errors.Is(err, ErrPatchBase) {
		t.Fatalf("an installed, verified base was refused: %v", err) // it fails later, on the artifact, not on the base
	}
	missing := "0.0.5"
	err = New(c).applyPatch(Step{ID: "x", Version: "0.2.0", Kind: KindPatch, FromVersion: &missing}, "unused", t.TempDir(), keys)
	if !errors.Is(err, ErrPatchBase) {
		t.Fatalf("a missing base = %v, want ErrPatchBase", err)
	}
	if err := New(c).applyPatch(Step{ID: "x", Version: "0.2.0", Kind: KindPatch}, "unused", t.TempDir(), keys); !errors.Is(err, ErrBadFeed) {
		t.Fatalf("no fromVersion = %v, want ErrBadFeed", err)
	}
}

// The feed must chain patches from what is installed, and name only kinds the updater knows.
func TestCheckStepsPatchChain(t *testing.T) {
	v := func(s string) *string { return &s }
	ok := []Step{
		{ID: "0.2.0-patch", Version: "0.2.0", Kind: KindPatch, FromVersion: v("0.1.0"), SHA256: goodSum},
		{ID: "0.3.0-patch", Version: "0.3.0", Kind: KindPatch, FromVersion: v("0.2.0"), SHA256: goodSum},
	}
	if err := CheckSteps("0.1.0", ok); err != nil {
		t.Fatalf("a good chain was refused: %v", err)
	}
	for _, bad := range [][]Step{
		{{ID: "a", Version: "0.2.0", Kind: KindPatch, FromVersion: v("0.0.9"), SHA256: goodSum}},
		{{ID: "a", Version: "0.2.0", Kind: KindPatch, SHA256: goodSum}},
		{{ID: "a", Version: "0.2.0", Kind: KindPatch, FromVersion: v("../x"), SHA256: goodSum}},
		{{ID: "a", Version: "0.2.0", Kind: "delta", SHA256: goodSum}},
		{ok[1]},
	} {
		if err := CheckSteps("0.1.0", bad); !errors.Is(err, ErrBadFeed) {
			t.Errorf("%+v: checkSteps = %v, want ErrBadFeed", bad, err)
		}
	}
}

// The copy that stands in for a hardlink keeps the bytes and the executable bit, and only that bit.
func TestCopyFileKeepsBytesAndTheExecutableBit(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []os.FileMode{0o700, 0o600} {
		src := filepath.Join(dir, "src")
		os.Remove(src)
		if err := os.WriteFile(src, []byte("runtime"), mode); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, "dst")
		os.Remove(dst)
		if err := copyFile(src, dst); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(dst)
		want := os.FileMode(0o644)
		if mode&0o100 != 0 {
			want = 0o755
		}
		if got, _ := os.ReadFile(dst); string(got) != "runtime" || info.Mode().Perm() != want {
			t.Fatalf("copy of %o: %q mode %o, want mode %o", mode, got, info.Mode().Perm(), want)
		}
	}
	if err := copyFile(filepath.Join(dir, "missing"), filepath.Join(dir, "x")); err == nil {
		t.Fatal("copying a missing file succeeded")
	}
}

// A patch must carry SHA256SUMS: without it there is no list of what the new release holds.
func TestDropUnlistedNeedsSHA256SUMS(t *testing.T) {
	if err := dropUnlisted(t.TempDir()); !errors.Is(err, ErrTreeChanged) {
		t.Fatalf("dropUnlisted = %v, want ErrTreeChanged", err)
	}
}

// The unsigned harness (no trust list, AllowUnsigned) can apply a patch, recorded as unsigned; without the
// escape a patch with no trust list is refused like any install.
func TestPatchWithNoTrustList(t *testing.T) {
	c, _ := patchDevice(t, onlyChanged)
	feed, err := New(c).FetchFeed("0.1.0", true)
	if err != nil || len(feed.Steps) != 1 {
		t.Fatalf("fetchFeed: %v %+v", err, feed)
	}
	step := feed.Steps[0]
	artifact := filepath.Join(t.TempDir(), "p.zip")
	if err := Download(step.Download, artifact, nil); err != nil {
		t.Fatal(err)
	}
	if err := New(c).applyPatch(step, artifact, t.TempDir(), nil); !errors.Is(err, ErrNoTrustList) {
		t.Fatalf("no trust list = %v, want ErrNoTrustList", err)
	}
	c.AllowUnsigned = true
	staging := t.TempDir()
	if err := New(c).applyPatch(step, artifact, staging, nil); err != nil {
		t.Fatalf("the unsigned harness could not patch: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(staging, "game", "new.lua")); string(got) != "-- added in 0.2.0\n" {
		t.Fatalf("game/new.lua = %q", got)
	}
}
