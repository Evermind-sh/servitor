package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A static feed carrying a patch from a base outside the version grammar (an early "0.8") still offers its full
// release: the patch is dropped, not the card refused. A card holding only such a patch is no update.
func TestStaticFeedSkipsAPatchFromALooseBase(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(steps string) {
		feed := `{"ok":true,"data":{"latest":"0.9.0","steps":[` + steps + `]}}`
		if err := os.WriteFile(filepath.Join(dir, "v1", "updates.json"), []byte(feed), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	patch := `{"id":"0.9.0-patch-0.8","version":"0.9.0","kind":"patch","fromVersion":"0.8","sizeBytes":1,` +
		`"sha256":"` + strings.Repeat("a", 64) + `","manifest":"{}","download":"0.9.0-patch-0.8.zip"}`
	full := `{"id":"0.9.0-full","version":"0.9.0","kind":"full","fromVersion":null,"sizeBytes":1,` +
		`"sha256":"` + strings.Repeat("b", 64) + `","manifest":"{}","download":"0.9.0-full.zip"}`
	c := newDevice(t, "0.8")
	c.BaseURL = "file://" + dir

	write(patch + "," + full)
	feed, err := New(c).FetchFeed("0.8", true)
	if err != nil {
		t.Fatalf("FetchFeed: %v", err)
	}
	if len(feed.Steps) != 1 || feed.Steps[0].ID != "0.9.0-full" {
		t.Fatalf("got %+v, want only the full release", feed.Steps)
	}

	write(patch)
	feed, err = New(c).FetchFeed("0.8", true)
	if err != nil {
		t.Fatalf("a card with only an unusable patch is no update, not a failure: %v", err)
	}
	if len(feed.Steps) != 0 {
		t.Fatalf("want no steps, got %+v", feed.Steps)
	}

	// A patch naming no base at all is still a malformed feed.
	write(strings.Replace(patch, `"fromVersion":"0.8"`, `"fromVersion":null`, 1))
	if _, err := New(c).FetchFeed("0.8", true); !errors.Is(err, ErrBadFeed) {
		t.Fatalf("patch with no base: err = %v, want ErrBadFeed", err)
	}
}

// Rollback reaches a release installed under a loose version (before the grammar existed), and records the release it
// left as rejected when asked.
func TestRollbackToALooseVersion(t *testing.T) {
	c := newDevice(t, "0.8")
	releaseOnDisk(t, c, "0.9.0")
	if err := flip(c, "0.9.0"); err != nil {
		t.Fatal(err)
	}
	u := New(c)
	if err := u.Rollback("0.8", RollbackOptions{Reject: true}); err != nil {
		t.Fatalf("rollback to 0.8: %v", err)
	}
	if got := u.Installed(); got != "0.8" {
		t.Fatalf("installed = %q, want 0.8", got)
	}
	if !rejected(c)["0.9.0"] {
		t.Fatal("the release rolled back from was not recorded as rejected")
	}
}

// Rollback refuses names that are not an installed release directory, loose or not.
func TestRollbackRefusesWhatIsNotInstalled(t *testing.T) {
	c := newDevice(t, "0.2.0")
	if err := os.WriteFile(filepath.Join(c.Root, "v0.7"), []byte("a file, not a release"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"", "0.1.0", "0.7", "../0.2.0", "0.2.0/..", "x/y", "-rf"} {
		if err := New(c).Rollback(v, RollbackOptions{}); err == nil {
			t.Fatalf("rollback %q succeeded", v)
		}
	}
	if got := installedVersion(c); got != "0.2.0" {
		t.Fatalf("installed = %q after refused rollbacks", got)
	}
}

// Reinstalling the release that is already current is not a new install: a live trial, its boot count and the
// rejected list must all survive it.
func TestSameVersionReapplyKeepsTheTrial(t *testing.T) {
	c := newDevice(t, "0.9.0")
	releaseOnDisk(t, c, "0.8.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		c.trialPath():      "0.9.0 0.8.0\n",
		c.trialBootsPath(): "2\n",
		c.rejectedPath():   "0.9.1\n",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := State{Installed: "0.9.0"}
	if err := New(c).installRelease("0.9.0", "0.9.0", &s); err != nil {
		t.Fatalf("reapply: %v", err)
	}
	for p, want := range files {
		if raw, _ := os.ReadFile(p); string(raw) != want {
			t.Fatalf("%s = %q after a same-version reapply, want %q", filepath.Base(p), raw, want)
		}
	}
}

type failingTier struct{ committed int }

func (f *failingTier) Plan(*Updater, *State, string, bool) (TierPlan, error) { return nil, nil }
func (f *failingTier) Install(*Updater, *State, TierPlan, []TrustedKey) (bool, error) {
	return false, nil
}
func (f *failingTier) Committed(*Updater, *State) error {
	f.committed++
	return errors.New("tier content did not follow")
}
func (f *failingTier) Prune(*Updater, string) []string      { return nil }
func (f *failingTier) AfterRollback(*Updater, string) error { return nil }
func (f *failingTier) Refresh(*Updater, *State)             {}

// A Tier whose post-switch work fails leaves the accepted release current and its trial open, so the boot stub can
// still roll back a release that turns out not to start.
func TestFailingTierCommittedKeepsTheTrial(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	step, artifact := buildSignedRelease(t, priv, "0.2.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	tier := &failingTier{}
	c.Tier = tier
	_ = cmdApply(c)
	if tier.committed != 1 {
		t.Fatalf("Tier.Committed ran %d times, want 1", tier.committed)
	}
	if got := installedVersion(c); got != "0.2.0" {
		t.Fatalf("installed = %q, want the accepted 0.2.0", got)
	}
	if raw, _ := os.ReadFile(c.trialPath()); string(raw) != "0.2.0 0.1.0\n" {
		t.Fatalf("updates/trial = %q, want the trial kept", raw)
	}
}

// GetJSON retries a 5xx like the feed does, and gives a lasting one back as an *HTTPStatusError. A 4xx is not retried.
func TestGetJSONRetriesServerErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case r.URL.Path == "/flaky" && calls < 3:
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/bad":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"code":"bad","error":"no"}`))
		default:
			_ = writeEnvelope(w, map[string]string{"hello": "world"})
		}
	}))
	t.Cleanup(srv.Close)

	_, data, _, err := GetJSON(srv.URL+"/flaky", true)
	if err != nil || !strings.Contains(string(data), "world") || calls != 3 {
		t.Fatalf("flaky: data=%s err=%v calls=%d", data, err, calls)
	}

	calls = 0
	_, _, _, err = GetJSON(srv.URL+"/down", false)
	var status *HTTPStatusError
	if !errors.As(err, &status) || status.Status != http.StatusServiceUnavailable || calls != CheckRetries+1 {
		t.Fatalf("down: err=%v calls=%d", err, calls)
	}

	calls = 0
	if _, _, _, err = GetJSON(srv.URL+"/bad", true); err == nil || calls != 1 {
		t.Fatalf("bad: err=%v calls=%d, want one call and an error", err, calls)
	}
}

