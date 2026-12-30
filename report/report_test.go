package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Evermind-sh/servitor/engine"
)

const testDSN = "https://0123456789abcdef0123456789abcdef@o1234567.ingest.us.sentry.io/7654321"

func env(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

// testConfig reports into a temp folder with a fixed clock and fixed ids.
func testConfig(t *testing.T) Config {
	t.Helper()
	n := byte(0)
	return Config{
		Dir: filepath.Join(t.TempDir(), "reports"), DSN: testDSN, App: "updater", Release: "updater@0.1.0",
		Environment: "production", Stderr: io.Discard,
		Now: func() time.Time { return time.Unix(1797000000, 0) },
		Random: func(b []byte) {
			n++
			for i := range b {
				b[i] = n
			}
		},
	}
}

func testReporter(t *testing.T) *Reporter {
	t.Helper()
	return New(testConfig(t))
}

func envelopes(t *testing.T, dir string) [][3]map[string]any {
	t.Helper()
	return readEnvelopes(t, dir, false)
}

// readEnvelopes is the queue's error reports, or its logs and transactions when telemetry is set, each split into its
// header, item header and payload.
func readEnvelopes(t *testing.T, dir string, telemetry bool) [][3]map[string]any {
	t.Helper()
	var out [][3]map[string]any
	for _, name := range Queued(dir) {
		if (strings.HasSuffix(name, ".t.envelope") || strings.HasSuffix(name, ".k.envelope")) != telemetry {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !validEnvelope(raw) {
			t.Fatalf("%s is not a whole envelope", name)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("%s has %d lines", name, len(lines))
		}
		var parts [3]map[string]any
		for i, line := range lines {
			if err := json.Unmarshal([]byte(line), &parts[i]); err != nil {
				t.Fatalf("%s line %d: %v", name, i+1, err)
			}
		}
		if int(parts[1]["length"].(float64)) != len(lines[2]) {
			t.Errorf("%s: item length %v, payload %d bytes", name, parts[1]["length"], len(lines[2]))
		}
		out = append(out, parts)
	}
	return out
}

func TestSwitch(t *testing.T) {
	cases := []struct {
		name, device, dir, reason string
		vars                      map[string]string
	}{
		{"the device", "/storage/game/reports", "/storage/game/reports", "", nil},
		{"a Mac or the simulator", "", "", "not the device", nil},
		{"forced on into a folder", "", "/tmp/q", "", map[string]string{"APP_REPORTS": "/tmp/q"}},
		{"forced off on the device", "/r", "", "APP_REPORTS=off", map[string]string{"APP_REPORTS": "off"}},
		{"a relative folder", "/r", "", "APP_REPORTS is neither off nor an absolute folder", map[string]string{"APP_REPORTS": "q"}},
		{"CI, even forced", "/r", "", "CI", map[string]string{"CI": "true", "APP_REPORTS": "/tmp/q"}},
	}
	for _, tc := range cases {
		dir, reason := Switch(env(tc.vars), "APP_REPORTS", tc.device, "not the device")
		if dir != tc.dir || reason != tc.reason {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, dir, reason, tc.dir, tc.reason)
		}
	}
	if _, why := Switch(env(nil), "X", "", ""); why != "not the device" {
		t.Errorf("default reason %q", why)
	}
}

func TestEnvironmentFollowsTheChannel(t *testing.T) {
	for _, c := range [][3]string{{"stable", "", "production"}, {"", "", "production"}, {"beta", "", "beta"}, {"beta", "sentry-test", "sentry-test"}} {
		if got := Environment(c[0], c[1]); got != c[2] {
			t.Errorf("%v: %q", c, got)
		}
	}
}

func TestNewIsNilWithoutAFolderAndNilTakesEveryCall(t *testing.T) {
	if New(Config{DSN: testDSN}) != nil {
		t.Fatal("no folder must mean no reporter")
	}
	var r *Reporter
	r.Report("apply", engine.ErrHashMismatch, 0)
	r.Note("rollback", "warning", "Rollback", "x", 0)
	r.Panicked("apply", "boom")
	r.Exit("game", "139")
	r.Rollback("2", "1")
	r.Events().Phase("downloading")
	r.Events().Failure("apply", engine.ErrBadFeed)
	r.LogOutcome("apply", true, nil)
	if r.Dir() != "" || r.TraceID() != "" {
		t.Error("a nil reporter has a folder")
	}
}

func TestReportWritesAPrivateEnvelope(t *testing.T) {
	r := testReporter(t)
	r.Report("apply", fmt.Errorf("install v1.2.0: %w", engine.ErrHashMismatch), 0)
	got := envelopes(t, r.Dir())
	if len(got) != 1 {
		t.Fatalf("%d envelopes", len(got))
	}
	header, ev := got[0][0], got[0][2]
	if header["dsn"] != testDSN || header["event_id"] != ev["event_id"] || len(ev["event_id"].(string)) != 32 {
		t.Errorf("header %v", header)
	}
	trace := ev["contexts"].(map[string]any)["trace"].(map[string]any)
	if dsc, ok := header["trace"].(map[string]any); !ok || dsc["trace_id"] != trace["trace_id"] || dsc["environment"] != "production" ||
		dsc["public_key"] != "0123456789abcdef0123456789abcdef" {
		t.Errorf("sampling context %v, event trace %v", header["trace"], trace)
	}
	if ev["platform"] != "go" || ev["level"] != "error" || ev["environment"] != "production" || ev["release"] != "updater@0.1.0" {
		t.Errorf("event %v", ev)
	}
	if _, has := ev["user"]; has {
		t.Error("an event must carry no user")
	}
	if _, has := ev["contexts"].(map[string]any)["device"]; has {
		t.Error("no device model was configured")
	}
	sdk := ev["sdk"].(map[string]any)
	if sdk["name"] != "evermind.go" || sdk["settings"].(map[string]any)["infer_ip"] != "never" {
		t.Errorf("sdk %v", sdk)
	}
	if tags := ev["tags"].(map[string]any); tags["app"] != "updater" || tags["command"] != "apply" {
		t.Errorf("tags %v", tags)
	}
	exception := ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
	if exception["type"] != "ChecksumMismatch" || exception["value"] != "install v1.2.0: the download does not match its sha256" ||
		exception["mechanism"].(map[string]any)["type"] != "updater" {
		t.Errorf("exception %v", exception)
	}
	frames := exception["stacktrace"].(map[string]any)["frames"].([]any)
	last := frames[len(frames)-1].(map[string]any)
	if last["function"] != "TestReportWritesAPrivateEnvelope" || last["in_app"] != true {
		t.Errorf("innermost frame %v", last)
	}
	if fp := ev["fingerprint"].([]any); len(fp) != 2 || fp[0] != "apply" || fp[1] != "ChecksumMismatch" {
		t.Errorf("fingerprint %v", fp)
	}
}

func TestProductIdentityAndHooks(t *testing.T) {
	c := testConfig(t)
	c.SDKName, c.DeviceModel, c.MechanismType = "acme.go", "Example Board", "game"
	noRuntime := errors.New("no runtime")
	c.Category = func(err error) string {
		if errors.Is(err, noRuntime) {
			return "IncompleteRelease"
		}
		return ""
	}
	quiet := errors.New("quiet")
	c.Expected = func(err error) bool { return errors.Is(err, quiet) }
	r := New(c)
	r.Report("apply", quiet, 0)
	r.Report("apply", noRuntime, 0)
	got := envelopes(t, r.Dir())
	if len(got) != 1 {
		t.Fatalf("%d envelopes", len(got))
	}
	ev := got[0][2]
	exception := ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
	if exception["type"] != "IncompleteRelease" || ev["sdk"].(map[string]any)["name"] != "acme.go" ||
		ev["contexts"].(map[string]any)["device"].(map[string]any)["model"] != "Example Board" ||
		exception["mechanism"].(map[string]any)["type"] != "game" {
		t.Errorf("event %v", ev)
	}
}

func TestExpectedFailuresAreNotReported(t *testing.T) {
	r := testReporter(t)
	for _, err := range []error{
		nil, engine.ErrNoUpdate, engine.ErrBusy, engine.ErrStalled, engine.ErrRefused,
		&engine.HTTPStatusError{Status: 503}, &engine.HTTPStatusError{Status: 429},
		fmt.Errorf("feed: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}),
	} {
		if err != nil && !Expected(err) {
			t.Errorf("%v should be expected", err)
		}
		r.Report("check", err, 0)
	}
	r.Report("check", &url.Error{Op: "Get", URL: "https://example.com/v1/updates", Err: errors.New("dial")}, 0)
	if n := len(Queued(r.Dir())); n != 0 {
		t.Fatalf("%d envelopes for expected failures", n)
	}
	r.Report("check", &engine.HTTPStatusError{Status: 403}, 0)
	if n := len(Queued(r.Dir())); n != 1 {
		t.Fatalf("a 403 wrote %d envelopes", n)
	}
}

func TestARunReportsEachFailureOnceAndAtMostItsShare(t *testing.T) {
	r := testReporter(t)
	r.Report("apply", engine.ErrSignature, 0)
	r.Report("apply", engine.ErrSignature, 0)
	if n := len(Queued(r.Dir())); n != 1 {
		t.Fatalf("a repeat wrote again: %d", n)
	}
	r.Report("check", engine.ErrBadFeed, 0)
	r.Report("apply", engine.ErrBadFeed, 0)
	if n := len(Queued(r.Dir())); n != 2 {
		t.Fatalf("one failure under two commands wrote %d envelopes, want 2 in all", n)
	}
	r.Note("replicate", "error", "BackupStopped", "first", 0)
	r.Note("replicate", "error", "BackupStopped", "second", 0)
	if n := len(Queued(r.Dir())); n != 3 {
		t.Fatalf("a repeated note wrote again: %d", n)
	}
	for i := 0; i < 10; i++ {
		r.Report("apply", fmt.Errorf("step %d: %w", i, engine.ErrBadFeed), 0)
	}
	if n := len(Queued(r.Dir())); n != DefaultPerProcess {
		t.Fatalf("%d envelopes, want the run's %d", n, DefaultPerProcess)
	}
}

func TestANewReportSortsLastAfterOthers(t *testing.T) {
	r := testReporter(t)
	if err := os.MkdirAll(r.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("%012d-%06d-%032d.envelope", 1797000100, i, i)
		if err := os.WriteFile(filepath.Join(r.Dir(), name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.Dir(), RateLimitsFile), []byte("x 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Report("restore", errors.New("restore: the downloaded save is unreadable"), 0)
	names := Queued(r.Dir())
	if len(names) != 4 || !strings.HasPrefix(names[3], fmt.Sprintf("%012d-%06d-", 1797000100, 3)) {
		t.Fatalf("the new envelope does not sort last: %v", names)
	}
	if _, err := os.Stat(filepath.Join(r.Dir(), RateLimitsFile)); err != nil {
		t.Error("trimming removed the rate limits")
	}
}

func TestTheCeilingEvictsRoutineThenKeptThenErrorsAndNotesEachDrop(t *testing.T) {
	dir := t.TempDir()
	quarter := DefaultCeilingBytes / 4
	write := func(name, header, item string, size int) {
		body := header + "\n" + item + "\n" + strings.Repeat("x", size) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dsn := `{"dsn":"https://g@o1.ingest.sentry.io/1"}`
	write("000000000001-000000-e.envelope", dsn, `{"type":"event"}`, quarter)
	write("000000000002-000000-k.ab.log.k.envelope", dsn, `{"type":"log","item_count":3}`, quarter)
	write("000000000003-000000-r.ab.tx.t.envelope", dsn, `{"type":"transaction"}`, quarter)
	write("000000000004-000000-f.envelope", "{}", `{"type":"event"}`, quarter)
	if err := os.WriteFile(filepath.Join(dir, "game-logs.spool"), []byte(strings.Repeat("s", quarter)), 0o644); err != nil {
		t.Fatal(err)
	}
	Trim(dir, 0)
	names := Queued(dir)
	if len(names) != 2 || names[0] != "000000000001-000000-e.envelope" || names[1] != "000000000004-000000-f.envelope" {
		t.Fatalf("left %v", names)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, DroppedFile))
	want := "https://g@o1.ingest.sentry.io/1\tspace\ttransaction\t1\t3\n" +
		"https://g@o1.ingest.sentry.io/1\tspace\tspan\t1\t3\n" +
		"https://g@o1.ingest.sentry.io/1\tspace\tlog_item\t3\t2\n" +
		fmt.Sprintf("https://g@o1.ingest.sentry.io/1\tspace\tlog_byte\t%d\t2\n", quarter+1)
	if string(raw) != want {
		t.Errorf("drops\n%s\nwant\n%s", raw, want)
	}
	write("000000000005-000000-g.envelope", dsn, `{"type":"event"}`, quarter*2-4096)
	Trim(dir, DefaultCeilingBytes)
	if names := Queued(dir); len(names) != 2 || names[0] != "000000000004-000000-f.envelope" {
		t.Fatalf("left %v", names)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, DroppedFile))
	if !strings.HasSuffix(string(raw), "\tspace\terror\t1\t1\n") {
		t.Errorf("drops %s", raw)
	}
}

func TestAProcessHoldsTheQueueUnderItsCeiling(t *testing.T) {
	c := testConfig(t)
	c.CeilingBytes, c.PerProcess = 6000, 100
	r := New(c)
	for i := 0; i < 40; i++ {
		r.Report("apply", fmt.Errorf("failure %d", i), 0)
	}
	var total int64
	entries, _ := os.ReadDir(r.Dir())
	for _, e := range entries {
		info, _ := e.Info()
		total += info.Size()
	}
	if total > 6000+DefaultMaxEnvelope || len(Queued(r.Dir())) >= 40 {
		t.Fatalf("%d bytes in %d envelopes", total, len(Queued(r.Dir())))
	}
	if _, err := os.Stat(filepath.Join(r.Dir(), DroppedFile)); err != nil {
		t.Error("the drops were not noted")
	}
}

func TestScrubTakesOutAddressesKeysAndQueries(t *testing.T) {
	in := "GET https://updates.example.com/v1/updates?version=1.0.9&token=abc: dial 192.168.1.80:443 via fe80::1:2:3 " +
		"key 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08 in /Users/jay/x and /home/pi/y " +
		"litestream_configuration_names"
	got := Scrub(in)
	for _, leak := range []string{"token=abc", "192.168.1.80", "fe80::1", "9f86d08", "/Users/jay", "/home/pi"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q leaked into %q", leak, got)
		}
	}
	if !strings.Contains(got, "litestream_configuration_names") || !strings.Contains(got, "~/x") {
		t.Errorf("a plain word or path was taken out: %q", got)
	}
	long := Scrub(strings.Repeat("é", 400))
	if len(long) > MaxMessage || !strings.HasSuffix(long, "...") || strings.Contains(long, "\uFFFD") {
		t.Errorf("clipped to %d bytes", len(long))
	}
}

func TestCategoryNamesEachFailure(t *testing.T) {
	cases := map[error]string{
		engine.ErrSignature:                        "SignatureRefused",
		engine.ErrSigMalformed:                     "SignatureRefused",
		fmt.Errorf("x: %w", engine.ErrTreeChanged): "SignatureRefused",
		engine.ErrNoTrustList:                      "NoTrustedKey",
		engine.ErrHashMismatch:                     "ChecksumMismatch",
		engine.ErrPatchBase:                        "PatchBaseDamaged",
		engine.ErrBadFeed:                          "BadFeed",
		engine.ErrDowngrade:                        "Downgrade",
		engine.ErrTooLarge:                         "TooLarge",
		syscall.ENOSPC:                             "DiskFull",
		&engine.HTTPStatusError{Status: 404}:       "HTTP404",
		fmt.Errorf("unpack: %w", &fs.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}): "syscall.Errno",
		errors.New("plain"): "*errors.errorString",
	}
	for err, want := range cases {
		if got := Category(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}

func TestSplitFunction(t *testing.T) {
	for in, want := range map[string][2]string{
		"main.cmdApply": {"main", "cmdApply"},
		"github.com/Evermind-sh/servitor.Install": {"github.com/Evermind-sh/servitor", "Install"},
		"game/updater.(*reporter).report":         {"game/updater", "(*reporter).report"},
		"weird":                                   {"", "weird"},
	} {
		if m, f := splitFunction(in); m != want[0] || f != want[1] {
			t.Errorf("%s: (%q, %q)", in, m, f)
		}
	}
}

func TestPanickedIsFatalAndUnhandledWithItsStack(t *testing.T) {
	r := testReporter(t)
	func() {
		defer func() {
			if p := recover(); p != nil {
				r.Panicked("apply", p)
			}
		}()
		var m map[string]int
		m["boom"]++
	}()
	got := envelopes(t, r.Dir())
	if len(got) != 1 {
		t.Fatalf("%d envelopes", len(got))
	}
	ev := got[0][2]
	exception := ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
	if ev["level"] != "fatal" || exception["type"] != "panic" || exception["mechanism"].(map[string]any)["handled"] != false {
		t.Errorf("event %v", ev)
	}
	if _, grouped := ev["fingerprint"]; grouped {
		t.Error("a panic groups by its stack, not a fingerprint")
	}
	if !strings.Contains(exception["value"].(string), "nil map") {
		t.Errorf("value %v", exception["value"])
	}
}

func TestRecoverReportsAndPanicsAgain(t *testing.T) {
	r := testReporter(t)
	defer func() {
		if recover() == nil {
			t.Fatal("the panic was swallowed")
		}
		if len(envelopes(t, r.Dir())) != 1 {
			t.Fatalf("%d envelopes for the panic", len(Queued(r.Dir())))
		}
	}()
	func() {
		defer r.Recover("apply")
		panic("test panic")
	}()
}

func TestExitNamesOnlyAppsTheKernelKilled(t *testing.T) {
	c := testConfig(t)
	c.App = "supervisor"
	r := New(c)
	for _, status := range []string{"x", "1", "3", "300", "127"} {
		r.Exit("game", status, "game", "frontend")
	}
	if n := len(Queued(r.Dir())); n != 0 {
		t.Fatalf("%d envelopes for exits the apps reported themselves", n)
	}
	r.Exit("game", "139", "game", "frontend")
	r.Exit("/storage/x", "158", "game", "frontend")
	got := envelopes(t, r.Dir())
	if len(got) != 1 {
		// one note per command and kind a run
		t.Fatalf("%d envelopes", len(got))
	}
	first := got[0][2]["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
	if first["value"] != "game was killed by SIGSEGV (exit 139)" || got[0][2]["tags"].(map[string]any)["app"] != "supervisor" ||
		got[0][2]["level"] != "fatal" || first["type"] != "Killed" {
		t.Errorf("first %v", got[0][2])
	}
	other := New(testConfig(t))
	other.Exit("/storage/x", "158", "game")
	value := envelopes(t, other.Dir())[0][2]["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)["value"]
	if value != "app was killed by signal 30 (exit 158)" {
		t.Errorf("value %v", value)
	}
}

func TestRollbackNote(t *testing.T) {
	r := testReporter(t)
	r.Rollback("0.2.0", "0.1.0")
	ev := envelopes(t, r.Dir())[0][2]
	exception := ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
	if exception["type"] != "Rollback" || exception["value"] != "v0.2.0 did not start; rolled back to v0.1.0" || ev["level"] != "warning" ||
		ev["tags"].(map[string]any)["command"] != "rollback" {
		t.Errorf("rollback %v", ev)
	}
}
