package report

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// sentry is a fake ingest that answers each post with the next of `answers` (status, headers), 200 when they run out,
// and records the posted bodies' first item type and the path.
type sentry struct {
	mu      sync.Mutex
	answers []func(w http.ResponseWriter)
	posted  []string
	paths   []string
}

func (s *sentry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Content-Type") != "application/x-sentry-envelope" {
		w.WriteHeader(415)
		return
	}
	s.posted = append(s.posted, strings.SplitN(string(body), "\n", 3)[1])
	s.paths = append(s.paths, r.URL.Path)
	if len(s.answers) > 0 {
		answer := s.answers[0]
		s.answers = s.answers[1:]
		answer(w)
		return
	}
	w.WriteHeader(200)
}

func status(code int, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
	}
}

// queueFor writes one event, one kept log and one routine transaction for a project at `host`.
func queueFor(t *testing.T, host string) (string, *Reporter) {
	t.Helper()
	c := testConfig(t)
	c.DSN = "http://key@" + host + "/42"
	c.Roll = func() float64 { return 0 }
	r := New(c)
	r.StartCommand("check")
	r.Logf("info", "update: checking")
	r.FinishCommand(nil)
	r.Report("apply", errReportable, 0)
	return r.Dir(), r
}

var errReportable = os_err("apply: the release is broken")

type os_err string

func (e os_err) Error() string { return string(e) }

func noSleep(time.Duration) {}

