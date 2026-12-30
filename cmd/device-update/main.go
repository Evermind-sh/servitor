// Command device-update is the servitor updater for products that are not written in Go.
//
// Config-file mode runs the whole pipeline (package engine) for one install root:
//
//	device-update --config FILE check|download|apply|status|request|version
//	device-update --config FILE rollback [VERSION]
//	device-update --config FILE trial-boot|trial-ok
//	device-update --config FILE report-exit APP STATUS   (a supervisor's: an app exited with STATUS)
//	device-update --config FILE report status|flush      (the report queue; flush posts it)
//
// Release-side tools:
//
//	device-update publish --key KEY --archive FILE --version V --product P --platform X --channel C --out DIR
//	device-update keygen SECRET PUBLIC | keygen --public SECRET PUBLIC | keygen --id PUBLIC | keygen --id-secret SECRET
//	device-update sign --file SECRET FILE SIGNATURE_OUT
//	device-update verify --file TRUST_LIST FILE SIGNATURE | verify --manifest TRUST_LIST MANIFEST
//	device-update --version
//
// The v0.1 primitives stay for adapters that run their own pipeline. The caller owns the lock and crash journal:
//
//	device-update verify KEY.pem BASE64_SIGNATURE   (signed bytes on stdin)
//	device-update digest FILE SHA256
//	device-update activate LINK TARGET              (health handshake on stdin/stdout)
//
// Exit status: 0 done, 1 failed, 2 usage, 69 busy or refused by preflight (nothing ran), 75 nothing to do.
package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	updater "github.com/Evermind-sh/servitor"
	"github.com/Evermind-sh/servitor/engine"
	"github.com/Evermind-sh/servitor/report"
	"github.com/Evermind-sh/servitor/trustlist"
)

// version is set at build time with -ldflags "-X main.version=v0.2.0".
var version = "dev"

