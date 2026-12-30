// Installing one release atomically. The order is the contract: stage → verify → rename into v<version>/ → symlink
// flip. A failure before the flip leaves the installed release untouched, because nothing is written outside staging/
// until the whole path is verified. A rollback is one symlink change, which is why the previous release is never deleted
// here.

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	updater "github.com/Evermind-sh/servitor"
)

// install stages one step and swaps it in. It returns whether this run verified a signature, so the status can record
// "verified" only for work it actually did, and reports download progress and the verifying/installing phases as it goes.
//
// A release on disk is checked by Hooks.CheckRelease before it is reused, and a staged one before the rename: a release
// installed by an older updater that had no such check sits in the install root looking installable.
func (u *Updater) install(step Step, keys []TrustedKey, progress ProgressFunc, report PhaseFunc) (bool, error) {
	c := u.c
	t := TreeInstall{
		What: "install", Label: "release",
		Dir:      c.VersionDir(step.Version),
		Artifact: filepath.Join(c.UpdatesDir(), "download-"+step.ID+".zip"),
		Download: step.Download, SHA256: step.SHA256, Manifest: step.Manifest,
		Version: step.Version, FeedSays: strconv.Quote(step.Version),
		CheckReused: c.Hooks.CheckRelease,
		Finish:      c.Hooks.CheckRelease,
	}
	if step.Kind == KindPatch {
		t.Unpack = func(artifact, staging string) error {
			if err := u.applyPatch(step, artifact, staging, keys); err != nil {
				os.RemoveAll(staging)
				return err
			}
			return nil
		}
	}
	return u.InstallTree(t, keys, progress, report)
}

// TreeInstall is one atomic install of a signed tree into its own directory: a release into v<version>/, or a product
// tier's content (an asset bundle, say) into a directory of its own. The contract is InstallTree's alone, so a hardening
// fix to it reaches every tier.
type TreeInstall struct {
	What     string // the prefix of its errors: "install", "assets"
	Label    string // what the VERSION refusal calls the tree: "release", "bundle"
	Dir      string // where it lands
	Artifact string // where the download is written, in updates/
	Download string
	SHA256   string
	Manifest string
	Version  string // what the tree's VERSION file must say
	FeedSays string // the feed's version as the VERSION refusal quotes it

	CheckReused func(dir string) error               // checks a tree already on disk before it is verified; nil for none
	Keep        func(dir string) error               // completes a verified tree on disk that is reused; nil for none
	Unpack      func(artifact, staging string) error // builds the staged tree; nil is a plain Unpack of the artifact
	Finish      func(staging string) error           // checks or completes the staged tree after its VERSION; nil for none
}

