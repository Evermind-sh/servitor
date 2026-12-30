package report

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Evermind-sh/servitor/engine"
)

// tracedReporter is a test reporter whose sampling draw is `roll`, with a clock a test can move.
func tracedReporter(t *testing.T, roll float64) (*Reporter, *time.Time) {
	t.Helper()
	c := testConfig(t)
	clock := time.Unix(1797000000, 0)
	c.Now = func() time.Time { return clock }
	c.Roll = func() float64 { return roll }
	return New(c), &clock
}

func TestAnUpdateIsOneTransactionWithASpanPerPhase(t *testing.T) {
	r, clock := tracedReporter(t, 0.05)
	r.StartCommand("apply")
	ev := r.Events()
	for _, phase := range []string{engine.PhaseDownloading, engine.PhaseDownloading, engine.PhaseVerifying, engine.PhaseInstalling} {
		ev.Phase(phase)
		*clock = clock.Add(2 * time.Second)
	}
	r.FinishCommand(nil)
	got := readEnvelopes(t, r.Dir(), true)
	if len(got) != 2 {
		t.Fatalf("%d telemetry envelopes, want a transaction and a log batch", len(got))
	}
	tx := got[0][2]
	if got[0][1]["type"] != "transaction" || tx["transaction"] != "updater.apply" || tx["release"] != "updater@0.1.0" {
		t.Fatalf("transaction %v %v", got[0][1], tx)
	}
	if tx["start_timestamp"].(float64) != 1797000000 || tx["timestamp"].(float64) != 1797000008 {
		t.Errorf("transaction runs %v to %v", tx["start_timestamp"], tx["timestamp"])
	}
	trace := tx["contexts"].(map[string]any)["trace"].(map[string]any)
	if trace["status"] != "ok" || trace["op"] != "updater.apply" || len(trace["trace_id"].(string)) != 32 {
		t.Errorf("trace %v", trace)
	}
	spans := tx["spans"].([]any)
	if len(spans) != 3 {
		t.Fatalf("%d spans, want one per distinct phase", len(spans))
	}
	verify := spans[1].(map[string]any)
	if verify["op"] != "update.verifying" || verify["parent_span_id"] != trace["span_id"] ||
		verify["timestamp"].(float64)-verify["start_timestamp"].(float64) != 2 {
		t.Errorf("verifying span %v", verify)
	}
	logs := got[1][2]["items"].([]any)
	if got[1][1]["type"] != "log" || int(got[1][1]["item_count"].(float64)) != len(logs) || len(logs) != 3 {
		t.Fatalf("log batch %v with %d lines", got[1][1], len(logs))
	}
	line := logs[1].(map[string]any)
	if line["body"] != "update: verifying" || line["trace_id"] != trace["trace_id"] || line["span_id"] != verify["span_id"] ||
		line["severity_number"].(float64) != 9 {
		t.Errorf("log line %v", line)
	}
	attributes := line["attributes"].(map[string]any)
	if attributes["sentry.release"].(map[string]any)["value"] != "updater@0.1.0" || attributes["app"].(map[string]any)["value"] != "updater" {
		t.Errorf("attributes %v", attributes)
	}
}

func TestAFailedCommandEndsItsTransactionAndOpenPhaseAsAnError(t *testing.T) {
	r, _ := tracedReporter(t, 0)
	r.StartCommand("download")
	ev := r.Events()
	ev.Phase(engine.PhaseDownloading)
	ev.Phase(engine.PhaseFailed)
	failure := errors.New("download: the archive is short")
	ev.Failure("download", failure)
	r.Report("download", failure, 0)
	r.FinishCommand(failure)
	tx := readEnvelopes(t, r.Dir(), true)[0][2]
	trace := tx["contexts"].(map[string]any)["trace"].(map[string]any)
	spans := tx["spans"].([]any)
	span := spans[0].(map[string]any)
	if len(spans) != 1 || trace["status"] != "internal_error" || span["status"] != "internal_error" {
		t.Errorf("transaction %v, span %v", trace["status"], span["status"])
	}
	events := envelopes(t, r.Dir())
	if len(events) != 1 {
		t.Fatalf("one failure reported by the engine and the command wrote %d events", len(events))
	}
	linked := events[0][2]["contexts"].(map[string]any)["trace"].(map[string]any)
	if linked["trace_id"] != trace["trace_id"] || linked["span_id"] != span["span_id"] {
		t.Errorf("the error's trace %v is not the transaction's", linked)
	}
}