func TestSendPostsErrorsFirstAndRemovesWhatWasSent(t *testing.T) {
	s := &sentry{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	dir, _ := queueFor(t, strings.TrimPrefix(srv.URL, "http://"))
	if n := len(Queued(dir)); n != 3 {
		t.Fatalf("%d envelopes queued", n)
	}
	slept := 0
	got := Send(dir, SendOptions{Sleep: func(time.Duration) { slept++ }})
	if got.Sent != 3 || got.Dropped != 0 || got.More || got.Offline || len(Queued(dir)) != 0 {
		t.Fatalf("result %+v, left %v", got, Queued(dir))
	}
	if !strings.Contains(s.posted[0], `"type":"event"`) || s.paths[0] != "/api/42/envelope/" || slept != 2 {
		t.Errorf("posted %v to %v, slept %d", s.posted, s.paths, slept)
	}
}

func TestSendKeepsEverythingWhenOffline(t *testing.T) {
	srv := httptest.NewServer(&sentry{})
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	dir, _ := queueFor(t, host)
	got := Send(dir, SendOptions{Sleep: noSleep})
	if !got.Offline || got.Sent != 0 || len(Queued(dir)) != 3 {
		t.Fatalf("result %+v, left %v", got, Queued(dir))
	}
}

func TestSendDropsRefusalsAndHonoursRateLimits(t *testing.T) {
	s := &sentry{answers: []func(http.ResponseWriter){
		status(400),
		status(429, "Retry-After", "120"),
	}}
	srv := httptest.NewServer(s)
	defer srv.Close()
	dir, _ := queueFor(t, strings.TrimPrefix(srv.URL, "http://"))
	now := time.Unix(1797000000, 0)
	got := Send(dir, SendOptions{Sleep: noSleep, Now: func() time.Time { return now }})
	// errors go first: the event is refused (dropped, noted); then the older routine envelope, the transaction, is rate
	// limited (dropped, not noted: Sentry counts it), which holds that project's transactions only: the log still goes
	if got.Dropped != 2 || got.Sent != 1 || len(Queued(dir)) != 0 {
		t.Fatalf("result %+v, left %v", got, Queued(dir))
	}
	drops, _ := os.ReadFile(filepath.Join(dir, DroppedFile))
	if strings.Count(string(drops), "\trefused\t") != 1 || !strings.Contains(string(drops), "\trefused\terror\t1\t") {
		t.Errorf("drops %q", drops)
	}
	limits, _ := os.ReadFile(filepath.Join(dir, RateLimitsFile))
	want := srv.URL + "/api/42/envelope/#transaction 1797000120\n"
	if string(limits) != want {
		t.Errorf("limits %q, want %q", limits, want)
	}
	if st := Status(dir, now); st.Limited[srv.URL+"/api/42/envelope/#transaction"] != 1797000120 {
		t.Errorf("status %+v", st)
	}
	// a new transaction for that project waits out the limit; its error and log still go
	_, r := queueFor(t, strings.TrimPrefix(srv.URL, "http://"))
	for _, name := range Queued(r.Dir()) {
		raw, _ := os.ReadFile(filepath.Join(r.Dir(), name))
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got = Send(dir, SendOptions{Sleep: noSleep, Now: func() time.Time { return now.Add(time.Minute) }})
	if got.Held != 1 || got.Sent != 2 {
		t.Fatalf("result %+v", got)
	}
	got = Send(dir, SendOptions{Sleep: noSleep, Now: func() time.Time { return now.Add(3 * time.Minute) }})
	if got.Sent != 1 || len(Queued(dir)) != 0 {
		t.Fatalf("after the limit: %+v", got)
	}
}

func TestSentryRateLimitHeader(t *testing.T) {
	h := http.Header{}
	h.Set("X-Sentry-Rate-Limits", "60:transaction:key, 2700:error;default:organization, 10::key")
	if w, ok := limitWait(200, h, "error"); !ok || w != 2700 {
		t.Errorf("error %d %v", w, ok)
	}
	if w, ok := limitWait(200, h, "log_item"); !ok || w != 10 {
		t.Errorf("log %d %v", w, ok)
	}
	if _, ok := limitWait(200, http.Header{}, "error"); ok {
		t.Error("a 200 without a header limits nothing")
	}
	if w, _ := limitWait(429, http.Header{}, "error"); w != 60 {
		t.Errorf("bare 429 %d", w)
	}
	h = http.Header{}
	h.Set("X-Sentry-Rate-Limits", "999999::key")
	if w, _ := limitWait(200, h, "error"); w != 86400 {
		t.Errorf("capped %d", w)
	}
}

func TestSendDropsUnreadableFilesAndStopsAtItsBatch(t *testing.T) {
	s := &sentry{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	dir, _ := queueFor(t, strings.TrimPrefix(srv.URL, "http://"))
	if err := os.WriteFile(filepath.Join(dir, "000000000001-000000-x.envelope"), []byte("{\"dsn\":\"x\"}\nnot json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := Send(dir, SendOptions{Sleep: noSleep, Batch: 1})
	if got.Dropped != 1 || got.Sent != 1 || !got.More || len(Queued(dir)) != 2 {
		t.Fatalf("result %+v, left %v", got, Queued(dir))
	}
}

func TestSendToARelay(t *testing.T) {
	s := &sentry{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	dir, _ := queueFor(t, "o1.ingest.sentry.io")
	got := Send(dir, SendOptions{Sleep: noSleep, Endpoint: srv.URL + "/relay"})
	if got.Sent != 3 || s.paths[0] != "/relay" {
		t.Fatalf("result %+v, paths %v", got, s.paths)
	}
}

func TestEnvelopeURL(t *testing.T) {
	for dsn, want := range map[string]string{
		testDSN:                     "https://o1234567.ingest.us.sentry.io/api/7654321/envelope/",
		"http://k@localhost:9000/3": "http://localhost:9000/api/3/envelope/",
		"https://k@host/0":          "",
		"https://host/3":            "",
		"ftp://k@host/3":            "",
		"https://k@host;rm -rf/3":   "",
		"":                          "",
	} {
		if got := EnvelopeURL(dsn); got != want {
			t.Errorf("%q: %q, want %q", dsn, got, want)
		}
	}
}

func TestQueueStatus(t *testing.T) {
	dir, _ := queueFor(t, "o1.ingest.sentry.io")
	st := Status(dir, time.Unix(1797000000, 0))
	if st.Envelopes != 3 || st.Errors != 1 || st.Bytes == 0 || st.Oldest != 1797000000 || st.Limited != nil {
		t.Errorf("%+v", st)
	}
	if empty := Status(t.TempDir(), time.Now()); empty.Envelopes != 0 || empty.Oldest != 0 {
		t.Errorf("%+v", empty)
	}
}
