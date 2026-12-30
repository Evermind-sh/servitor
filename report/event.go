package report

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Evermind-sh/servitor/engine"
)

// problem is one thing to report, before it becomes an event.
type problem struct {
	command  string
	level    string
	kind     string
	message  string
	handled  bool
	frames   []map[string]any
	mechType string
	// key is what a run's repeats are told apart by (command, kind and message when empty); grouped is whether Sentry
	// groups it by command and kind rather than by its stack, which for an error observed in a command is the same for
	// all.
	key     string
	grouped bool
}

// MaxMessage is the longest exception value or log body sent, in bytes.
const MaxMessage = 300

// event is the payload, with nothing in it but what is listed here: no `user` at all and `sdk.settings.infer_ip =
// "never"`, so Sentry keeps no address; no device id, token, network name or file contents. The message is scrubbed
// (Scrub) and clipped.
func (r *Reporter) event(p problem, id string, now time.Time) map[string]any {
	exception := map[string]any{
		"type":      p.kind,
		"value":     Scrub(p.message),
		"mechanism": map[string]any{"type": p.mechType, "handled": p.handled},
	}
	if len(p.frames) > 0 {
		exception["stacktrace"] = map[string]any{"frames": p.frames}
	}
	contexts := map[string]any{"runtime": map[string]any{"name": "go", "version": runtime.Version()}}
	if r.c.DeviceModel != "" {
		contexts["device"] = map[string]any{"model": r.c.DeviceModel}
	}
	ev := map[string]any{
		"event_id":    id,
		"timestamp":   now.UTC().Format(time.RFC3339),
		"platform":    "go",
		"level":       p.level,
		"release":     r.c.Release,
		"environment": r.c.Environment,
		"sdk":         map[string]any{"name": r.c.SDKName, "version": r.c.SDKVersion, "settings": map[string]any{"infer_ip": "never"}},
		"tags":        map[string]any{"app": r.c.App, "command": p.command},
		"contexts":    contexts,
		"exception":   map[string]any{"values": []any{exception}},
	}
	traceID, spanID := r.traceContext()
	contexts["trace"] = map[string]any{"trace_id": traceID, "span_id": spanID}
	if p.grouped {
		ev["fingerprint"] = []string{p.command, p.kind}
	}
	return ev
}

// Expected is a failure that is no news: the network is down or slow, the server is having trouble (it reports its
// own), the release is already current, another updater holds the lock, or the product refused for now.
func Expected(err error) bool {
	if errors.Is(err, engine.ErrNoUpdate) || errors.Is(err, engine.ErrBusy) || errors.Is(err, engine.ErrStalled) ||
		errors.Is(err, engine.ErrRefused) || engine.IsNetworkError(err) {
		return true
	}
	var status *engine.HTTPStatusError
	return errors.As(err, &status) && (status.Status >= 500 || status.Status == 429)
}

func (r *Reporter) expected(err error) bool {
	return Expected(err) || (r.c.Expected != nil && r.c.Expected(err))
}

// Category is the exception's type, what Sentry titles and groups by: what kind of failure, by the engine's sentinels,
// else the HTTP status, else the innermost error's Go type (a code name, never data). A full disk is `DiskFull`.
func Category(err error) string {
	switch {
	case errors.Is(err, engine.ErrSignature), errors.Is(err, engine.ErrSigMalformed), errors.Is(err, engine.ErrTreeChanged):
		return "SignatureRefused"
	case errors.Is(err, engine.ErrNoTrustList):
		return "NoTrustedKey"
	case errors.Is(err, engine.ErrHashMismatch):
		return "ChecksumMismatch"
	case errors.Is(err, engine.ErrPatchBase):
		return "PatchBaseDamaged"
	case errors.Is(err, engine.ErrBadFeed):
		return "BadFeed"
	case errors.Is(err, engine.ErrDowngrade):
		return "Downgrade"
	case errors.Is(err, engine.ErrTooLarge):
		return "TooLarge"
	case errors.Is(err, syscall.ENOSPC):
		return "DiskFull"
	}
	var status *engine.HTTPStatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("HTTP%d", status.Status)
	}
	inner := err
	for next := errors.Unwrap(inner); next != nil; next = errors.Unwrap(inner) {
		inner = next
	}
	return fmt.Sprintf("%T", inner)
}

func (r *Reporter) category(err error) string {
	if r.c.Category != nil {
		if kind := r.c.Category(err); kind != "" {
			return kind
		}
	}
	return Category(err)
}

var (
	queryPattern  = regexp.MustCompile(`\?[^\s"']*`)
	ipv4Pattern   = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	ipv6Pattern   = regexp.MustCompile(`\[?\b[0-9A-Fa-f]{0,4}(:[0-9A-Fa-f]{0,4}){2,7}\b\]?`)
	secretPattern = regexp.MustCompile(`[A-Za-z0-9+=_-]{24,}`)
	digitPattern  = regexp.MustCompile(`[0-9]`)
	homePattern   = regexp.MustCompile(`/(Users|home)/[^/\s]+`)
)

// Scrub is a message made safe to send: no query strings, addresses, long keys or hashes, or home folders, clipped to
// MaxMessage bytes on a character boundary.
func Scrub(text string) string {
	text = queryPattern.ReplaceAllString(text, "?…")
	text = ipv4Pattern.ReplaceAllString(text, "[address]")
	text = ipv6Pattern.ReplaceAllString(text, "[address]")
	// a run with a digit in it is a key, a token or a hash; a long name without one is a word
	text = secretPattern.ReplaceAllStringFunc(text, func(run string) string {
		if digitPattern.MatchString(run) {
			return "[redacted]"
		}
		return run
	})
	text = homePattern.ReplaceAllString(text, "~")
	if len(text) <= MaxMessage {
		return text
	}
	cut := MaxMessage - len("...")
	for cut > 0 && text[cut]&0xC0 == 0x80 {
		cut--
	}
	return text[:cut] + "..."
}

// stackFrames is the caller's stack, oldest first as Sentry wants it, `skip` frames above stackFrames' own caller left
// out. Function names, files and lines come from the binary's own tables, which -s -w keeps, and -trimpath makes the
// files module paths, so they are readable as sent.
func stackFrames(skip int) []map[string]any {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(skip+2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	var innermostFirst []map[string]any
	for {
		f, more := frames.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, "runtime.") && !strings.HasPrefix(f.Function, "testing.") {
			module, function := splitFunction(f.Function)
			innermostFirst = append(innermostFirst, map[string]any{
				"module":   module,
				"function": function,
				"filename": Scrub(f.File),
				"lineno":   f.Line,
				"in_app":   module == "main" || strings.HasPrefix(module, "github.com/Evermind-sh/"),
			})
		}
		if !more {
			break
		}
	}
	out := make([]map[string]any, 0, len(innermostFirst))
	for i := len(innermostFirst) - 1; i >= 0; i-- {
		out = append(out, innermostFirst[i])
	}
	return out
}

// splitFunction splits `github.com/x/y.(*T).m` into its package path and the function within it.
func splitFunction(name string) (string, string) {
	slash := strings.LastIndex(name, "/")
	dot := strings.Index(name[slash+1:], ".")
	if dot < 0 {
		return "", name
	}
	return name[:slash+1+dot], name[slash+1+dot+1:]
}

// randomHex is n bytes from `random` as lowercase hex: 16 for an event or trace id, 8 for a span id.
func randomHex(random func([]byte), n int) string {
	b := make([]byte, n)
	random(b)
	return hex.EncodeToString(b)
}

func randomBytes(b []byte) { _, _ = rand.Read(b) }
