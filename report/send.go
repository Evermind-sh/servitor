package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Sending, by Sentry's offline-caching, rate-limiting and client-report rules, so any sender that follows them may
// drain a shared queue: one POST per file, errors first, then the logs and traces kept with them,
// then routine ones, each oldest first; each to the project its own header's DSN names; at most Batch a pass with Gap
// between posts, so a device back online after days drains its backlog over a few passes. A 2xx removes the file; any
// other 4xx/5xx will not succeed if sent again, so the file is removed and noted in the drop file (a 429 is not noted:
// Sentry counts that one itself); a network error or a 1xx/3xx keeps it and ends the pass (offline: the next pass tries
// again). An answer that sets a rate limit holds that project's files of that category until it ends, across passes, in
// the rate-limit file. A file that is not a whole envelope is removed and noted.

// RateLimitsFile is the rate limits beside the envelopes: `<endpoint>#<category> <until unix seconds>` a line.
const RateLimitsFile = "rate-limits"

// SendOptions tunes a pass. Zero values are the defaults.
type SendOptions struct {
	// Client posts; default a client with a 10 s timeout.
	Client *http.Client
	// Batch is the posts one pass makes (default 20); Gap the pause between two (default 1 s).
	Batch int
	Gap   time.Duration
	// Endpoint, when set, receives every envelope instead of the endpoint its DSN names (a relay in front of Sentry).
	Endpoint string
	// Now and Sleep replace the clock and the pause (tests).
	Now   func() time.Time
	Sleep func(time.Duration)
}

// SendResult is what a pass did.
type SendResult struct {
	Sent    int
	Dropped int
	// Held is the files left for a project under a rate limit.
	Held int
	// More is whether sendable files are left because the pass reached its batch: another pass should follow soon.
	More bool
	// Offline is whether a post failed on the network.
	Offline bool
}

// pending is the queue's envelopes in the order they are sent: errors, then kept telemetry, then routine, each oldest
// first.
func pending(dir string) []string {
	names := Queued(dir)
	sort.SliceStable(names, func(i, j int) bool { return queueClass(names[i]) > queueClass(names[j]) })
	return names
}

// Send posts up to a batch of the queue's envelopes in `dir`, stopping at the first answer that should be retried.
func Send(dir string, o SendOptions) SendResult {
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if o.Batch <= 0 {
		o.Batch = 20
	}
	if o.Gap == 0 {
		o.Gap = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = time.Sleep
	}
	var result SendResult
	limitsPath := filepath.Join(dir, RateLimitsFile)
	raw, _ := os.ReadFile(limitsPath)
	held := decodeLimits(string(raw))
	changed := false
	posts := 0
	for _, name := range pending(dir) {
		path := filepath.Join(dir, name)
		contents, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		url := ""
		if validEnvelope(contents) {
			url = EnvelopeURL(dsnOf(contents))
			if url != "" && o.Endpoint != "" {
				url = o.Endpoint
			}
		}
		kind := envelopeCategory(contents)
		key := url + "#" + kind
		now := o.Now().Unix()
		switch {
		case url == "":
			os.Remove(path)
			noteDrop(dir, contents, name, "unreadable")
			result.Dropped++
		case held[key] > now:
			result.Held++
		case posts >= o.Batch:
			result.More = true
		default:
			if posts > 0 {
				o.Sleep(o.Gap)
			}
			posts++
			status, header := post(o.Client, url, contents)
			if wait, ok := limitWait(status, header, kind); ok {
				held[key] = o.Now().Unix() + wait
				changed = true
			}
			switch outcome(status) {
			case "retry":
				result.Offline = status == 0
				return finish(limitsPath, held, changed, o.Now().Unix(), result)
			case "sent":
				os.Remove(path)
				result.Sent++
			default:
				os.Remove(path)
				result.Dropped++
				if status != http.StatusTooManyRequests {
					noteDrop(dir, contents, name, "refused")
				}
			}
		}
		if result.More {
			break
		}
	}
	return finish(limitsPath, held, changed, o.Now().Unix(), result)
}

func finish(path string, held map[string]int64, changed bool, now int64, r SendResult) SendResult {
	if changed {
		_ = os.WriteFile(path, []byte(encodeLimits(held, now)), 0o644)
	}
	return r
}

func post(client *http.Client, url string, body []byte) (int, http.Header) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/x-sentry-envelope")
	res, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	res.Body.Close()
	return res.StatusCode, res.Header
}

// outcome of an HTTP status: 2xx sent, any 4xx/5xx (a 429 included: Sentry says to discard a rate-limited envelope)
// drop, anything else (1xx, 3xx, or 0 for a network error) retry, because nothing says it will never work.
func outcome(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "sent"
	case status >= 400 && status < 600:
		return "drop"
	}
	return "retry"
}

