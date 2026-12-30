// Package report is the on-device crash, error and telemetry reporter a servitor product can use: errors, notes
// (a rollback, an app the kernel killed), panics, a transaction per command with a span per update phase, and log
// lines, all written as Sentry envelopes into one on-device queue folder and sent from there by Send (or by any other
// sender that reads the same queue).
//
// Nothing is sent from the reporting process. Each event is a file in the queue, so an event written while the network
// is down (the usual reason an update fails) is not lost when a short-lived command exits, and several programs on one
// device (an updater, the apps it updates) can share one queue, one set of caps, one rate-limit file and one privacy
// rule. The envelopes are built by hand, with no dependency, in a fixed form: the queue's file names, classes,
// ceiling, drop notes, log budget, trace hand-off and rate-limit file are documented conventions, so a sender written
// in another language (an app's own, say) can write to and drain the same queue.
//
// A nil *Reporter takes every call and does nothing, so callers never check whether a run reports.
package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Defaults, the shared queue's: the ceiling the whole folder is held under, the largest envelope, and the error events
// one process may write (a command failing the same way in a loop must not fill the queue or the project's quota).
const (
	DefaultCeilingBytes = 8388608
	DefaultMaxEnvelope  = 262144
	DefaultPerProcess   = 5
)

// Config is what a product tells the reporter about itself. Only Dir and DSN are required.
type Config struct {
	// Dir is the queue folder. New returns nil (report nothing) when it is empty.
	Dir string
	// DSN is the Sentry project the envelopes are for; it is written into each envelope's header, which is how a
	// sender knows where to post it and how Sentry authenticates it. A DSN is a public client key.
	DSN string
	// App is the `app` tag every event carries (`updater`, `backup`, `supervisor`), and the transaction name's prefix.
	App string
	// Release is the event's release, e.g. `updater@1.2.3`.
	Release string
	// Environment is the event's environment, e.g. `production` (see Environment).
	Environment string
	// SDKName and SDKVersion name the client in every event; default `evermind.go` 1.0.0.
	SDKName, SDKVersion string
	// DeviceModel, when set, is the event's contexts.device.model. Nothing else about the device is sent.
	DeviceModel string
	// LogPrefix is what Logf puts before each stderr line (`app-update` writes `app-update: …`); default
	// `device-update`.
	LogPrefix string
	// Stderr is where Logf writes; default os.Stderr.
	Stderr io.Writer
	// MechanismType is the exception mechanism of a reported error or note; default `updater`.
	MechanismType string
	// SampleRates is the trace sample rate per environment; an environment not named uses `production`'s. Default
	// DefaultSampleRates.
	SampleRates map[string]float64
	// Expected adds the product's own failures that are no news to the engine's (Expected).
	Expected func(error) bool
	// Category names the product's own failures before the engine's (Category); "" falls through.
	Category func(error) string
	// Caps; zero means the default.
	CeilingBytes int64
	MaxEnvelope  int
	PerProcess   int
	// Now, Random and Roll replace the clock, crypto/rand and the sampling draw (tests).
	Now    func() time.Time
	Random func([]byte)
	Roll   func() float64
}

// Reporter writes one process's envelopes into the queue.
type Reporter struct {
	c     Config
	seen  map[string]bool
	count int
	t     *telemetry
}

