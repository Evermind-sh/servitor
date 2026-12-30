package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// FileConfig is the JSON a non-Go product ships beside the device-update binary. Unknown fields are refused.
//
//	{
//	  "product": "table-focus", "platform": "pi5", "channel": "stable",
//	  "root": "/opt/app",
//	  "feed": "https://updates.example.com/table-focus",   // or file:///mnt/usb/feed
//	  "feed_mode": "static",                               // "static" (default) or "query"
//	  "public_key": "/opt/app/update.pub",
//	  "keep": 2, "trial_boots": 3, "hook_timeout_s": 120,
//	  "hooks": {
//	    "preflight": ["/opt/app/bin/idle"],
//	    "stop": ["/bin/systemctl", "stop", "projector.service"],
//	    "start": ["/bin/systemctl", "start", "projector.service"],
//	    "health": ["/opt/app/bin/healthy"],
//	    "committed": ["/opt/app/bin/committed"]
//	  }
//	}
//
// Hooks are argv arrays with an absolute program path, run without a shell and with a fixed environment: PATH, ROOT,
// VERSION (the release being moved to), PREVIOUS (the one being left), TARGET (VERSION's directory), OPERATION
// (preflight only: download, apply or rollback) and DEVICE_UPDATE_HOOK (the hook's name). Nothing from a feed reaches argv; versions reach the environment only after the
// version grammar accepted them.
type FileConfig struct {
	Product       string    `json:"product"`
	Platform      string    `json:"platform"`
	Channel       string    `json:"channel"`
	Root          string    `json:"root"`
	Feed          string    `json:"feed"`
	FeedMode      string    `json:"feed_mode,omitempty"`
	PublicKey     string    `json:"public_key"`
	AllowUnsigned bool      `json:"allow_unsigned,omitempty"`
	Keep          int       `json:"keep,omitempty"`
	TrialBoots    int       `json:"trial_boots,omitempty"`
	HookTimeoutS  int       `json:"hook_timeout_s,omitempty"`
	MaxUnpackMB   int64     `json:"max_unpack_mb,omitempty"`
	Hooks         FileHooks `json:"hooks"`
	// Reports turns on crash, error and telemetry reports (package report); off when absent.
	Reports *FileReports `json:"reports,omitempty"`
}

// FileReports is the optional reports block:
//
//	"reports": {
//	  "dir": "/var/lib/app/reports",          // the queue folder (absolute)
//	  "dsn_file": "/opt/app/report.dsn",      // or "dsn": "https://<key>@<host>/<project>"
//	  "app": "updater", "environment": "production", "device_model": "Raspberry Pi 5",
//	  "apps": ["projector"],                       // names `report-exit` may report by
//	  "send": true,                                // post the queue after each command (default true)
//	  "endpoint": "https://relay.example.com/envelope"   // optional relay instead of the DSN's endpoint
//	}
//
// The environment `DEVICE_UPDATE_REPORTS=off` (or `CI` set) turns reports off for a run; set to an absolute folder it
// queues there instead of dir.
type FileReports struct {
	Enabled     *bool    `json:"enabled,omitempty"`
	Dir         string   `json:"dir"`
	DSN         string   `json:"dsn,omitempty"`
	DSNFile     string   `json:"dsn_file,omitempty"`
	App         string   `json:"app,omitempty"`
	Environment string   `json:"environment,omitempty"`
	DeviceModel string   `json:"device_model,omitempty"`
	Apps        []string `json:"apps,omitempty"`
	Send        *bool    `json:"send,omitempty"`
	Endpoint    string   `json:"endpoint,omitempty"`
}

// On is whether the block turns reports on.
func (r *FileReports) On() bool { return r != nil && (r.Enabled == nil || *r.Enabled) }

// Sends is whether each command posts the queue when it ends.
func (r *FileReports) Sends() bool { return r.Send == nil || *r.Send }