// validEnvelope is whether `contents` is a whole envelope: a JSON header line, then items each with a JSON header
// whose length is exactly its payload's, each line ending in a newline.
func validEnvelope(contents []byte) bool {
	text := string(contents)
	if !strings.HasSuffix(text, "\n") {
		return false
	}
	first := strings.IndexByte(text, '\n')
	var header map[string]any
	if json.Unmarshal([]byte(text[:first]), &header) != nil {
		return false
	}
	at, items := first+1, 0
	for at < len(text) {
		eol := strings.IndexByte(text[at:], '\n')
		if eol < 0 {
			return false
		}
		eol += at
		var item map[string]any
		if json.Unmarshal([]byte(text[at:eol]), &item) != nil {
			return false
		}
		length, ok := item["length"].(float64)
		end := eol + 1 + int(length)
		if !ok || length < 0 || end >= len(text) || text[end] != '\n' {
			return false
		}
		at, items = end+1, items+1
	}
	return items > 0
}

func dsnOf(contents []byte) string {
	line, _, _ := strings.Cut(string(contents), "\n")
	var header struct {
		DSN string `json:"dsn"`
	}
	_ = json.Unmarshal([]byte(line), &header)
	return header.DSN
}

// categories is the rate-limit category of an item type; anything else (an event) is `error`.
var categories = map[string]string{
	"transaction": "transaction", "log": "log_item", "trace_metric": "trace_metric", "session": "session",
	"profile_chunk": "profile_chunk",
}

func envelopeCategory(contents []byte) string {
	lines := strings.SplitN(string(contents), "\n", 3)
	if len(lines) < 2 {
		return "error"
	}
	var item struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(lines[1]), &item)
	if kind, ok := categories[item.Type]; ok {
		return kind
	}
	return "error"
}

var dsnPattern = regexp.MustCompile(`^(https?)://[^@]+@([A-Za-z0-9.\-]+(?::\d+)?)/(\d+)/?$`)

// EnvelopeURL is the endpoint a DSN posts to: `https://<key>@<host>/<project>` becomes
// `https://<host>/api/<project>/envelope/`; "" when it is not a DSN.
func EnvelopeURL(dsn string) string {
	m := dsnPattern.FindStringSubmatch(dsn)
	if m == nil || m[2] == "" {
		return ""
	}
	if n, _ := strconv.Atoi(m[3]); n == 0 {
		return ""
	}
	return fmt.Sprintf("%s://%s/api/%s/envelope/", m[1], m[2], m[3])
}

// Rate limits: the longest `X-Sentry-Rate-Limits` entry that covers the category wins; without one a 429's
// Retry-After counts, and a 429 with neither means 60 seconds. A limit longer than a day is read as a day, so a clock or
// header gone wrong cannot silence a device for good.
const (
	defaultLimit = 60
	maxLimit     = 86400
)

func covers(categories, kind string) bool {
	if categories == "" {
		return true
	}
	for _, c := range strings.Split(categories, ";") {
		if c == kind || (c == "default" && kind == "error") {
			return true
		}
	}
	return false
}

func limitWait(status int, h http.Header, kind string) (int64, bool) {
	if spec := h.Get("X-Sentry-Rate-Limits"); spec != "" {
		longest := int64(-1)
		for _, entry := range strings.Split(spec, ",") {
			parts := strings.SplitN(strings.TrimSpace(entry), ":", 3)
			if len(parts) < 2 {
				continue
			}
			seconds, err := strconv.ParseInt(parts[0], 10, 64)
			if err == nil && covers(parts[1], kind) && seconds > longest {
				longest = seconds
			}
		}
		if longest >= 0 {
			return min(longest, maxLimit), true
		}
	}
	if status == http.StatusTooManyRequests {
		if after, err := strconv.ParseInt(strings.TrimSpace(h.Get("Retry-After")), 10, 64); err == nil {
			return min(after, maxLimit), true
		}
		return defaultLimit, true
	}
	return 0, false
}

func decodeLimits(text string) map[string]int64 {
	out := map[string]int64{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if until, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
			out[fields[0]] = until
		}
	}
	return out
}

// encodeLimits is the limits still in force at `now`, sorted so the same limits always write the same file.
func encodeLimits(held map[string]int64, now int64) string {
	var lines []string
	for target, until := range held {
		if until > now {
			lines = append(lines, fmt.Sprintf("%s %d", target, until))
		}
	}
	sort.Strings(lines)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// QueueStatus is what the queue folder holds.
type QueueStatus struct {
	Envelopes int   `json:"envelopes"`
	Errors    int   `json:"errors"`
	Bytes     int64 `json:"bytes"`
	// Oldest is the oldest envelope's stamp (Unix seconds), 0 for an empty queue.
	Oldest int64 `json:"oldest"`
	// Limited is the rate limits still in force, by endpoint and category, until when.
	Limited map[string]int64 `json:"limited,omitempty"`
}

// Status describes the queue in `dir`.
func Status(dir string, now time.Time) QueueStatus {
	var s QueueStatus
	for _, name := range Queued(dir) {
		s.Envelopes++
		if queueClass(name) == 2 {
			s.Errors++
		}
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
			s.Bytes += info.Size()
		}
		if stamp, err := strconv.ParseInt(strings.SplitN(name, "-", 2)[0], 10, 64); err == nil && (s.Oldest == 0 || stamp < s.Oldest) {
			s.Oldest = stamp
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, RateLimitsFile))
	for k, until := range decodeLimits(string(raw)) {
		if until > now.Unix() {
			if s.Limited == nil {
				s.Limited = map[string]int64{}
			}
			s.Limited[k] = until
		}
	}
	return s
}
