package report

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Evermind-sh/servitor/engine"
)

// Logs and traces, through the same queue as the errors. Each command a run carries out (check, download, apply,
// rollback…) is one transaction, and each update phase it passes through (downloading, verifying, installing…) is a
// child span, so Sentry shows where an update spent its time and where it stopped. Whether a run traces is decided once,
// from the environment's sample rate (or a fresh hand-off from the program that started it). Log lines at info and up
// go into `log` envelopes, written when the run ends, every hundred lines or every minute, within a day's budget shared
// by everything that writes into the queue. One trace id per run links its error, its logs and its transaction.

// DefaultSampleRates is the trace sample rate per environment; `production` also stands for one not named.
var DefaultSampleRates = map[string]float64{"production": 0.1, "beta": 0.5, "sentry-test": 1.0}

// The log caps: lines a batch holds, how often a long run flushes, lines a run ships, and the day's budget shared with
// everything else writing into the queue (the LogBudgetFile).
const (
	logBatch        = 100
	logFlushEvery   = time.Minute
	logPerProcess   = 500
	logPerDay       = 5000
	logPerDayBytes  = 655360
	LogBudgetFile   = "log-budget"
	logContentType  = "application/vnd.sentry.items.log+json"
	shippedMinLevel = 2 // info
)

var logRank = map[string]int{"debug": 1, "info": 2, "warn": 3, "error": 4}
var logSeverity = map[string]int{"debug": 5, "info": 9, "warn": 13, "error": 17}

// span is one timed piece: a transaction's root or a child.
type span struct {
	id, parent, op, description, status string
	start, end                          time.Time
}

// HandoffFile is the hand-off file in the queue folder (`<trace> <span> <sampled 0|1> <unix>`) that a program which
// starts this one leaves, so this run joins its trace; it is continued when at most handoffMaxAge old.
const (
	HandoffFile   = "trace-parent"
	handoffMaxAge = 120 * time.Second
)

// telemetry is a run's trace and log buffer.
type telemetry struct {
	traceID, runSpan string
	// parentSpan is the starting program's span this run continues, the transaction's parent; "" for a run of its own.
	parentSpan string
	sampled    bool
	tx         *span
	name       string
	phase      *span
	lastPhase  string
	spans      []*span
	logs       []map[string]any
	shipped    int
	flushed    time.Time
}

// OffPrefix names log lines when reports are off (a nil Reporter). A product sets it once, e.g. "app-update", so its log
// keeps one name whether or not reporting is on.
var OffPrefix = "device-update"

// Logf writes one line to stderr as `<LogPrefix>: text` (the level is not printed) and keeps it for shipping. With a nil
// reporter it only prints, as `<OffPrefix>: text`.
func (r *Reporter) Logf(level, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if r == nil {
		fmt.Fprintf(os.Stderr, "%s: %s\n", OffPrefix, text)
		return
	}
	fmt.Fprintf(r.c.Stderr, "%s: %s\n", r.c.LogPrefix, text)
	r.KeepLog(level, text)
}

func (r *Reporter) telemetryOf() *telemetry {
	if r.t == nil {
		rate, named := r.c.SampleRates[r.c.Environment]
		if !named {
			rate = r.c.SampleRates["production"]
		}
		r.t = &telemetry{traceID: randomHex(r.c.Random, 16), runSpan: randomHex(r.c.Random, 8), sampled: r.c.Roll() < rate,
			flushed: r.c.Now()}
		if text, err := os.ReadFile(filepath.Join(r.c.Dir, HandoffFile)); err == nil {
			if traceID, spanID, sampled, ok := parseHandoff(string(text), r.c.Now()); ok {
				r.t.traceID, r.t.parentSpan, r.t.sampled = traceID, spanID, sampled
			}
		}
	}
	return r.t
}

// TraceID is the run's trace id ("" for a nil reporter), for a product that hands its trace on to a program it starts.
func (r *Reporter) TraceID() string {
	if r == nil {
		return ""
	}
	return r.telemetryOf().traceID
}

// samplingContext is the envelope header's dynamic sampling context: the run's trace, the project's public key, the
// release, the environment and the run's sampling decision, as strings.
func (r *Reporter) samplingContext() map[string]any {
	t := r.telemetryOf()
	return map[string]any{
		"trace_id": t.traceID, "public_key": PublicKey(r.c.DSN), "release": r.c.Release, "environment": r.c.Environment,
		"sampled": strconv.FormatBool(t.sampled),
	}
}

// PublicKey is a DSN's public key, the part before the `@`.
func PublicKey(dsn string) string {
	rest := dsn
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	return strings.SplitN(rest, "@", 2)[0]
}

