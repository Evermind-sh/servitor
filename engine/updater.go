package engine

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"

	updater "github.com/Evermind-sh/servitor"
)

// Updater runs the pipeline for one Config.
type Updater struct{ c Config }

// New returns an Updater for c.
func New(c Config) *Updater { return &Updater{c: c} }

// Config is the configuration the Updater runs with.
func (u *Updater) Config() Config { return u.c }

// Tier is an optional second kind of content updated beside releases (an asset bundle, say), with its own feed and
// directories. The engine calls it at fixed points and keeps the State's Assets fields for it. Products build tier
// installs from TreeInstall, Download and VerifyTree.
type Tier interface {
	// Plan returns the work a run that leaves the device on release `final` should do, and may set the State's tier
	// fields for a check.
	Plan(u *Updater, s *State, final string, patient bool) (TierPlan, error)
	// Install does the planned work before any release step installs. It returns whether it verified a signature.
	Install(u *Updater, s *State, plan TierPlan, keys []TrustedKey) (signed bool, err error)
	// Committed runs after a new release is accepted, inside the activation (content waiting for that release).
	Committed(u *Updater, s *State) error
	// Prune removes what neither the current release nor rollbackTarget needs.
	Prune(u *Updater, rollbackTarget string) []string
	// AfterRollback brings the tier back with an older release. Its error is logged; the rollback stands.
	AfterRollback(u *Updater, version string) error
	// Refresh fills the State's tier fields from disk.
	Refresh(u *Updater, s *State)
}

// TierPlan is a Tier's planned work.
type TierPlan interface{ Empty() bool }

func emptyPlan(p TierPlan) bool { return p == nil || p.Empty() }

// Lock takes updates/lock for this process, or returns ErrBusy. The kernel releases it if the process dies.
func (u *Updater) Lock() (func(), error) { return updater.Lock(u.c.lockPath()) }