func TestAnExpectedFailureIsAnOkTransaction(t *testing.T) {
	r, _ := tracedReporter(t, 0)
	r.StartCommand("check")
	r.Events().Phase(engine.PhaseFailed)
	r.FinishCommand(engine.ErrNoUpdate)
	tx := readEnvelopes(t, r.Dir(), true)[0][2]
	if tx["contexts"].(map[string]any)["trace"].(map[string]any)["status"] != "ok" {
		t.Error("an update that is not needed is not a failure")
	}
	if _, has := tx["spans"]; has {
		t.Error("a transaction with no phase has no spans")
	}
}

func TestOnlySampledRunsTrace(t *testing.T) {
	for _, c := range []struct {
		env    string
		roll   float64
		traced bool
	}{
		{"production", 0.09, true},
		{"production", 0.1, false},
		{"beta", 0.4, true},
		{"beta", 0.6, false},
		{"sentry-test", 0.99, true},
		{"someone-else", 0.2, false},
	} {
		conf := testConfig(t)
		conf.Environment = c.env
		roll := c.roll
		conf.Roll = func() float64 { return roll }
		r := New(conf)
		r.StartCommand("check")
		r.FinishCommand(nil)
		got := 0
		for _, e := range readEnvelopes(t, r.Dir(), true) {
			if e[1]["type"] == "transaction" {
				got++
			}
		}
		if (got == 1) != c.traced {
			t.Errorf("%s rolled %v: %d transactions", c.env, c.roll, got)
		}
	}
}

func TestAnUnsampledRunStillLogsAndLinksItsLines(t *testing.T) {
	r, _ := tracedReporter(t, 1)
	r.StartCommand("check")
	r.StartCommand("check")
	r.Step("backup.mint", "credentials")(nil)
	r.Logf("info", "check: started")
	r.Report("check", errors.New("check: the feed is unsigned"), 0)
	r.FinishCommand(nil)
	got := readEnvelopes(t, r.Dir(), true)
	if len(got) != 1 || got[0][1]["type"] != "log" {
		t.Fatalf("%d telemetry envelopes", len(got))
	}
	line := got[0][2]["items"].([]any)[0].(map[string]any)
	trace := envelopes(t, r.Dir())[0][2]["contexts"].(map[string]any)["trace"].(map[string]any)
	if line["trace_id"] != trace["trace_id"] || line["span_id"] != trace["span_id"] {
		t.Errorf("line %v and event %v are not one run", line, trace)
	}
}

func TestStepsAreChildSpans(t *testing.T) {
	r, clock := tracedReporter(t, 0)
	r.StartCommand("backup")
	done := r.Step("backup.mint", "credentials")
	*clock = clock.Add(time.Second)
	done(errors.New("backup: refused"))
	done(nil)
	r.FinishCommand(nil)
	span := readEnvelopes(t, r.Dir(), true)[0][2]["spans"].([]any)[0].(map[string]any)
	if span["op"] != "backup.mint" || span["status"] != "internal_error" || span["timestamp"].(float64) != 1797000001 {
		t.Errorf("span %v (a second finish must not change it)", span)
	}
}

func TestDebugLinesAndLinesOverTheRunCapAreNotShipped(t *testing.T) {
	r, _ := tracedReporter(t, 1)
	r.KeepLog("debug", "not shipped")
	for i := 0; i < logPerProcess+10; i++ {
		r.KeepLog("info", fmt.Sprintf("line %d", i))
	}
	r.FinishCommand(nil)
	total := 0
	for _, e := range readEnvelopes(t, r.Dir(), true) {
		items := e[2]["items"].([]any)
		if len(items) > logBatch {
			t.Errorf("a batch of %d", len(items))
		}
		total += len(items)
		if items[0].(map[string]any)["body"] == "not shipped" {
			t.Error("a debug line was shipped")
		}
	}
	if total != logPerProcess {
		t.Errorf("%d lines shipped, want the cap %d", total, logPerProcess)
	}
}

