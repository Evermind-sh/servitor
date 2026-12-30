package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// Every flip opens a trial naming the new release and the one it replaced, which is what the boot stub rolls back to.
func TestApplyOpensATrial(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	step, artifact := buildSignedRelease(t, priv, "0.2.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// a count left by an earlier trial must not carry into this one
	if err := os.WriteFile(c.trialBootsPath(), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if raw, _ := os.ReadFile(c.trialPath()); string(raw) != "0.2.0 0.1.0\n" {
		t.Fatalf("updates/trial = %q, want \"0.2.0 0.1.0\"", raw)
	}
	if fileExists(c.trialBootsPath()) {
		t.Fatal("the previous trial's boot count survived")
	}
}

// The ready path ("Restart to install") opens one too.
func TestApplyReadyOpensATrial(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	step, artifact := buildSignedRelease(t, priv, "0.2.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	if err := cmdDownload(c); err != nil {
		t.Fatalf("download: %v", err)
	}
	if fileExists(c.trialPath()) {
		t.Fatal("a download that flipped nothing opened a trial")
	}
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if raw, _ := os.ReadFile(c.trialPath()); string(raw) != "0.2.0 0.1.0\n" {
		t.Fatalf("updates/trial = %q", raw)
	}
}

// A newer install replaces a live trial. If its flip fails, the release still current must keep the trial and boot count
// that protect it, and the rejected list must not be edited by the install that did not happen.
func TestInstallReleaseRestoresThePreviousTrialWhenTheFlipFails(t *testing.T) {
	c := newDevice(t, "0.9.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		c.trialPath():      "0.9.0 0.8.0\n",
		c.trialBootsPath(): "2\n",
		c.rejectedPath():   "0.8.5\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// a non-empty directory where the symlink would go makes the flip fail
	if err := os.Remove(c.CurrentDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.CurrentDir(), "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := New(c).installRelease("0.9.1", "0.9.0", &State{}); err == nil {
		t.Fatal("want the flip to fail")
	}
	for _, f := range []struct{ path, want string }{
		{c.trialPath(), "0.9.0 0.8.0\n"},
		{c.trialBootsPath(), "2\n"},
		{c.rejectedPath(), "0.8.5\n"},
	} {
		if raw, err := os.ReadFile(f.path); err != nil || string(raw) != f.want {
			t.Fatalf("%s = %q (%v), want %q restored", f.path, raw, err, f.want)
		}
	}
}

// If the flip itself fails, `current` never moved, so the trial is closed again: the old release must not be counted
// against a version that never installed.
func TestInstallReleaseClosesTheTrialWhenTheFlipFails(t *testing.T) {
	c := newDevice(t, "0.1.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// a non-empty directory where the symlink would go makes the rename fail
	if err := os.Remove(c.CurrentDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.CurrentDir(), "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := New(c).installRelease("0.2.0", "0.1.0", &State{}); err == nil {
		t.Fatal("want the flip to fail")
	}
	if fileExists(c.trialPath()) || fileExists(c.trialBootsPath()) {
		t.Fatal("a failed flip left its trial behind")
	}
}

// A trial written before a flip that never happened must not stand in the way: current is still the old release, and
// the next apply installs the new one normally, with a fresh trial and no rejection. The boot stub discards the stale
// file (case 15 of test-boot-stub.sh); this is the updater's half.
func TestStaleTrialDoesNotBlockTheNextApply(t *testing.T) {
	c := newDevice(t, "0.8.0")
	priv := trustDevice(t, c)
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.trialPath(), []byte("0.9.0 0.8.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	step, artifact := buildSignedRelease(t, priv, "0.9.0")
	c.BaseURL = newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact}).URL
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply over a stale trial: %v", err)
	}
	if got := installedVersion(c); got != "0.9.0" {
		t.Fatalf("installed %q, want 0.9.0", got)
	}
	if raw, _ := os.ReadFile(c.trialPath()); string(raw) != "0.9.0 0.8.0\n" {
		t.Fatalf("trial = %q, want a fresh \"0.9.0 0.8.0\"", raw)
	}
	if rejected(c)["0.9.0"] {
		t.Fatal("the stale trial rejected the release it never ran")
	}
}

// With nothing to roll back to there is no trial.
func TestOpenTrialWithNoPreviousRelease(t *testing.T) {
	c := newDevice(t, "0.1.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.trialPath(), []byte("0.0.9 0.0.8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	openTrial(c, "0.1.0", "")
	if fileExists(c.trialPath()) {
		t.Fatal("a trial was left open with no release to roll back to")
	}
}

// A release the stub rolled back from is not offered again, so the device does not install, fail and roll back in a
// circle; a newer release is offered as usual.
func TestFeedSkipsARejectedRelease(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	bad, badArtifact := buildSignedRelease(t, priv, "0.2.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.rejectedPath(), []byte("0.1.5\n0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newFeed(t, []Step{bad}, map[string][]byte{bad.ID: badArtifact})
	c.BaseURL = srv.URL
	if err := cmdApply(c); err != ErrNoUpdate {
		t.Fatalf("apply with only a rejected release = %v, want ErrNoUpdate", err)
	}
	if installedVersion(c) != "0.1.0" {
		t.Fatal("the rejected release was installed")
	}
	if err := cmdCheck(c); err != nil {
		t.Fatal(err)
	}
	if s := readState(c); s.Update {
		t.Fatalf("check offered the rejected release: %+v", s)
	}

	good, goodArtifact := buildSignedRelease(t, priv, "0.2.1")
	srv2 := newFeed(t, []Step{good}, map[string][]byte{good.ID: goodArtifact})
	c.BaseURL = srv2.URL
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply of a newer release: %v", err)
	}
	if installedVersion(c) != "0.2.1" {
		t.Fatalf("installed %s, want 0.2.1", installedVersion(c))
	}
}

func TestRejectedIgnoresBlankLines(t *testing.T) {
	c := newDevice(t, "0.1.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.rejectedPath(), []byte("\n 0.3.0 \n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := rejected(c)
	if len(got) != 1 || !got["0.3.0"] {
		t.Fatalf("rejected = %v", got)
	}
}

// The rejected list cannot strand a device: once a newer release installs, every rejected version at or below it is
// forgotten (none of them could be offered again anyway), and one above it is kept.
func TestApplyForgetsRejectedVersionsItHasPassed(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.rejectedPath(), []byte("0.2.0\n0.1.5\n0.4.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	step, artifact := buildSignedRelease(t, priv, "0.3.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if raw, _ := os.ReadFile(c.rejectedPath()); string(raw) != "0.4.0\n" {
		t.Fatalf("updates/rejected = %q, want only 0.4.0", raw)
	}
	forgetRejectedUpTo(c, "0.4.0")
	if fileExists(c.rejectedPath()) {
		t.Fatal("an empty rejected list was left behind")
	}
}
