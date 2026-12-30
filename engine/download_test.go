package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// rangeServer serves `body` honouring a Range request, and records how many range requests it saw. A 200 with the whole
// body is served when there is no Range header, which is what a real backend does.
func rangeServer(t *testing.T, body []byte) (srv *httptest.Server, ranges *int32) {
	t.Helper()
	var n int32
	mux := http.NewServeMux()
	mux.HandleFunc("/artifact", func(w http.ResponseWriter, r *http.Request) {
		if start := rangeStart(r); start > 0 {
			atomic.AddInt32(&n, 1)
			w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-int(start)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body[start:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &n
}

// rangeStart reads a `Range: bytes=<start>-` header, or 0.
func rangeStart(r *http.Request) int64 {
	h := r.Header.Get("Range")
	if !strings.HasPrefix(h, "bytes=") {
		return 0
	}
	end := strings.TrimSuffix(strings.TrimPrefix(h, "bytes="), "-")
	n, err := strconv.ParseInt(end, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// A partial file plus a server that honours Range resumes instead of starting over.
func TestDownloadResumesFromPartialFile(t *testing.T) {
	body := []byte(strings.Repeat("release", 4000)) // 28 KB, enough to be a few reads
	srv, ranges := rangeServer(t, body)
	dest := filepath.Join(t.TempDir(), "artifact.zip")
	// Prime the file with the first 10 KB.
	half := int64(10_000)
	if err := os.WriteFile(dest, body[:half], 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Download(srv.URL+"/artifact", dest, nil); err != nil {
		t.Fatalf("download: %v", err)
	}
	if got := atomic.LoadInt32(ranges); got != 1 {
		t.Fatalf("the server saw %d range requests, want 1", got)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Fatalf("resumed file is %d bytes, want %d", len(got), len(body))
	}
}

// A 200 (the server ignored the Range) means start over, not append onto the partial.
func TestDownloadServerIgnoringRangeStartsOver(t *testing.T) {
	body := []byte("the whole artifact, from the top")
	mux := http.NewServeMux()
	mux.HandleFunc("/artifact", func(w http.ResponseWriter, r *http.Request) {
		// Ignore Range entirely: a 200 with the whole body.
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "artifact.zip")
	if err := os.WriteFile(dest, []byte("stale partial bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Download(srv.URL+"/artifact", dest, nil); err != nil {
		t.Fatalf("download: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != string(body) {
		t.Fatalf("a 200 did not restart the file: %q", got)
	}
}

// The stall watchdog aborts an attempt that stops delivering bytes, with the typed stall error that maps to the "pick up
// where it left off" reason.
func TestDownloadStallAborts(t *testing.T) {
	// Tiny window so the test is fast.
	oldStall := DownloadStall
	oldBackoffs := DownloadBackoffs
	DownloadStall = 50 * time.Millisecond
	DownloadBackoffs = nil
	defer func() { DownloadStall, DownloadBackoffs = oldStall, oldBackoffs }()

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		_, _ = w.Write([]byte("first bytes"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(2 * time.Second) // longer than the stall window
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "artifact.zip")
	err := Download(srv.URL+"/slow", dest, nil)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("a stalled download = %v, want ErrStalled", err)
	}
	// The partial bytes stay on disk so the next attempt resumes.
	if info, statErr := os.Stat(dest); statErr != nil || info.Size() == 0 {
		t.Fatalf("the partial download was not kept: %v", statErr)
	}
}

// download → apply: the second call flips without asking the server for the artifact again.
func TestDownloadThenApplyFlipsWithoutRedownloading(t *testing.T) {
	c := newDevice(t, "0.1.0")
	priv := trustDevice(t, c)

	var downloads int32
	step, artifact := buildSignedRelease(t, priv, "0.2.0")
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/v1/updates", func(w http.ResponseWriter, r *http.Request) {
		feed := Feed{Current: "0.1.0", Latest: "0.2.0", Steps: []Step{step}}
		feed.Steps[0].Download = base + "/artifacts/0.2.0-full"
		_ = writeEnvelope(w, feed)
	})
	mux.HandleFunc("/artifacts/0.2.0-full", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&downloads, 1)
		w.Write(artifact)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	c.BaseURL = srv.URL

	// download stages the release and leaves the status `ready`, current unchanged.
	if err := cmdDownload(c); err != nil {
		t.Fatalf("download: %v", err)
	}
	if got := installedVersion(c); got != "0.1.0" {
		t.Fatalf("download flipped current to %q", got)
	}
	s := readState(c)
	if s.Phase != PhaseReady || s.Ready != "0.2.0" {
		t.Fatalf("download status = phase %q ready %q, want ready/0.2.0", s.Phase, s.Ready)
	}
	if atomic.LoadInt32(&downloads) != 1 {
		t.Fatalf("the artifact was fetched %d times on download, want 1", atomic.LoadInt32(&downloads))
	}

	// apply sees ready == the feed's final version and the tree verifies: it flips, no second download.
	if err := cmdApply(c); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := installedVersion(c); got != "0.2.0" {
		t.Fatalf("apply did not flip current: %q", got)
	}
	if got := atomic.LoadInt32(&downloads); got != 1 {
		t.Fatalf("apply re-downloaded the artifact (%d fetches, want 1)", got)
	}
	if s := readState(c); s.Ready != "" || s.Phase != PhaseUpToDate {
		t.Fatalf("after apply the status is stale: ready=%q phase=%q", s.Ready, s.Phase)
	}
}

// download when already current exits 75 and says up-to-date.
func TestDownloadNothingToDoIsExit75(t *testing.T) {
	srv := newFeed(t, nil, nil)
	c := newDevice(t, "0.1.0")
	c.BaseURL = srv.URL
	err := cmdDownload(c)
	if !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("download with nothing to do = %v, want ErrNoUpdate", err)
	}
	if s := readState(c); s.Phase != PhaseUpToDate {
		t.Fatalf("phase = %q, want up-to-date", s.Phase)
	}
}

// Fail closed: no trust list and no AllowUnsigned refuses the install, leaving current alone, with the plain reason.
func TestApplyFailsClosedWithNoTrustList(t *testing.T) {
	c := newDevice(t, "0.1.0")
	// A signed release, but the device has no update.pub.
	step, artifact := buildSignedRelease(t, freshPrivateKey(t), "0.2.0")
	srv := newFeed(t, []Step{step}, map[string][]byte{"0.2.0-full": artifact})
	c.BaseURL = srv.URL

	err := cmdApply(c)
	if !errors.Is(err, ErrNoTrustList) {
		t.Fatalf("a release with no key = %v, want ErrNoTrustList", err)
	}
	if got := installedVersion(c); got != "0.1.0" {
		t.Fatalf("current moved to %q despite no key", got)
	}
	s := readState(c)
	if s.Reason != "This device has no key to check updates with. Nothing was installed." {
		t.Fatalf("reason = %q", s.Reason)
	}
}

// AllowUnsigned installs anyway and records signed=false: the harness escape, not the device's default.
func TestApplyAllowUnsignedInstallsAndRecordsUnsigned(t *testing.T) {
	c := newDevice(t, "0.1.0")
	c.AllowUnsigned = true
	artifact, sum := buildRelease(t, "0.2.0")
	step := Step{ID: "0.2.0-full", Version: "0.2.0", Kind: "full", SizeBytes: int64(len(artifact)), SHA256: sum,
		Manifest: signedManifest(t, nil, "0.2.0", sum)}
	srv := newFeed(t, []Step{step}, map[string][]byte{"0.2.0-full": artifact})
	c.BaseURL = srv.URL

	if err := cmdApply(c); err != nil {
		t.Fatalf("apply with AllowUnsigned: %v", err)
	}
	if got := installedVersion(c); got != "0.2.0" {
		t.Fatalf("current = %q, want 0.2.0", got)
	}
	s := readState(c)
	if s.Signed || s.Verified {
		t.Fatalf("an unsigned install was recorded signed: %+v", s)
	}
}

// check while a download holds the lock does nothing, so it cannot overwrite the download's progress.
func TestCheckStandsDownWhileLocked(t *testing.T) {
	c := newDevice(t, "0.1.0")
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// Another updater holds the lock.
	release := holdLock(t, c)
	defer release()
	// Seed a status the way a download would have left it.
	if err := writeState(c, State{Phase: PhaseDownloading, Progress: Progress{Done: 5, Total: 10}}); err != nil {
		t.Fatal(err)
	}
	c.BaseURL = "http://127.0.0.1:1" // would fail if it tried
	if err := cmdCheck(c); err != nil {
		t.Fatalf("check while locked = %v, want no-op", err)
	}
	if s := readState(c); s.Phase != PhaseDownloading || s.Progress.Done != 5 {
		t.Fatalf("check overwrote the download's progress: %+v", s)
	}
}

// A server error is retried after the backoff: the first attempt gets a 500, the second the whole body.
func TestDownloadRetriesAfterFailure(t *testing.T) {
	oldBackoffs := DownloadBackoffs
	DownloadBackoffs = []time.Duration{0, 0}
	defer func() { DownloadBackoffs = oldBackoffs }()

	body := []byte("content that arrives on the second try")
	var calls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/flaky", func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "artifact.zip")
	if err := Download(srv.URL+"/flaky", dest, nil); err != nil {
		t.Fatalf("download did not recover from a 500: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("server saw %d calls, want 2", got)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != string(body) {
		t.Fatalf("recovered file = %q", got)
	}
}