// InstallTree runs the contract: stage → hash → ed25519 verify → unpack → tree signature → VERSION → rename. Nothing is
// written outside staging/ until the whole tree is verified, so a failure at any point leaves the installed one untouched.
func (u *Updater) InstallTree(t TreeInstall, keys []TrustedKey, progress ProgressFunc, report PhaseFunc) (signed bool, err error) {
	c := u.c
	// A step with no usable download can still finish from a verified tree already on disk; anything that needs fetching
	// refuses it before touching the disk.
	noDownload := fmt.Errorf("%s: the feed names no usable download for %s: %w", t.What, t.Version, ErrBadFeed)
	if _, statErr := os.Stat(t.Dir); statErr == nil {
		// Already on disk (a retry after a flip that did not happen): leave it alone and let the caller flip. It is reported
		// signed only if its own SHA256SUMS.sig verifies now — a tree this run did not download but can still vouch for.
		if t.CheckReused != nil {
			if err := t.CheckReused(t.Dir); err != nil {
				return false, err
			}
		}
		if status, _ := VerifyTree(t.Dir, keys); status == TreeVerified {
			if t.Keep != nil {
				return true, t.Keep(t.Dir)
			}
			return true, nil
		}
		// A tree that does not verify is not reused: it may be one whose files a power cut left empty after the rename
		// (they were not yet on the disk), or bytes changed since. The feed only offers versions newer than the current one
		// (guard.go), so this directory is never the running tree or the rollback target, and replacing it with a fresh,
		// verified download is safe. Only the unsigned-harness case keeps the old reuse.
		if len(keys) == 0 && c.AllowUnsigned {
			return false, nil
		}
		if t.Download == "" {
			return false, noDownload
		}
		if err := os.RemoveAll(t.Dir); err != nil {
			return false, fmt.Errorf("%s: removing the unverified %s: %w", t.What, t.Dir, err)
		}
	}
	if t.Download == "" {
		return false, noDownload
	}

	staging := c.StagingDir()
	if err := os.RemoveAll(staging); err != nil {
		return false, fmt.Errorf("%s: clearing staging: %w", t.What, err)
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return false, fmt.Errorf("%s: %w", t.What, err)
	}
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		return false, fmt.Errorf("%s: %w", t.What, err)
	}
	if err := Download(t.Download, t.Artifact, progress); err != nil {
		// Keep the partial file: the next attempt resumes from it with a Range request.
		return false, err
	}

	reportPhase(report, PhaseVerifying)
	if err := CheckArtifactHash(t.Artifact, t.SHA256); err != nil {
		// A completed download that hashes wrong is damaged, not partial: drop it so a retry starts clean rather than
		// resuming onto a file that will never hash right.
		os.Remove(t.Artifact)
		return false, err
	}
	// From here the bytes are verified; remove the artifact whether or not unpacking succeeds, so a failure does not
	// leave a full download for the next run to skip (the hash would pass, but the unpack/rename work is redone anyway).
	defer os.Remove(t.Artifact)

	m, err := ManifestFrom(t.Manifest)
	if err != nil {
		return false, err
	}
	// Fail closed: with no trusted key the signature cannot be checked, and the only safe thing is to refuse. The one
	// escape is Config.AllowUnsigned, which exists for test harnesses and records an unsigned install.
	if len(keys) == 0 {
		if !c.AllowUnsigned {
			return false, ErrNoTrustList
		}
	} else {
		if _, err := VerifySignature(keys, m, t.SHA256); err != nil {
			return false, err
		}
		signed = true
	}

	if t.Unpack != nil {
		err = t.Unpack(t.Artifact, staging)
	} else {
		err = Unpack(t.Artifact, staging, c.limits())
	}
	if err != nil {
		return false, err
	}
	reportPhase(report, PhaseInstalling)
	// If the archive carries its own tree signature, it must verify: the detached manifest signature covers the artifact's
	// hash, and SHA256SUMS.sig covers every file inside it, which is what catches a build that signed the sum but shipped
	// different bytes.
	if err := checkStagedSignature(staging, keys); err != nil {
		os.RemoveAll(staging)
		return false, err
	}
	// A tree written to `v<version>` must say it is that version: the layout's own label is what the supervisor and the
	// next check read, so a mislabelled archive is caught before it becomes current.
	written, err := os.ReadFile(filepath.Join(staging, "VERSION"))
	if err != nil {
		return false, fmt.Errorf("%s: the %s has no VERSION file: %w", t.What, t.Label, err)
	}
	if got := strings.TrimSpace(string(written)); got != t.Version {
		return false, fmt.Errorf("%s: VERSION says %q, the feed said %s", t.What, got, t.FeedSays)
	}
	if t.Finish != nil {
		if err := t.Finish(staging); err != nil {
			// Clear the half-built tree so a refusal leaves nothing behind: the next attempt starts clean, and nothing
			// unverified is sitting in the install root for someone to mistake for an install.
			os.RemoveAll(staging)
			return false, err
		}
	}

	// The rename is within one filesystem, so it replaces the directory atomically; staging is gone afterwards.
	if err := os.RemoveAll(t.Dir); err != nil {
		return false, fmt.Errorf("%s: replacing %s: %w", t.What, t.Dir, err)
	}
	if err := os.MkdirAll(filepath.Dir(t.Dir), 0o755); err != nil {
		return false, fmt.Errorf("%s: %w", t.What, err)
	}
	// Every unpacked byte reaches the disk before the rename makes the tree visible: without it a power cut shortly after
	// the flip can leave `current` pointing at files the filesystem had not yet written, which is a device that never boots.
	Sync()
	if err := os.Rename(staging, t.Dir); err != nil {
		return false, fmt.Errorf("%s: moving into place: %w", t.What, err)
	}
	return signed, nil
}

// checkStagedSignature refuses a staged tree whose SHA256SUMS.sig does not verify. A tree with no .sig is accepted: an
// older release was signed only at the artifact level, and the manifest signature over the artifact hash still holds.
func checkStagedSignature(dir string, keys []TrustedKey) error {
	if _, err := os.Stat(filepath.Join(dir, "SHA256SUMS.sig")); err != nil {
		return nil
	}
	status, _ := VerifyTree(dir, keys)
	if status != TreeVerified {
		return fmt.Errorf("install: the unpacked release is %s: %w", status, ErrTreeChanged)
	}
	return nil
}

// Sync flushes every pending write to disk (sync(2)). A variable so a test can count or skip it.
var Sync = func() { syscall.Sync() }

// Installed is what current/VERSION says, or "" when nothing is installed.
func (u *Updater) Installed() string {
	raw, err := os.ReadFile(filepath.Join(u.c.CurrentDir(), "VERSION"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// activate points `current` at v<version> through updater.Activate. A relative target is used when the root is
// relative, an absolute one otherwise.
func (u *Updater) activate(version string, hooks updater.Hooks) error {
	c := u.c
	target := "v" + version
	if filepath.IsAbs(c.Root) {
		target = c.VersionDir(version)
	}
	hooks.Sync = Sync
	return updater.Activate(c.CurrentDir(), target, hooks)
}