// LockHeld reports whether another updater holds the lock now, without taking it.
func (u *Updater) LockHeld() bool {
	f, err := os.Open(u.c.lockPath())
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func (u *Updater) preflight(op string) error {
	if u.c.Hooks.Preflight == nil {
		return nil
	}
	if err := u.c.Hooks.Preflight(op); err != nil {
		return fmt.Errorf("%s: %w: %w", op, ErrRefused, err)
	}
	return nil
}

// Check reads the feed and records what is available. It never installs, and a failure is recorded in the status
// rather than returned, so a device that cannot reach the server still starts. It stands down while the lock is held.
func (u *Updater) Check() error {
	if u.LockHeld() {
		return nil
	}
	s := u.ReadState()
	s.Installed = u.Installed()
	u.refreshTier(&s)
	u.installedSignatureOf(&s, false)
	s.CheckedAt, s.CheckedUnix = now(), nowUnix()
	u.SetPhase(&s, PhaseChecking)
	s.Reason, s.Error = "", ""
	if err := u.WriteState(s); err != nil {
		return err
	}
	feed, err := u.FetchFeed(s.Installed, false)
	if err != nil {
		u.c.failure("check", err)
		u.Fail(&s, err)
		s.Update, s.Available = false, ""
		return u.WriteState(s)
	}
	plan, err := u.planTier(&s, feed, false)
	if err != nil {
		u.Fail(&s, err)
		s.Update, s.Available = false, ""
		return u.WriteState(s)
	}
	if len(feed.Steps) == 0 && emptyPlan(plan) {
		s.Available, s.Update = s.Installed, false
		u.SetPhase(&s, PhaseUpToDate)
		return u.WriteState(s)
	}
	s.Available = s.Installed
	if final := feed.Final(); final != "" {
		s.Available = final
	}
	s.Update = (s.Available != "" && s.Available != s.Installed) || !emptyPlan(plan)
	s.Signed = false
	if len(feed.Steps) > 0 {
		if m, err := ManifestFrom(feed.Steps[len(feed.Steps)-1].Manifest); err == nil && m.Signature != "" {
			s.Signed = true
		}
	}
	u.SetPhase(&s, PhaseAvailable)
	return u.WriteState(s)
}

// Download fetches, verifies and unpacks every step without moving `current`, leaving the status `ready`. It returns
// ErrNoUpdate when there is nothing to do.
func (u *Updater) Download() error {
	release, err := u.Lock()
	if err != nil {
		return err
	}
	defer release()
	if err := u.preflight("download"); err != nil {
		return err
	}
	u.clearStale()
	s := u.ReadState()
	s.Installed = u.Installed()
	s.Reason, s.Error = "", ""
	feed, err := u.feedFor(&s)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	plan, err := u.planTier(&s, feed, true)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	if len(feed.Steps) == 0 && emptyPlan(plan) {
		u.SetPhase(&s, PhaseUpToDate)
		s.Update, s.Available, s.Ready = false, s.Installed, ""
		if err := u.WriteState(s); err != nil {
			return err
		}
		return ErrNoUpdate
	}
	keys, err := LoadTrustList(u.c.TrustList)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	s.Applying = true
	u.SetPhase(&s, PhaseDownloading)
	s.Progress = Progress{Total: feedTotal(feed.Steps)}
	if err := u.WriteState(s); err != nil {
		return err
	}
	final, signed, err := u.downloadSteps(feed.Steps, plan, keys, &s)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	s.Available, s.Update, s.Applying, s.Pending = final, false, false, false
	s.Progress = Progress{}
	s.Ready = ""
	if len(feed.Steps) > 0 {
		s.Ready = final
	}
	s.Signed, s.Verified = signed, signed
	u.SetPhase(&s, PhaseReady)
	return u.WriteState(s)
}

// Apply installs every step the feed offers, then moves `current` once at the end, so an interrupted chain leaves the
// old release current. When Download already staged the final release and it verifies, only the switch remains. It
// returns ErrNoUpdate when no release moved.
func (u *Updater) Apply() error {
	release, err := u.Lock()
	if err != nil {
		return err
	}
	defer release()
	if err := u.preflight("apply"); err != nil {
		return err
	}
	u.clearStale()
	s := u.ReadState()
	s.Installed = u.Installed()
	s.Reason, s.Error = "", ""
	if s.Installed == "" {
		return fmt.Errorf("apply: nothing is installed at %s", u.c.CurrentDir())
	}
	keys, err := LoadTrustList(u.c.TrustList)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	feed, err := u.feedFor(&s)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	s.Error = ""
	if feed.Final() == s.Ready && s.Ready != "" && u.readyVerifies(s.Ready, keys) {
		return u.applyReady(&s)
	}
	plan, err := u.planTier(&s, feed, true)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	if len(feed.Steps) == 0 && emptyPlan(plan) {
		u.SetPhase(&s, PhaseUpToDate)
		s.Update, s.Available, s.Pending = false, s.Installed, false
		u.refreshTier(&s)
		if u.c.Tier != nil {
			s.AssetsAvailable = s.AssetsInstalled
		}
		if err := u.WriteState(s); err != nil {
			return err
		}
		return ErrNoUpdate
	}
	s.Applying = true
	u.SetPhase(&s, PhaseDownloading)
	s.Progress = Progress{Total: feedTotal(feed.Steps)}
	if err := u.WriteState(s); err != nil {
		return err
	}
	final, signed, err := u.downloadSteps(feed.Steps, plan, keys, &s)
	if err != nil {
		return u.failUpdate(&s, err)
	}
	u.SetPhase(&s, PhaseInstalling)
	if err := u.WriteState(s); err != nil {
		return err
	}
	tierOnly := len(feed.Steps) == 0
	if !tierOnly {
		if err := u.installRelease(final, s.Installed, &s); err != nil {
			return u.failUpdate(&s, err)
		}
	}
	fallback := u.PreviousRelease()
	if !tierOnly {
		u.logPruned(u.PruneReleases(final, s.Installed))
		fallback = s.Installed
	}
	if u.c.Tier != nil {
		u.logPruned(u.c.Tier.Prune(u, u.RollbackTarget(fallback)))
	}
	s.Applying, s.Pending, s.Ready = false, false, ""
	s.Progress = Progress{}
	if tierOnly {
		u.SetPhase(&s, PhaseUpToDate)
		u.refreshTier(&s)
		s.AssetsAvailable = s.AssetsInstalled
		s.Available, s.Update = s.Installed, false
		s.Signed, s.Verified = signed, signed
		if err := u.WriteState(s); err != nil {
			return err
		}
		return ErrNoUpdate
	}
	s.Installed, s.Available, s.Update = final, final, false
	s.Signed, s.Verified = signed, signed
	u.refreshTier(&s)
	u.installedSignatureOf(&s, true)
	u.SetPhase(&s, PhaseUpToDate)
	return u.WriteState(s)
}

// RollbackOptions changes how Rollback runs.
type RollbackOptions struct {
	// Force skips Preflight and BeforeRollback: the boot stub's rollback of a release that cannot start.
	Force bool
	// Reject records the release rolled back from in updates/rejected, so the next check does not reinstall it.
	Reject bool
}

// Rollback points `current` back at an installed `version`. It takes no lock: the boot stub runs it before anything
// else can.
func (u *Updater) Rollback(version string, opts RollbackOptions) error {
	c := u.c
	if !installedRelease(c, version) {
		return fmt.Errorf("rollback: v%s is not installed", version)
	}
	if !opts.Force {
		if err := u.preflight("rollback"); err != nil {
			return err
		}
		if c.Hooks.BeforeRollback != nil {
			if err := c.Hooks.BeforeRollback(version); err != nil {
				return err
			}
		}
	}
	from := u.Installed()
	if c.Hooks.Stop != nil {
		if err := c.Hooks.Stop(version, from); err != nil {
			return fmt.Errorf("rollback: stopping v%s: %w", from, err)
		}
	}
	if err := u.activate(version, updater.Hooks{}); err != nil {
		u.start(from, version)
		return err
	}
	if opts.Reject && from != "" && from != version && !rejected(c)[from] {
		appendRejected(c, from)
	}
	if c.Tier != nil {
		if err := c.Tier.AfterRollback(u, version); err != nil {
			c.logf("error", "rolled back to v%s, but the tier did not follow: %v", version, err)
		}
	}
	if c.Hooks.AfterRollback != nil {
		if err := c.Hooks.AfterRollback(version); err != nil {
			c.logf("error", "rolled back to v%s, but the product reported: %v", version, err)
		}
	}
	// As in Apply, Health brings the release up and proves it works; without one, Start just starts it. A rollback is
	// itself the recovery, so a failed check is reported, not undone: the caller decides what to try next.
	if c.Hooks.Health != nil {
		if err := c.Hooks.Health(version, from); err != nil {
			return fmt.Errorf("rollback: v%s is current but failed its health check: %w", version, err)
		}
		return nil
	}
	u.start(version, from)
	return nil
}

// installedRelease reports whether `version` names an installed release directory the device can switch back to. Besides
// grammar versions it accepts a loose one (0.8, 0.8.0.1) that a device installed before the grammar existed, as long as
// its folder name is a plain name: it can never climb out of the root.
func installedRelease(c Config, version string) bool {
	if version == "" || !(ValidVersion(version) || ValidID("v"+version)) {
		return false
	}
	info, err := os.Stat(c.VersionDir(version))
	return err == nil && info.IsDir()
}

func (u *Updater) start(version, previous string) {
	if u.c.Hooks.Start != nil {
		if err := u.c.Hooks.Start(version, previous); err != nil {
			u.c.logf("error", "starting v%s: %v", version, err)
		}
	}
}

// Status returns the stored status with the installed release and its signature filled in.
func (u *Updater) Status() State {
	s := u.ReadState()
	s.Installed = u.Installed()
	u.installedSignatureOf(&s, false)
	return s
}

// Request leaves the "update now" marker a supervisor picks up, and marks the status pending.
func (u *Updater) Request() error {
	if err := os.MkdirAll(u.c.UpdatesDir(), 0o755); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if err := os.WriteFile(u.c.requestPath(), []byte(now()), 0o644); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	s := u.ReadState()
	s.Pending = true
	return u.WriteState(s)
}

// clearStale removes staging left by a power cut. Partial downloads stay for resume.
func (u *Updater) clearStale() { os.RemoveAll(u.c.StagingDir()) }

func (u *Updater) refreshTier(s *State) {
	if u.c.Tier != nil {
		u.c.Tier.Refresh(u, s)
	}
}

func (u *Updater) planTier(s *State, feed Feed, patient bool) (TierPlan, error) {
	if u.c.Tier == nil {
		return nil, nil
	}
	final := feed.Final()
	if final == "" {
		final = s.Installed
	}
	plan, err := u.c.Tier.Plan(u, s, final, patient)
	if err != nil {
		u.c.failure("check", err)
	}
	return plan, err
}

func (u *Updater) feedFor(s *State) (Feed, error) {
	feed, err := u.FetchFeed(s.Installed, true)
	s.CheckedAt, s.CheckedUnix = now(), nowUnix()
	if err != nil {
		u.c.failure("check", err)
	}
	return feed, err
}

// downloadSteps installs the tier's work, then every release step, without moving `current`.
func (u *Updater) downloadSteps(steps []Step, plan TierPlan, keys []TrustedKey, s *State) (final string, signed bool, err error) {
	final = s.Installed
	if u.c.Tier != nil && !emptyPlan(plan) {
		if signed, err = u.c.Tier.Install(u, s, plan, keys); err != nil {
			return "", false, err
		}
	}
	for _, step := range steps {
		s.Progress = Progress{Total: step.SizeBytes}
		if err := u.advance(s, PhaseDownloading); err != nil {
			return "", false, err
		}
		stepSigned, err := u.install(step, keys, u.ProgressWriter(s), u.PhaseReporter(s))
		if err != nil {
			return "", false, err
		}
		signed = signed || stepSigned
		final = step.Version
	}
	return final, signed, nil
}

func (u *Updater) readyVerifies(version string, keys []TrustedKey) bool {
	dir := u.c.VersionDir(version)
	if !fileExists(dir) {
		return false
	}
	status, _ := VerifyTree(dir, keys)
	return status == TreeVerified
}

// installRelease moves `current` to version with the trial opened first, so a power cut after the switch still leaves a
// boot stub able to roll back. Stop runs before the switch; Health after it, moving back on failure.
func (u *Updater) installRelease(version, previous string, s *State) error {
	c := u.c
	hooks := updater.Hooks{}
	trials := version != previous
	if trials {
		var saved installFiles
		hooks.Prepare = func() error {
			saved = saveInstallFiles(c)
			openTrial(c, version, previous)
			return nil
		}
		hooks.Abort = func() { saved.restore(c) }
	}
	if c.Hooks.Health != nil {
		hooks.Health = func() error { return c.Hooks.Health(version, previous) }
	}
	hooks.Committed = func() error {
		if trials {
			forgetRejectedUpTo(c, version)
			if c.Hooks.Health != nil {
				u.TrialOK() // the release proved it starts
			}
		}
		var errs []error
		if c.Tier != nil {
			errs = append(errs, c.Tier.Committed(u, s))
		}
		if c.Hooks.Committed != nil {
			errs = append(errs, c.Hooks.Committed(version, previous))
		}
		return errors.Join(errs...)
	}
	if c.Hooks.Stop != nil {
		if err := c.Hooks.Stop(version, previous); err != nil {
			u.start(previous, version)
			return fmt.Errorf("install: stopping v%s: %w", previous, err)
		}
	}
	err := u.activate(version, hooks)
	if err != nil && u.Installed() != version {
		// The switch did not stand. A Health check that failed ran the candidate: stop it before the old release
		// starts again.
		if c.Hooks.Health != nil && c.Hooks.Stop != nil {
			if serr := c.Hooks.Stop(previous, version); serr != nil {
				c.logf("error", "stopping the rejected v%s: %v", version, serr)
			}
		}
		u.start(previous, version)
	}
	return err
}

func (u *Updater) applyReady(s *State) error {
	version := s.Ready
	u.SetPhase(s, PhaseInstalling)
	s.Applying = true
	if err := u.WriteState(*s); err != nil {
		return err
	}
	if err := u.installRelease(version, s.Installed, s); err != nil {
		return u.failUpdate(s, err)
	}
	u.logPruned(u.PruneReleases(version, s.Installed))
	if u.c.Tier != nil {
		u.logPruned(u.c.Tier.Prune(u, u.RollbackTarget(s.Installed)))
	}
	s.Installed, s.Available, s.Ready = version, version, ""
	s.Update, s.Applying, s.Pending = false, false, false
	s.Progress = Progress{}
	s.Signed, s.Verified = true, true
	u.refreshTier(s)
	u.installedSignatureOf(s, true)
	u.SetPhase(s, PhaseUpToDate)
	return u.WriteState(*s)
}

func (u *Updater) logPruned(removed []string) {
	if len(removed) > 0 {
		sort.Strings(removed)
		u.c.logf("info", "removed %s", strings.Join(removed, " "))
	}
}

func feedTotal(steps []Step) int64 {
	var total int64
	for _, s := range steps {
		total += s.SizeBytes
	}
	return total
}

// failUpdate records a failure in the status and returns the cause.
func (u *Updater) failUpdate(s *State, cause error) error {
	s.Applying, s.Pending = false, false
	u.Fail(s, cause)
	if errors.Is(cause, ErrPatchBase) {
		s.InstalledSignature, s.InstalledChecked = "", ""
	}
	if werr := u.WriteState(*s); werr != nil {
		return werr
	}
	return cause
}