// parseHandoff reads a hand-off line: its trace, span and sampling decision, when it is well formed and fresh.
func parseHandoff(text string, now time.Time) (string, string, bool, bool) {
	fields := strings.Fields(text)
	if len(fields) < 4 || len(fields[0]) != 32 || len(fields[1]) != 16 || !isHex(fields[0]) || !isHex(fields[1]) {
		return "", "", false, false
	}
	at, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || (fields[2] != "0" && fields[2] != "1") {
		return "", "", false, false
	}
	age := now.Sub(time.Unix(at, 0))
	if age < -time.Minute || age > handoffMaxAge {
		return "", "", false, false
	}
	return fields[0], fields[1], fields[2] == "1", true
}

func isHex(s string) bool {
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// traceContext is the trace and span an event or a log line made now carries.
func (r *Reporter) traceContext() (string, string) {
	t := r.telemetryOf()
	if t.phase != nil {
		return t.traceID, t.phase.id
	}
	if t.tx != nil {
		return t.traceID, t.tx.id
	}
	return t.traceID, t.runSpan
}

func (r *Reporter) newSpan(op, description, parent string) *span {
	return &span{id: randomHex(r.c.Random, 8), parent: parent, op: op, description: description, start: r.c.Now()}
}

// StartCommand opens the run's transaction for `command`, named `<App>.<command>`, when the run traces.
func (r *Reporter) StartCommand(command string) {
	if r == nil || command == "" {
		return
	}
	t := r.telemetryOf()
	if !t.sampled || t.tx != nil {
		return
	}
	t.name = r.c.App + "." + command
	t.tx = r.newSpan(t.name, command, t.parentSpan)
}

// EnterPhase ends the phase span that is open and opens one for `phase`; engine.PhaseFailed opens none, it marks the
// open one as where the update failed. It logs `update: <phase>`.
func (r *Reporter) EnterPhase(phase string) {
	if r == nil {
		return
	}
	t := r.telemetryOf()
	if t.lastPhase == phase {
		return
	}
	t.lastPhase = phase
	switch {
	case t.tx == nil:
	case phase == engine.PhaseFailed:
		// the phase it failed in is the span that failed, and the error links to it; before any, there is none
		if t.phase != nil {
			t.phase.end, t.phase.status = r.c.Now(), "internal_error"
		}
	default:
		if t.phase != nil && t.phase.end.IsZero() {
			t.phase.end, t.phase.status = r.c.Now(), "ok"
		}
		t.phase = r.newSpan("update."+phase, phase, t.tx.id)
		t.spans = append(t.spans, t.phase)
	}
	r.Logf("info", "update: %s", phase)
}

// Step opens a child span of the run's transaction for one piece of a command and returns what ends it with a status;
// with no transaction open it times nothing.
func (r *Reporter) Step(op, description string) func(error) {
	if r == nil || r.telemetryOf().tx == nil {
		return func(error) {}
	}
	t := r.t
	s := r.newSpan(op, description, t.tx.id)
	t.spans = append(t.spans, s)
	return func(err error) {
		if s.end.IsZero() {
			s.end, s.status = r.c.Now(), r.spanStatus(err)
		}
	}
}

// spanStatus is a span's status for how its piece ended: an expected failure (offline, up to date) is still `ok`.
func (r *Reporter) spanStatus(err error) string {
	if err != nil && !r.expected(err) {
		return "internal_error"
	}
	return "ok"
}

// FinishCommand ends the run: its transaction (with `err` deciding the status) and its last log batch go to the queue.
func (r *Reporter) FinishCommand(err error) {
	if r == nil {
		return
	}
	t := r.telemetryOf()
	if t.tx != nil {
		status, now := r.spanStatus(err), r.c.Now()
		if t.phase != nil && t.phase.end.IsZero() {
			t.phase.end, t.phase.status = now, status
		}
		t.tx.end, t.tx.status = now, status
		r.writeTransaction(t)
		t.tx, t.phase, t.spans = nil, nil, nil
	}
	r.FlushLogs()
}

func (r *Reporter) writeTransaction(t *telemetry) {
	spans := make([]map[string]any, 0, len(t.spans))
	for _, s := range t.spans {
		spans = append(spans, map[string]any{
			"span_id": s.id, "parent_span_id": s.parent, "trace_id": t.traceID, "op": s.op,
			"description": s.description, "start_timestamp": unixSeconds(s.start), "timestamp": unixSeconds(s.end),
			"status": s.status,
		})
	}
	id := randomHex(r.c.Random, 16)
	traceContext := map[string]any{"trace_id": t.traceID, "span_id": t.tx.id, "op": t.tx.op, "status": t.tx.status}
	if t.tx.parent != "" {
		traceContext["parent_span_id"] = t.tx.parent
	}
	payload := map[string]any{
		"type": "transaction", "event_id": id, "transaction": t.name, "platform": "go",
		"start_timestamp": unixSeconds(t.tx.start), "timestamp": unixSeconds(t.tx.end),
		"release": r.c.Release, "environment": r.c.Environment,
		"sdk":      map[string]any{"name": r.c.SDKName, "version": r.c.SDKVersion},
		"tags":     map[string]any{"app": r.c.App},
		"contexts": map[string]any{"trace": traceContext},
	}
	if len(spans) > 0 {
		payload["spans"] = spans
	}
	r.writeItem("transaction", payload, id, nil)
}

// KeepLog buffers one line for shipping, at info and up, within the run's cap; a full batch, or one a minute old, is
// written at once.
func (r *Reporter) KeepLog(level, text string) {
	if r == nil || logRank[level] < shippedMinLevel || r.telemetryOf().shipped >= logPerProcess {
		return
	}
	t := r.t
	traceID, spanID := r.traceContext()
	t.logs = append(t.logs, map[string]any{
		"timestamp": unixSeconds(r.c.Now()), "trace_id": traceID, "span_id": spanID, "level": level,
		"body": Scrub(text), "severity_number": logSeverity[level],
		"attributes": map[string]any{
			"sentry.environment": map[string]any{"value": r.c.Environment, "type": "string"},
			"sentry.release":     map[string]any{"value": r.c.Release, "type": "string"},
			"sentry.sdk.name":    map[string]any{"value": r.c.SDKName, "type": "string"},
			"sentry.sdk.version": map[string]any{"value": r.c.SDKVersion, "type": "string"},
			"app":                map[string]any{"value": r.c.App, "type": "string"},
		},
	})
	t.shipped++
	if len(t.logs) >= logBatch || r.c.Now().Sub(t.flushed) >= logFlushEvery {
		r.FlushLogs()
	}
}

// FlushLogs writes the buffered lines as one `log` envelope, within the day's shared budget.
func (r *Reporter) FlushLogs() {
	if r == nil {
		return
	}
	t := r.telemetryOf()
	t.flushed = r.c.Now()
	if len(t.logs) == 0 {
		return
	}
	day := r.c.Now().UTC().Format("2006-01-02")
	count, bytes := readLogBudget(filepath.Join(r.c.Dir, LogBudgetFile), day)
	var keep []map[string]any
	for _, item := range t.logs {
		size := len(item["body"].(string))
		if count >= logPerDay || bytes+size > logPerDayBytes {
			break
		}
		keep = append(keep, item)
		count, bytes = count+1, bytes+size
	}
	t.logs = nil
	if len(keep) == 0 {
		return
	}
	r.writeItem("log", map[string]any{"items": keep}, "", map[string]any{"item_count": len(keep), "content_type": logContentType})
	_ = os.WriteFile(filepath.Join(r.c.Dir, LogBudgetFile), []byte(fmt.Sprintf("%s %d %d\n", day, count, bytes)), 0o644)
}

// readLogBudget is the day's count and bytes so far from the shared budget file, or zeros for another day.
func readLogBudget(path, day string) (int, int) {
	raw, err := os.ReadFile(path)
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) != 3 || fields[0] != day {
		return 0, 0
	}
	count, _ := strconv.Atoi(fields[1])
	bytes, _ := strconv.Atoi(fields[2])
	return count, bytes
}