func main() {
	os.Exit(cli(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// errUsage marks a command line that could not be understood.
var errUsage = errors.New("usage")

func cli(args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errOut, usage)
		return engine.ExitUsage
	}
	var err error
	switch {
	case args[0] == "--version" || args[0] == "-version":
		fmt.Fprintln(out, version)
		return 0
	case args[0] == "--config":
		if len(args) < 3 {
			fmt.Fprintln(errOut, usage)
			return engine.ExitUsage
		}
		return configMode(args[1], args[2:], out, errOut)
	case args[0] == "publish":
		err = publish(args[1:], out)
	case args[0] == "keygen":
		err = keygen(args[1:], out)
	case args[0] == "sign":
		err = sign(args[1:])
	case args[0] == "verify" && len(args) > 1 && strings.HasPrefix(args[1], "--"):
		err = verifyRelease(args[1:], out)
	default:
		err = run(args, in, out)
	}
	if errors.Is(err, errUsage) {
		fmt.Fprintln(errOut, usage)
		return engine.ExitUsage
	}
	if err != nil {
		fmt.Fprintln(errOut, "device-update:", err)
		return engine.ExitFailed
	}
	return 0
}

const usage = `usage: device-update --config FILE check|download|apply|status|request|version|rollback [VERSION]|trial-boot|trial-ok
       device-update --config FILE report-exit APP STATUS | report status|flush
       device-update publish --key KEY --archive FILE --version V --product P --platform X --channel C --out DIR
       device-update keygen SECRET PUBLIC | keygen --public SECRET PUBLIC | keygen --id PUBLIC | keygen --id-secret SECRET
       device-update sign --file SECRET FILE SIGNATURE_OUT
       device-update verify --file TRUST_LIST FILE SIGNATURE | verify --manifest TRUST_LIST MANIFEST
       device-update verify KEY SIGNATURE | digest FILE SHA256 | activate LINK TARGET
       device-update --version`

// configMode runs one pipeline command for the install a FileConfig describes. With a reports block, its failures,
// panics, rollbacks and (sampled) timings are queued as reports and, unless turned off, sent when it ends.
func configMode(path string, args []string, out, errOut io.Writer) int {
	c, fc, err := engine.LoadFileConfig(path)
	if err != nil {
		fmt.Fprintln(errOut, "device-update:", err)
		return engine.ExitUsage
	}
	command := args[0]
	r := newReporter(fc, command, engine.New(c).Installed(), errOut)
	c.Logf = func(level, format string, a ...any) {
		w := errOut
		if level == "info" {
			w = out
		}
		fmt.Fprintf(w, "device-update: "+format+"\n", a...)
		r.KeepLog(level, fmt.Sprintf(format, a...))
	}
	c.Events = r.Events()
	defer r.Recover(command)
	traced := map[string]bool{"check": true, "download": true, "apply": true, "rollback": true}[command]
	if traced {
		r.StartCommand(command)
	}
	u := engine.New(c)
	switch {
	case len(args) == 1 && command == "check":
		err = u.Check()
	case len(args) == 1 && command == "download":
		err = u.Download()
	case len(args) == 1 && command == "apply":
		err = u.Apply()
	case len(args) == 1 && command == "request":
		err = u.Request()
	case len(args) == 1 && command == "version":
		fmt.Fprintln(out, u.Installed())
	case len(args) == 1 && command == "status":
		err = printJSON(out, u.Status())
	case (len(args) == 1 || len(args) == 2) && command == "rollback":
		var from, to string
		from, to, err = rollback(u, args[1:])
		if err == nil {
			r.Note("rollback", "warning", "Rollback", fmt.Sprintf("rolled back from v%s to v%s", from, to), 0)
		}
	case len(args) == 1 && command == "trial-boot":
		// Never fails the boot: the outcome is printed for the stub's log.
		t := u.TrialBoot(fc.TrialBoots)
		fmt.Fprintf(out, "%s %s %s %d\n", t.Outcome, t.New, t.Previous, t.Boots)
		switch t.Outcome {
		case "rolled-back":
			r.Rollback(t.New, t.Previous)
		case "stuck":
			r.Note("trial-boot", "fatal", "RollbackStuck", fmt.Sprintf("v%s did not start and the rollback to v%s did not take", t.New, t.Previous), 0)
		}
		r.FinishCommand(nil)
		return 0
	case len(args) == 1 && command == "trial-ok":
		u.TrialOK()
	case len(args) == 3 && command == "report-exit":
		// Never fails: a supervisor must not be held up by it.
		var apps []string
		if fc.Reports != nil {
			apps = fc.Reports.Apps
		}
		r.Exit(args[1], args[2], apps...)
		r.FinishCommand(nil)
		sendReports(r, fc)
		return 0
	case len(args) == 2 && command == "report" && args[1] == "status":
		if r == nil {
			fmt.Fprintln(out, "{}")
			return 0
		}
		err = printJSON(out, report.Status(r.Dir(), time.Now()))
	case len(args) == 2 && command == "report" && args[1] == "flush":
		if r == nil {
			return 0
		}
		res := report.Send(r.Dir(), report.SendOptions{Endpoint: fc.Reports.Endpoint})
		err = printJSON(out, res)
		if err == nil && res.Offline {
			err = errors.New("report: offline; the queue is kept for the next pass")
		}
	default:
		fmt.Fprintln(errOut, usage)
		return engine.ExitUsage
	}
	if err != nil {
		if errors.Is(err, engine.ErrNoUpdate) {
			fmt.Fprintln(out, "device-update: no update is available")
		} else {
			fmt.Fprintln(errOut, "device-update:", err)
		}
		r.KeepLog(map[bool]string{true: "info", false: "error"}[report.Expected(err)], err.Error())
	} else if traced {
		r.KeepLog("info", command+": done")
	}
	r.Report(command, err, 0)
	r.FinishCommand(err)
	if traced {
		sendReports(r, fc)
	}
	return engine.ExitCode(err)
}

// newReporter is the run's reporter from the config's reports block, or nil when it has none, it is off, or the run's
// environment turns reports off (DEVICE_UPDATE_REPORTS=off, or CI).
func newReporter(fc engine.FileConfig, command, installed string, errOut io.Writer) *report.Reporter {
	if !fc.Reports.On() {
		return nil
	}
	dir, _ := report.Switch(os.Getenv, "DEVICE_UPDATE_REPORTS", fc.Reports.Dir, "")
	if dir == "" {
		return nil
	}
	if installed == "" {
		installed = "dev"
	}
	dsn, err := fc.Reports.ReadDSN()
	if err != nil || report.EnvelopeURL(dsn) == "" {
		fmt.Fprintln(errOut, "device-update: reports are off: the DSN is missing or malformed")
		return nil
	}
	app := fc.Reports.App
	if app == "" {
		app = "updater"
	}
	release := app + "@" + installed
	if command == "report-exit" {
		// what a supervisor reports: tagged `supervisor`, under the updater's release
		app = "supervisor"
	}
	return report.New(report.Config{
		Dir: dir, DSN: dsn, App: app, Release: release,
		Environment: report.Environment(fc.Channel, fc.Reports.Environment),
		SDKName:     "device-update", SDKVersion: strings.TrimPrefix(version, "v"),
		DeviceModel: fc.Reports.DeviceModel, Stderr: errOut,
	})
}

// sendReports makes one short pass over the queue, when the config asks for it. Offline it leaves everything queued.
func sendReports(r *report.Reporter, fc engine.FileConfig) {
	if r == nil || !fc.Reports.Sends() {
		return
	}
	// A pass sends a batch; keep going while the batch was full and the network answers, so one run drains what it
	// queued. The pass limit bounds a run that keeps queueing faster than it sends.
	for pass := 0; pass < sendPasses; pass++ {
		if res := report.Send(r.Dir(), report.SendOptions{Batch: 5, Endpoint: fc.Reports.Endpoint}); !res.More || res.Offline {
			return
		}
	}
}

// sendPasses caps the batches one command sends before it exits.
const sendPasses = 4

func printJSON(out io.Writer, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(out, string(raw))
	return nil
}

// rollback moves back to VERSION, or to the release the current one replaced, and rejects the one it leaves. It
// returns the release it left and the one it moved to.
func rollback(u *engine.Updater, args []string) (string, string, error) {
	release, err := u.Lock()
	if err != nil {
		return "", "", err
	}
	defer release()
	target := ""
	if len(args) == 1 {
		target = args[0]
	} else {
		target = u.RollbackTarget(u.PreviousRelease())
	}
	if target == "" {
		return "", "", errors.New("rollback: no earlier release is installed")
	}
	from := u.Installed()
	if err := u.Rollback(target, engine.RollbackOptions{Reject: true}); err != nil {
		return "", "", err
	}
	u.TrialOK()
	return from, target, nil
}

func publish(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o engine.PublishOptions
	fs.StringVar(&o.Key, "key", "", "")
	fs.StringVar(&o.Archive, "archive", "", "")
	fs.StringVar(&o.Version, "version", "", "")
	fs.StringVar(&o.Product, "product", "", "")
	fs.StringVar(&o.Platform, "platform", "", "")
	fs.StringVar(&o.Channel, "channel", "", "")
	fs.StringVar(&o.Out, "out", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || o.Key == "" || o.Archive == "" || o.Version == "" || o.Out == "" {
		return errUsage
	}
	step, err := engine.Publish(o)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "published %s %s %s\n", step.Version, step.Download, step.SHA256)
	return nil
}

func keygen(args []string, out io.Writer) error {
	switch {
	case len(args) == 2 && !strings.HasPrefix(args[0], "--"):
		pub, err := engine.Keygen(args[0], args[1])
		if err != nil {
			return err
		}
		fmt.Fprintln(out, trustlist.ID(pub))
		return nil
	case len(args) == 3 && args[0] == "--public":
		key, err := engine.ReadSecret(args[1])
		if err != nil {
			return err
		}
		return os.WriteFile(args[2], []byte(engine.PublicLine(key.Public().(ed25519.PublicKey))+"\n"), 0o644)
	case len(args) == 2 && args[0] == "--id-secret":
		key, err := engine.ReadSecret(args[1])
		if err != nil {
			return err
		}
		fmt.Fprintln(out, trustlist.ID(key.Public().(ed25519.PublicKey)))
		return nil
	case len(args) == 2 && args[0] == "--id":
		keys, err := readTrustList(args[1])
		if err != nil {
			return err
		}
		for _, k := range keys {
			fmt.Fprintln(out, k.ID)
		}
		return nil
	}
	return errUsage
}

func sign(args []string) error {
	if len(args) != 4 || args[0] != "--file" {
		return errUsage
	}
	key, err := engine.ReadSecret(args[1])
	if err != nil {
		return err
	}
	body, err := os.ReadFile(args[2])
	if err != nil {
		return err
	}
	return os.WriteFile(args[3], []byte(engine.SignBytes(key, body)+"\n"), 0o644)
}

func readTrustList(path string) ([]engine.TrustedKey, error) {
	keys, err := engine.LoadTrustList(path)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s has no keys", path)
	}
	return keys, nil
}