// A step naming no download can still finish from a verified tree already on disk (a retry after a flip that did not
// happen); one that would need fetching, or whose tree on disk no longer verifies, is a bad feed and the tree is left.
func TestInstallTreeWithoutADownload(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)
	keys, err := LoadTrustList(c.TrustList)
	if err != nil {
		t.Fatal(err)
	}
	step, artifact := buildSignedRelease(t, priv, "0.2.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{step.ID: artifact})
	c.BaseURL = srv.URL
	if err := cmdDownload(c); err != nil {
		t.Fatalf("download: %v", err)
	}
	u := New(c)
	tree := TreeInstall{What: "install", Label: "release", Dir: c.VersionDir("0.2.0"), Version: "0.2.0"}
	if signed, err := u.InstallTree(tree, keys, nil, nil); err != nil || !signed {
		t.Fatalf("reuse without a download: signed=%v err=%v", signed, err)
	}

	if err := os.WriteFile(filepath.Join(c.VersionDir("0.2.0"), "run.sh"), []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := u.InstallTree(tree, keys, nil, nil); !errors.Is(err, ErrBadFeed) {
		t.Fatalf("changed tree without a download: err = %v, want ErrBadFeed", err)
	}
	if !fileExists(c.VersionDir("0.2.0")) {
		t.Fatal("the tree was removed although nothing could replace it")
	}

	fresh := TreeInstall{What: "install", Label: "release", Dir: c.VersionDir("0.3.0"), Version: "0.3.0"}
	if _, err := u.InstallTree(fresh, keys, nil, nil); !errors.Is(err, ErrBadFeed) {
		t.Fatalf("nothing on disk and no download: err = %v, want ErrBadFeed", err)
	}
}