// New is the reporter for one run, or nil when c.Dir is empty.
func New(c Config) *Reporter {
	if c.Dir == "" {
		return nil
	}
	if c.SDKName == "" {
		c.SDKName, c.SDKVersion = "evermind.go", "1.0.0"
	}
	if c.SDKVersion == "" {
		c.SDKVersion = "1.0.0"
	}
	if c.LogPrefix == "" {
		c.LogPrefix = "device-update"
	}
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	if c.MechanismType == "" {
		c.MechanismType = "updater"
	}
	if c.SampleRates == nil {
		c.SampleRates = DefaultSampleRates
	}
	if c.CeilingBytes == 0 {
		c.CeilingBytes = DefaultCeilingBytes
	}
	if c.MaxEnvelope == 0 {
		c.MaxEnvelope = DefaultMaxEnvelope
	}
	if c.PerProcess == 0 {
		c.PerProcess = DefaultPerProcess
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Random == nil {
		c.Random = randomBytes
	}
	if c.Roll == nil {
		c.Roll = rollSample
	}
	return &Reporter{c: c, seen: map[string]bool{}}
}

// Dir is the queue folder ("" for a nil reporter).
func (r *Reporter) Dir() string {
	if r == nil {
		return ""
	}
	return r.c.Dir
}

// Switch is the usual rule for whether a run reports, and into which folder: never under CI (`CI` set); with the
// variable `envVar` set to `off` never, set to an absolute folder always (queueing there), set to anything else never;
// unset, into deviceDir, which the product passes as "" when this is not the device (a developer's machine). It returns
// the folder, or "" and why not.
func Switch(getenv func(string) string, envVar, deviceDir, notDevice string) (string, string) {
	if getenv("CI") != "" {
		return "", "CI"
	}
	forced := getenv(envVar)
	switch {
	case forced == "off":
		return "", envVar + "=off"
	case strings.HasPrefix(forced, "/"):
		return forced, ""
	case forced != "":
		return "", envVar + " is neither off nor an absolute folder"
	}
	if deviceDir == "" {
		if notDevice == "" {
			notDevice = "not the device"
		}
		return "", notDevice
	}
	return deviceDir, ""
}

// Environment is the environment a channel reports as: `named` when set, else the channel, with `stable` (or no
// channel) as `production`.
func Environment(channel, named string) string {
	if named != "" {
		return named
	}
	if channel == "" || channel == "stable" {
		return "production"
	}
	return channel
}

// Report writes one event for err, raised in `command`, unless it is expected or this run has already written it or as
// many as it may. skip is how many callers above Report's to leave out of the stack. It never fails: a report that
// cannot be written must not change what the command does.
func (r *Reporter) Report(command string, err error, skip int) {
	if r == nil || err == nil || r.expected(err) {
		return
	}
	kind := r.category(err)
	r.write(problem{
		command:  command,
		level:    "error",
		kind:     kind,
		message:  err.Error(),
		handled:  true,
		frames:   stackFrames(skip + 1),
		mechType: r.c.MechanismType,
		// once per failure, whatever command reports it: an engine step reports a feed failure as "check" and then
		// returns it, and the command reports the same error again under its own name
		key:     "error\x00" + kind + "\x00" + err.Error(),
		grouped: true,
	})
}

// Note writes an event that is not a Go error (a rollback, an app the kernel killed). A run writes each command and kind
// once, whatever its message.
func (r *Reporter) Note(command, level, kind, message string, skip int) {
	if r == nil {
		return
	}
	r.write(problem{
		command:  command,
		level:    level,
		kind:     kind,
		message:  message,
		handled:  true,
		frames:   stackFrames(skip + 1),
		mechType: r.c.MechanismType,
		key:      command + "\x00" + kind,
		grouped:  true,
	})
}

// Panicked writes a fatal event for a recovered panic and ends the run's telemetry; the caller panics again so the
// process still dies loudly.
func (r *Reporter) Panicked(command string, value any) {
	if r == nil {
		return
	}
	r.write(problem{
		command:  command,
		level:    "fatal",
		kind:     "panic",
		message:  fmt.Sprint(value),
		handled:  false,
		frames:   stackFrames(3),
		mechType: "panic",
	})
	r.FinishCommand(errors.New("panic"))
}

// Recover, deferred directly (`defer r.Recover("apply")`), reports a panic and panics again, so the process still dies
// with Go's own trace on stderr.
func (r *Reporter) Recover(command string) {
	if p := recover(); p != nil {
		r.Panicked(command, p)
		panic(p)
	}
}

func (r *Reporter) write(p problem) {
	key := p.key
	if key == "" {
		key = p.command + "\x00" + p.kind + "\x00" + p.message
	}
	if r.seen[key] || r.count >= r.c.PerProcess {
		return
	}
	now := r.c.Now()
	id := randomHex(r.c.Random, 16)
	body, err := r.encodeEnvelope("event", r.event(p, id, now), id, nil, now, r.samplingContext())
	if err != nil || !r.enqueue(nextEnvelopeName(r.c.Dir, now, id), body) {
		return
	}
	r.seen[key] = true
	r.count++
}

// encodeEnvelope is one item's envelope, exactly as it will be posted: a header with the DSN, the item header with
// `extra` added to it, then the payload. An empty `id` leaves event_id out, as a log item has none; `trace` is the run's
// dynamic sampling context.
func (r *Reporter) encodeEnvelope(itemType string, payload map[string]any, id string, extra map[string]any, now time.Time,
	trace map[string]any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	header := map[string]any{"sent_at": now.UTC().Format(time.RFC3339), "dsn": r.c.DSN}
	if id != "" {
		header["event_id"] = id
	}
	if trace != nil {
		header["trace"] = trace
	}
	item := map[string]any{"type": itemType, "length": len(body)}
	for k, v := range extra {
		item[k] = v
	}
	h, _ := json.Marshal(header)
	i, _ := json.Marshal(item)
	return []byte(string(h) + "\n" + string(i) + "\n" + string(body) + "\n"), nil
}

// enqueue writes one envelope into the queue as `name`, through a .tmp and a rename so a sender never reads half of
// one, then trims the queue. An envelope over the size cap, or one the disk cannot take, is dropped: false.
func (r *Reporter) enqueue(name string, body []byte) bool {
	if len(body) > r.c.MaxEnvelope || os.MkdirAll(r.c.Dir, 0o755) != nil {
		return false
	}
	tmp := filepath.Join(r.c.Dir, name+".tmp")
	if os.WriteFile(tmp, body, 0o644) != nil || os.Rename(tmp, filepath.Join(r.c.Dir, name)) != nil {
		os.Remove(tmp)
		return false
	}
	Trim(r.c.Dir, r.c.CeilingBytes)
	return true
}

// EnvelopeSuffix is the queue's file suffix; anything else in the folder (rate limits, drops, a .tmp, an app's spool) is
// not an envelope.
const EnvelopeSuffix = ".envelope"

// Queued is the queue's envelope file names, in name order (oldest first: names sort by time).
func Queued(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), EnvelopeSuffix) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// nextEnvelopeName is a name that sorts after every envelope already queued: zero-padded seconds, a sequence within
// that second, the event id. The seconds never go below the newest name's, so a clock that went back (a device with no
// time set boots in 1970) cannot make this event the oldest, which is the one trimming drops.
func nextEnvelopeName(dir string, now time.Time, id string) string {
	stamp, seq := now.Unix(), int64(0)
	if names := Queued(dir); len(names) > 0 {
		parts := strings.SplitN(names[len(names)-1], "-", 3)
		if len(parts) == 3 {
			last, err1 := strconv.ParseInt(parts[0], 10, 64)
			lastSeq, err2 := strconv.ParseInt(parts[1], 10, 64)
			if err1 == nil && err2 == nil && last >= stamp {
				stamp, seq = last, lastSeq+1
			}
		}
	}
	return fmt.Sprintf("%012d-%06d-%s%s", stamp, seq, id, EnvelopeSuffix)
}

