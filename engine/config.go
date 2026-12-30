// Package engine is the generic device update pipeline: read a release feed, download and verify each step, unpack it
// into its own versioned directory, then move a `current` symlink once the whole path has been verified. A failed or
// unverified download never touches the installed release, and a rollback is one symlink change.
//
// The layout under Config.Root is fixed, because a boot stub and a supervisor read it without the engine:
//
//	current -> v<version>       the running release
//	v<version>/                 one directory per installed release; each holds a VERSION file
//	staging/                    a partial unpack, never live
//	updates/status.json         State, written atomically
//	updates/lock                flock(2) held by download and apply
//	updates/request             the "update now" marker
//	updates/trial               "<new> <previous>" while a new release is on trial
//	updates/trial-boots         the starts counted during that trial
//	updates/rejected            releases rolled back from, one per line
//	updates/download-<id>.*     a download in progress, kept for resume
//
// Product-specific behaviour (what a runnable release must contain, a data schema that forbids a rollback, a second tier
// of content, telemetry) plugs in through Hooks, Tier and Events. Nothing here reads the environment.
package engine

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Config is everything one run needs. Products build it; the config-file CLI builds it from JSON (cmd/device-update).
type Config struct {
	// Name prefixes log lines, e.g. "app-update". Defaults to "device-update".
	Name string
	// Root is the install folder holding current, v<version>/, staging/ and updates/.
	Root string
	// BaseURL is where the feed lives: an http(s) URL or a file:// directory. Downloads named relatively resolve under
	// BaseURL/v1/.
	BaseURL string
	// Static reads BaseURL/v1/updates.json, one answer listing every release, instead of asking a backend
	// BaseURL/v1/updates?platform=…&version=…. A file:// base is always read statically.
	Static bool
	// Product, when set, must match the feed's `product` field if the feed carries one.
	Product string
	// Platform and Channel are sent to a backend feed and recorded by publish.
	Platform string
	Channel  string
	// TrustList is the path of the trusted public keys (package trustlist).
	TrustList string
	// AllowUnsigned lets a test harness install with no trust list. The install is recorded as unsigned.
	AllowUnsigned bool
	// Keep is how many releases stay on disk after an apply, current and its rollback target included. Minimum 2.
	Keep int
	// MaxUnpackBytes and MaxUnpackEntries bound one archive's extraction. Zero means the defaults (8 GiB, 200000).
	MaxUnpackBytes   int64
	MaxUnpackEntries int

	Hooks  Hooks
	Tier   Tier
	Events Events
	// Logf receives log lines. Defaults to stdout for info and stderr otherwise.
	Logf func(level, format string, args ...any)
	// Reason turns an error into the sentence the status shows a person. Defaults to DefaultReason.
	Reason func(err error) string
}

// Hooks are local product code, never commands taken from a feed. Every field is optional.
type Hooks struct {
	// FeedQuery adds product parameters to a backend feed query (an edition, say).
	FeedQuery func(q url.Values)
	// CheckRelease refuses an unpacked release that could not run. It sees a release already on disk before reuse and a
	// staged one before it is moved into place.
	CheckRelease func(dir string) error
	// Preflight refuses an operation that must not run now (a game in progress). op is "download", "apply" or
	// "rollback". A refusal is ErrRefused.
	Preflight func(op string) error
	// Stop runs before `current` moves, with the verified release in place.
	Stop func(version, previous string) error
	// Health runs with the new release current and must prove it works. A failure moves `current` back.
	Health func(version, previous string) error
	// Start runs after `current` moved back to a release (a failed Health, a failed Stop or a rollback), to start it.
	// Its error is logged.
	Start func(version, previous string) error
	// Committed runs once the new release is accepted. Its error is reported, the switch stays.
	Committed func(version, previous string) error
	// BeforeRollback refuses a rollback the product's data has outgrown. Bypassed by RollbackOptions.Force.
	BeforeRollback func(version string) error
	// AfterRollback runs once `current` points at the older release. Its error is logged, the rollback stands.
	AfterRollback func(version string) error
}

// Events receive what a telemetry sink wants. Optional.
type Events interface {
	Phase(phase string)
	Failure(op string, err error)
}

func (c Config) name() string {
	if c.Name != "" {
		return c.Name
	}
	return "device-update"
}

func (c Config) keep() int {
	if c.Keep < 2 {
		return 2
	}
	return c.Keep
}

func (c Config) logf(level, format string, args ...any) {
	if c.Logf != nil {
		c.Logf(level, format, args...)
		return
	}
	out := os.Stderr
	if level == "info" {
		out = os.Stdout
	}
	fmt.Fprintf(out, c.name()+": "+format+"\n", args...)
}

func (c Config) phaseEvent(phase string) {
	if c.Events != nil {
		c.Events.Phase(phase)
	}
}

func (c Config) failure(op string, err error) {
	if c.Events != nil && err != nil {
		c.Events.Failure(op, err)
	}
}

func (c Config) reason(err error) string {
	if c.Reason != nil {
		return c.Reason(err)
	}
	return DefaultReason(err)
}

// CurrentDir is the `current` link.
func (c Config) CurrentDir() string { return filepath.Join(c.Root, "current") }

// VersionDir is where a release installs: v<version>/ beside `current`.
func (c Config) VersionDir(version string) string { return filepath.Join(c.Root, "v"+version) }

// StagingDir holds a partial unpack.
func (c Config) StagingDir() string { return filepath.Join(c.Root, "staging") }

// UpdatesDir holds the state the boot stub, the supervisor and the updater share.
func (c Config) UpdatesDir() string { return filepath.Join(c.Root, "updates") }

func (c Config) statusPath() string     { return filepath.Join(c.UpdatesDir(), "status.json") }
func (c Config) requestPath() string    { return filepath.Join(c.UpdatesDir(), "request") }
func (c Config) lockPath() string       { return filepath.Join(c.UpdatesDir(), "lock") }
func (c Config) trialPath() string      { return filepath.Join(c.UpdatesDir(), "trial") }
func (c Config) trialBootsPath() string { return filepath.Join(c.UpdatesDir(), "trial-boots") }
func (c Config) rejectedPath() string   { return filepath.Join(c.UpdatesDir(), "rejected") }

func (c Config) static() bool { return c.Static || isFileURL(c.BaseURL) }

func (c Config) base() string { return strings.TrimRight(c.BaseURL, "/") }

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
