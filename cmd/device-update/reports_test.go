package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Evermind-sh/servitor/engine"
	"github.com/Evermind-sh/servitor/report"
)

// ingest is a fake Sentry that records every envelope's first item header, answering 200, or failing the connection
// while `down` is set.
type ingest struct {
	mu    sync.Mutex
	items []string
	down  bool
}

func (g *ingest) setDown(down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = down
}

func (g *ingest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.down {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
		return
	}
	body, _ := io.ReadAll(r.Body)
	lines := strings.SplitN(string(body), "\n", 3)
	g.items = append(g.items, lines[1]+" "+lines[2])
	w.WriteHeader(200)
}

func (g *ingest) seen() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.items, "\n")
}

func TestConfigModeReports(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("DEVICE_UPDATE_REPORTS", "")
	g := &ingest{}
	srv := httptest.NewServer(g)
	defer srv.Close()
	work := t.TempDir()
	root := filepath.Join(work, "root")
	queue := filepath.Join(work, "reports")
	if err := os.MkdirAll(filepath.Join(root, "v1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "v1.0.0", "VERSION"), []byte("1.0.0\n"), 0o644)
	if err := os.Symlink(filepath.Join(root, "v1.0.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	dsnFile := filepath.Join(work, "report.dsn")
	_ = os.WriteFile(dsnFile, []byte("http://key@"+strings.TrimPrefix(srv.URL, "http://")+"/7\n"), 0o600)
	fc := engine.FileConfig{
		Product: "table", Platform: "pi5", Channel: "beta", Root: root, Feed: "file://" + filepath.Join(work, "feed"),
		PublicKey: filepath.Join(work, "none.pub"),
		Reports:   &engine.FileReports{Dir: queue, DSNFile: dsnFile, App: "updater", Apps: []string{"projector"}, DeviceModel: "Raspberry Pi 5"},
	}
	raw, _ := json.Marshal(fc)
	config := filepath.Join(work, "update.json")
	_ = os.WriteFile(config, raw, 0o644)
	// A feed that is not valid: news, unlike an offline one.
	if err := os.MkdirAll(filepath.Join(work, "feed", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(work, "feed", "v1", "updates.json"), []byte(`{"ok":true,"data":{"steps":"x"}}`), 0o644)

	// Offline: a failed apply is queued, not lost.
	g.setDown(true)
	if code, _, _ := call(t, "--config", config, "check"); code != 0 {
		t.Fatalf("check exits 0 even when it fails: %d", code)
	}
	code, _, _ := call(t, "--config", config, "apply")
	if code != engine.ExitFailed {
		t.Fatalf("apply from a bad feed = %d", code)
	}
	if report.Status(queue, timeNow()).Errors == 0 {
		t.Fatalf("nothing queued while offline: %v", report.Queued(queue))
	}
	// Online: the next command sends the queue, errors first.
	g.setDown(false)
	call(t, "--config", config, "report-exit", "projector", "137")
	if !strings.Contains(g.seen(), "projector was killed by SIGKILL (exit 137)") || !strings.Contains(g.seen(), `"type":"BadFeed"`) {
		t.Fatalf("ingest saw:\n%s", g.seen())
	}
	if !strings.Contains(g.seen(), `"release":"updater@1.0.0"`) || !strings.Contains(g.seen(), `"environment":"beta"`) ||
		!strings.Contains(g.seen(), `"model":"Raspberry Pi 5"`) || !strings.Contains(g.seen(), `"name":"device-update"`) {
		t.Errorf("identity missing:\n%s", g.seen())
	}
	if n := report.Status(queue, timeNow()).Envelopes; n != 0 {
		t.Errorf("%d envelopes left after sending", n)
	}
	// status and flush
	if code, out, _ := call(t, "--config", config, "report", "status"); code != 0 || !strings.Contains(out, `"envelopes": 0`) {
		t.Errorf("report status = %d %s", code, out)
	}
	if code, _, _ := call(t, "--config", config, "report", "flush"); code != 0 {
		t.Errorf("report flush = %d", code)
	}
	// An app not named in the config is reported as `app`; a clean exit is not reported.
	call(t, "--config", config, "report-exit", "projector", "0")
	call(t, "--config", config, "report-exit", "/opt/x", "139")
	if after := g.seen(); strings.Contains(after, "(exit 0)") || !strings.Contains(after, "app was killed by SIGSEGV") ||
		!strings.Contains(after, `"tags":{"app":"supervisor","command":"report-exit"}`) {
		t.Errorf("ingest saw:\n%s", after)
	}
	// Turned off for a run: nothing is queued.
	t.Setenv("DEVICE_UPDATE_REPORTS", "off")
	g.setDown(true)
	call(t, "--config", config, "apply")
	if n := report.Status(queue, timeNow()).Envelopes; n != 0 {
		t.Errorf("a run with reports off queued %d", n)
	}
}

func TestConfigModeRefusesBadReports(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"relative dir":  `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"q","dsn":"https://k@h/1"}}`,
		"no dsn":        `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"/q"}}`,
		"two dsns":      `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"/q","dsn":"https://k@h/1","dsn_file":"/d"}}`,
		"relative file": `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"/q","dsn_file":"d"}}`,
		"bad endpoint":  `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"/q","dsn":"https://k@h/1","endpoint":"ftp://x"}}`,
		"unknown field": `{"root":"/opt","feed":"file:///x","public_key":"/k","reports":{"dir":"/q","dsn":"https://k@h/1","token":"x"}}`,
	} {
		path := filepath.Join(dir, "c.json")
		_ = os.WriteFile(path, []byte(body), 0o644)
		if code, _, _ := call(t, "--config", path, "check"); code != engine.ExitUsage {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}

func TestAPanicInConfigModeIsReportedAndRaised(t *testing.T) {
	r := report.New(report.Config{Dir: filepath.Join(t.TempDir(), "q"), DSN: "https://k@h.example/1", App: "updater", Stderr: io.Discard})
	defer func() {
		if recover() == nil {
			t.Fatal("the panic was swallowed")
		}
		if report.Status(r.Dir(), timeNow()).Errors != 1 {
			t.Fatal("the panic was not queued")
		}
	}()
	func() {
		defer r.Recover("apply")
		var m map[string]int
		m["x"]++
	}()
}

func timeNow() time.Time { return time.Now() }