// queueClass is an envelope's class from its name: 0 routine logs and transactions (`.t.envelope`), 1 those of a run
// that had an error (`.k.envelope`), 2 errors. Trimming drops lower classes first; sending goes higher classes first.
func queueClass(name string) int {
	switch {
	case strings.HasSuffix(name, ".t.envelope"):
		return 0
	case strings.HasSuffix(name, ".k.envelope"):
		return 1
	}
	return 2
}

// Trim holds the queue folder under `ceiling` bytes: everything in the folder counts, and the oldest routine envelopes go
// first, then kept ones, then errors, each drop noted in the drop file.
func Trim(dir string, ceiling int64) {
	if ceiling <= 0 {
		ceiling = DefaultCeilingBytes
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			total += info.Size()
		}
	}
	names := Queued(dir)
	for class := 0; class <= 2 && total > ceiling; class++ {
		for _, name := range names {
			if total <= ceiling {
				return
			}
			if queueClass(name) != class {
				continue
			}
			path := filepath.Join(dir, name)
			raw, rerr := os.ReadFile(path)
			if rerr != nil || os.Remove(path) != nil {
				continue
			}
			total -= int64(len(raw))
			noteDrop(dir, raw, name, "space")
		}
	}
}

// DroppedFile is the drop file beside the envelopes: one line per data category of each dropped envelope.
const DroppedFile = "dropped"

// noteDrop appends the drop lines for one removed envelope: its project's DSN, why, the data category, how many, and its
// name's stamp. An envelope that names no project is dropped without a note, since there is nowhere to report it.
func noteDrop(dir string, raw []byte, name, why string) {
	lines := strings.SplitN(string(raw), "\n", 3)
	var header struct {
		DSN string `json:"dsn"`
	}
	var item struct {
		Type      string `json:"type"`
		ItemCount int    `json:"item_count"`
	}
	if len(lines) < 3 || json.Unmarshal([]byte(lines[0]), &header) != nil || header.DSN == "" {
		return
	}
	_ = json.Unmarshal([]byte(lines[1]), &item)
	stamp, _ := strconv.ParseInt(strings.SplitN(name, "-", 2)[0], 10, 64)
	line := func(category string, n int) string {
		return fmt.Sprintf("%s\t%s\t%s\t%d\t%d\n", header.DSN, why, category, n, stamp)
	}
	var text string
	switch item.Type {
	case "log":
		text = line("log_item", item.ItemCount) + line("log_byte", len(lines[2]))
	case "transaction":
		text = line("transaction", 1) + line("span", max(strings.Count(lines[2], `"span_id"`), 1))
	default:
		text = line("error", 1)
	}
	f, err := os.OpenFile(filepath.Join(dir, DroppedFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(text)
	f.Close()
}