// ReadDSN is the block's DSN, inline or from dsn_file.
func (r *FileReports) ReadDSN() (string, error) {
	if r.DSN != "" {
		return r.DSN, nil
	}
	raw, err := os.ReadFile(r.DSNFile)
	if err != nil {
		return "", fmt.Errorf("reports: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// FileHooks are the command hooks. Every one is optional.
type FileHooks struct {
	Preflight []string `json:"preflight,omitempty"`
	Stop      []string `json:"stop,omitempty"`
	Start     []string `json:"start,omitempty"`
	Health    []string `json:"health,omitempty"`
	Committed []string `json:"committed,omitempty"`
}

// HookPath is the PATH hooks run with.
const HookPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// LoadFileConfig reads and validates a FileConfig and builds the Config it describes.
func LoadFileConfig(path string) (Config, FileConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, FileConfig{}, err
	}
	var fc FileConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fc); err != nil {
		return Config{}, FileConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := fc.validate(); err != nil {
		return Config{}, FileConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return fc.Config(), fc, nil
}

func (fc FileConfig) validate() error {
	switch {
	case !filepath.IsAbs(fc.Root):
		return fmt.Errorf("root must be an absolute path")
	case fc.Feed == "":
		return fmt.Errorf("feed is required")
	case !strings.HasPrefix(fc.Feed, "https://") && !strings.HasPrefix(fc.Feed, "http://") && !strings.HasPrefix(fc.Feed, "file:///"):
		return fmt.Errorf("feed must be an http(s) URL or a file:/// directory")
	case fc.PublicKey == "" && !fc.AllowUnsigned:
		return fmt.Errorf("public_key is required")
	case fc.FeedMode != "" && fc.FeedMode != "static" && fc.FeedMode != "query":
		return fmt.Errorf("feed_mode must be static or query")
	case fc.Keep < 0 || fc.TrialBoots < 0 || fc.HookTimeoutS < 0 || fc.MaxUnpackMB < 0:
		return fmt.Errorf("numbers must not be negative")
	}
	if r := fc.Reports; r != nil {
		switch {
		case !filepath.IsAbs(r.Dir):
			return fmt.Errorf("reports.dir must be an absolute path")
		case (r.DSN == "") == (r.DSNFile == ""):
			return fmt.Errorf("reports needs exactly one of dsn and dsn_file")
		case r.DSNFile != "" && !filepath.IsAbs(r.DSNFile):
			return fmt.Errorf("reports.dsn_file must be an absolute path")
		case r.Endpoint != "" && !strings.HasPrefix(r.Endpoint, "https://") && !strings.HasPrefix(r.Endpoint, "http://"):
			return fmt.Errorf("reports.endpoint must be an http(s) URL")
		}
	}
	for name, argv := range map[string][]string{"preflight": fc.Hooks.Preflight, "stop": fc.Hooks.Stop, "start": fc.Hooks.Start, "health": fc.Hooks.Health, "committed": fc.Hooks.Committed} {
		if argv != nil && (len(argv) == 0 || !filepath.IsAbs(argv[0])) {
			return fmt.Errorf("hooks.%s must be an argv array starting with an absolute program path", name)
		}
	}
	return nil
}

// Config builds the engine Config, with the command hooks wired in.
func (fc FileConfig) Config() Config {
	c := Config{
		Root: fc.Root, BaseURL: fc.Feed, Static: fc.FeedMode != "query",
		Product: fc.Product, Platform: fc.Platform, Channel: fc.Channel,
		TrustList: fc.PublicKey, AllowUnsigned: fc.AllowUnsigned, Keep: fc.Keep,
		MaxUnpackBytes: fc.MaxUnpackMB << 20,
	}
	timeout := time.Duration(fc.HookTimeoutS) * time.Second
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	run := func(name string, argv []string) func(version, previous string) error {
		if argv == nil {
			return nil
		}
		return func(version, previous string) error {
			return RunHook(name, argv, timeout, HookEnv{Root: fc.Root, Version: version, Previous: previous}, os.Stderr)
		}
	}
	stop, start, health, committed := run("stop", fc.Hooks.Stop), run("start", fc.Hooks.Start), run("health", fc.Hooks.Health), run("committed", fc.Hooks.Committed)
	c.Hooks.Stop, c.Hooks.Start, c.Hooks.Committed = stop, start, committed
	if fc.Hooks.Preflight != nil {
		c.Hooks.Preflight = func(op string) error {
			return RunHook("preflight", fc.Hooks.Preflight, timeout, HookEnv{Root: fc.Root, Operation: op}, os.Stderr)
		}
	}
	// With a health command the candidate is started, then probed: both must pass for the switch to stand.
	if health != nil {
		c.Hooks.Health = func(version, previous string) error {
			if start != nil {
				if err := start(version, previous); err != nil {
					return err
				}
			}
			return health(version, previous)
		}
	} else if start != nil {
		c.Hooks.Health = start
	}
	return c
}

// HookEnv is what a command hook is told.
type HookEnv struct {
	Root, Version, Previous, Operation string
}

// RunHook runs one command hook with the fixed environment, its output going to log.
func RunHook(name string, argv []string, timeout time.Duration, env HookEnv, log io.Writer) error {
	root, version, previous := env.Root, env.Version, env.Previous
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	target := ""
	if version != "" {
		target = filepath.Join(root, "v"+version)
	}
	cmd.Env = []string{
		"PATH=" + HookPath,
		"ROOT=" + root,
		"VERSION=" + version,
		"PREVIOUS=" + previous,
		"TARGET=" + target,
		"OPERATION=" + env.Operation,
		"DEVICE_UPDATE_HOOK=" + name,
	}
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("hook %s timed out after %s", name, timeout)
		}
		return fmt.Errorf("hook %s: %w", name, err)
	}
	return nil
}