// writeItem writes one telemetry envelope, named with the run's trace and its kind: kept (`.k.envelope`) when this run
// reported an error, so it stays as long as the error does, and routine (`.t.envelope`) otherwise.
func (r *Reporter) writeItem(itemType string, payload map[string]any, id string, extra map[string]any) {
	now := r.c.Now()
	body, err := r.encodeEnvelope(itemType, payload, id, extra, now, r.samplingContext())
	if err != nil {
		return
	}
	if id == "" {
		id = randomHex(r.c.Random, 16)
	}
	kind, class := "log", "t"
	if itemType == "transaction" {
		kind = "tx"
	}
	if r.count > 0 {
		class = "k"
	}
	name := fmt.Sprintf("%s.%s.%s.%s.envelope", strings.TrimSuffix(nextEnvelopeName(r.c.Dir, now, id), EnvelopeSuffix),
		r.telemetryOf().traceID, kind, class)
	r.enqueue(name, body)
}

func unixSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// rollSample is the run's draw against the sample rate.
func rollSample() float64 { return rand.Float64() }

// LogOutcome is a command's last line: done for a traced command, and the error for any; an expected failure (offline,
// up to date, busy) is info, the rest an error.
func (r *Reporter) LogOutcome(command string, traced bool, err error) {
	switch {
	case err == nil && traced:
		r.Logf("info", "%s: done", command)
	case err != nil && (Expected(err) || (r != nil && r.expected(err))):
		r.Logf("info", "%v", err)
	case err != nil:
		r.Logf("error", "%v", err)
	}
}