// verifyRelease is the release-side check: what a device would accept, with the device's own code.
func verifyRelease(args []string, out io.Writer) error {
	switch {
	case len(args) == 4 && args[0] == "--file":
		keys, err := readTrustList(args[1])
		if err != nil {
			return err
		}
		body, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(args[3])
		if err != nil {
			return err
		}
		sig, err := engine.DecodeSignature(string(raw))
		if err != nil {
			return err
		}
		i, ok := updater.Signer(keys, body, sig)
		if !ok {
			return fmt.Errorf("no key in the trust list signed %s", args[2])
		}
		fmt.Fprintln(out, keys[i].ID)
		return nil
	case len(args) == 3 && args[0] == "--manifest":
		keys, err := readTrustList(args[1])
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		m, err := engine.ManifestFrom(string(raw))
		if err != nil {
			return err
		}
		id, err := engine.VerifySignature(keys, m, m.SHA256)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, id)
		return nil
	}
	return errUsage
}

// run is the v0.1 primitive interface, unchanged.
func run(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 3 {
		return errors.New("want verify KEY SIGNATURE, digest FILE SHA256 or activate LINK TARGET")
	}
	switch args[0] {
	case "verify":
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			return errors.New("invalid public key")
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return err
		}
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return errors.New("expected Ed25519")
		}
		sig, err := base64.StdEncoding.DecodeString(args[2])
		if err != nil {
			return err
		}
		message, err := io.ReadAll(io.LimitReader(in, 65537))
		if err != nil {
			return err
		}
		if len(message) > 65536 {
			return errors.New("manifest too large")
		}
		if _, ok := updater.Signer([]updater.TrustedKey{{Key: pub}}, message, sig); !ok {
			return errors.New("untrusted manifest")
		}
		return nil
	case "digest":
		got, err := updater.Digest(args[1])
		if err != nil {
			return err
		}
		if got != args[2] {
			return errors.New("digest mismatch")
		}
		return nil
	case "activate":
		return updater.Activate(args[1], args[2], updater.Hooks{Health: func() error {
			if _, err := fmt.Fprintln(out, "health"); err != nil {
				return err
			}
			line, err := bufio.NewReaderSize(in, 32).ReadSlice('\n')
			if err != nil || string(line) != "ok\n" {
				return errors.New("health check rejected")
			}
			return nil
		}})
	default:
		return errors.New("unknown operation")
	}
}