func TestTheDayBudgetIsShared(t *testing.T) {
	r, clock := tracedReporter(t, 1)
	if err := os.MkdirAll(r.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	day := clock.UTC().Format("2006-01-02")
	budget := filepath.Join(r.Dir(), LogBudgetFile)
	if err := os.WriteFile(budget, []byte(fmt.Sprintf("%s %d %d\n", day, logPerDay-1, 0)), 0o644); err != nil {
		t.Fatal(err)
	}
	r.KeepLog("info", "the last line today")
	r.KeepLog("warn", "one too many")
	r.FlushLogs()
	got := readEnvelopes(t, r.Dir(), true)
	if len(got) != 1 || len(got[0][2]["items"].([]any)) != 1 {
		t.Fatalf("%v", got)
	}
	raw, _ := os.ReadFile(budget)
	if string(raw) != fmt.Sprintf("%s %d %d\n", day, logPerDay, len("the last line today")) {
		t.Errorf("budget %q", raw)
	}
	r.KeepLog("info", "tomorrow, maybe")
	r.FlushLogs()
	if len(readEnvelopes(t, r.Dir(), true)) != 1 {
		t.Error("a spent budget wrote a batch")
	}
	*clock = clock.Add(24 * time.Hour)
	if count, bytes := readLogBudget(budget, clock.UTC().Format("2006-01-02")); count != 0 || bytes != 0 {
		t.Errorf("yesterday's budget read as today's: %d %d", count, bytes)
	}
	if err := os.WriteFile(budget, []byte(fmt.Sprintf("%s 0 %d\n", clock.UTC().Format("2006-01-02"), logPerDayBytes-100)), 0o644); err != nil {
		t.Fatal(err)
	}
	r.KeepLog("info", strings.Repeat("x", 200))
	r.FlushLogs()
	if len(readEnvelopes(t, r.Dir(), true)) != 1 {
		t.Error("a line over the day's bytes was written")
	}
}

func TestALongRunFlushesItsLinesEveryMinute(t *testing.T) {
	r, clock := tracedReporter(t, 1)
	r.KeepLog("info", "backup: syncing")
	if len(readEnvelopes(t, r.Dir(), true)) != 0 {
		t.Fatal("one line was written at once")
	}
	*clock = clock.Add(logFlushEvery)
	r.KeepLog("info", "backup: offline")
	if got := readEnvelopes(t, r.Dir(), true); len(got) != 1 || len(got[0][2]["items"].([]any)) != 2 {
		t.Fatalf("%v", got)
	}
}

func TestLogfPrintsWithThePrefixAndScrubsWhatItShips(t *testing.T) {
	c := testConfig(t)
	var out bytes.Buffer
	c.Stderr, c.LogPrefix = &out, "app-update"
	r := New(c)
	r.Logf("error", "download: GET https://updates.example/v1/feed?token=abcdef failed")
	r.FlushLogs()
	if !strings.HasPrefix(out.String(), "app-update: download: GET https://updates.example/v1/feed?token=abcdef failed\n") {
		t.Errorf("stderr %q", out.String())
	}
	body := readEnvelopes(t, r.Dir(), true)[0][2]["items"].([]any)[0].(map[string]any)["body"].(string)
	if strings.Contains(body, "token=") {
		t.Errorf("body %q keeps the query string", body)
	}
}

func TestARunWithAnErrorKeepsItsLogsAndTransactionWithIt(t *testing.T) {
	r, _ := tracedReporter(t, 0)
	r.StartCommand("apply")
	r.Logf("info", "update: a line before the failure")
	r.FinishCommand(nil)
	for _, e := range Queued(r.Dir()) {
		if !strings.HasSuffix(e, ".t.envelope") || !strings.Contains(e, "."+r.TraceID()+".") {
			t.Errorf("a run with no error writes routine envelopes named by its trace: %s", e)
		}
	}
	if n := len(readEnvelopes(t, r.Dir(), true)); n != 2 {
		t.Fatalf("%d telemetry envelopes", n)
	}
	failing, _ := tracedReporter(t, 0)
	failing.StartCommand("apply")
	failing.Logf("info", "update: installing")
	failing.Report("apply", errors.New("apply: the release is broken"), 0)
	failing.FinishCommand(errors.New("apply: the release is broken"))
	kinds := map[string]bool{}
	for _, name := range Queued(failing.Dir()) {
		switch {
		case strings.HasSuffix(name, ".tx.k.envelope"):
			kinds["tx"] = true
		case strings.HasSuffix(name, ".log.k.envelope"):
			kinds["log"] = true
		case strings.HasSuffix(name, ".t.envelope"):
			t.Errorf("a failed run wrote a routine envelope: %s", name)
		}
	}
	if !kinds["tx"] || !kinds["log"] {
		t.Errorf("kept envelopes %v", kinds)
	}
}

func TestATelemetryEnvelopeThatCannotBeWrittenIsDropped(t *testing.T) {
	r, _ := tracedReporter(t, 1)
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r.c.Dir = filepath.Join(file, "reports")
	r.writeItem("log", map[string]any{"items": []any{}}, "", nil)
	r.c.Dir = t.TempDir()
	r.writeItem("log", map[string]any{"bad": func() {}}, "", nil)
	r.writeItem("log", map[string]any{"big": strings.Repeat("x", DefaultMaxEnvelope)}, "", nil)
	if len(Queued(r.Dir())) != 0 {
		t.Fatalf("%v", Queued(r.Dir()))
	}
}

func TestOutcomesAreLogged(t *testing.T) {
	r, _ := tracedReporter(t, 1)
	r.LogOutcome("check", true, nil)
	r.LogOutcome("status", false, nil)
	r.LogOutcome("check", true, engine.ErrNoUpdate)
	r.LogOutcome("apply", true, errors.New("apply: the release is broken"))
	r.FlushLogs()
	var lines []string
	for _, item := range readEnvelopes(t, r.Dir(), true)[0][2]["items"].([]any) {
		line := item.(map[string]any)
		lines = append(lines, fmt.Sprintf("%s %s", line["level"], line["body"]))
	}
	want := []string{"info check: done", "info " + engine.ErrNoUpdate.Error(), "error apply: the release is broken"}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestANilReporterTracesNothing(t *testing.T) {
	var r *Reporter
	r.StartCommand("check")
	r.EnterPhase(engine.PhaseChecking)
	r.Step("x", "y")(nil)
	r.KeepLog("info", "x")
	r.FlushLogs()
	r.FinishCommand(nil)
	traced, _ := tracedReporter(t, 0)
	traced.StartCommand("")
	if traced.t != nil && traced.t.tx != nil {
		t.Error("a run with no command opened a transaction")
	}
}

func TestARunContinuesAFreshHandoff(t *testing.T) {
	r, clock := tracedReporter(t, 0.99)
	traceID, spanID := strings.Repeat("ab", 16), strings.Repeat("cd", 8)
	line := fmt.Sprintf("%s %s 1 %d\n", traceID, spanID, clock.Add(-30*time.Second).Unix())
	if err := os.MkdirAll(r.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Dir(), HandoffFile), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	r.StartCommand("download")
	r.FinishCommand(nil)
	got := readEnvelopes(t, r.Dir(), true)
	trace := got[0][2]["contexts"].(map[string]any)["trace"].(map[string]any)
	if trace["trace_id"] != traceID || trace["parent_span_id"] != spanID {
		t.Fatalf("trace %v, want the hand-off's trace under its span", trace)
	}
	dsc := got[0][0]["trace"].(map[string]any)
	if dsc["trace_id"] != traceID || dsc["sampled"] != "true" || dsc["public_key"] != "0123456789abcdef0123456789abcdef" ||
		dsc["release"] != "updater@0.1.0" {
		t.Errorf("sampling context %v", dsc)
	}
}

func TestAStaleOrMalformedHandoffIsIgnored(t *testing.T) {
	now := time.Unix(1797000000, 0)
	traceID, spanID := strings.Repeat("ab", 16), strings.Repeat("cd", 8)
	for _, line := range []string{
		fmt.Sprintf("%s %s 1 %d", traceID, spanID, now.Add(-121*time.Second).Unix()),
		fmt.Sprintf("%s %s 1 %d", traceID, spanID, now.Add(2*time.Minute).Unix()),
		fmt.Sprintf("%s %s 2 %d", traceID, spanID, now.Unix()),
		fmt.Sprintf("%s %s 1 x", traceID, spanID),
		fmt.Sprintf("%s %s 1 %d", strings.Repeat("zz", 16), spanID, now.Unix()),
		fmt.Sprintf("%s %s 1", traceID, spanID),
		"",
	} {
		if _, _, _, ok := parseHandoff(line, now); ok {
			t.Errorf("%q was continued", line)
		}
	}
	if id, span, sampled, ok := parseHandoff(fmt.Sprintf("%s %s 0 %d\n", traceID, spanID, now.Unix()), now); !ok ||
		id != traceID || span != spanID || sampled {
		t.Errorf("a fresh unsampled hand-off read as %q %q %v %v", id, span, sampled, ok)
	}
}
