// The trial after an install. Verification proves the bytes are the signed ones; it cannot prove they start. So every
// install opens a trial before the flip: apply writes updates/trial naming the new release and the one it replaced, a
// boot stub counts the starts it makes while the file exists (TrialBoot, or a product's own script reading the same
// files), and the product ends the trial once the release has stayed up (TrialOK). A release that keeps failing to start
// is rolled back and named in updates/rejected so the next check does not put it straight back.

package engine

import (
	"os"
	"sort"
	"strconv"
	"strings"
)

// openTrial records that `version` has just become current in place of `previous`. With no previous release (a first
// install by a harness) there is nothing to roll back to, so no trial is opened. Best effort: an install that succeeded
// is not failed because the disk refused a small file, and the stub then simply never rolls back.
func openTrial(c Config, version, previous string) {
	os.Remove(c.trialBootsPath())
	if previous == "" || previous == version {
		os.Remove(c.trialPath())
		return
	}
	writeFileDurable(c, c.trialPath(), []byte(version+" "+previous+"\n"))
}

// writeFileDurable writes a small file so a power cut leaves either the old bytes or the whole new ones, never half:
// a temp file, fsync, rename over the target, then fsync the folder. The bytes are durable before the rename and the
// rename before the caller flips `current` (installRelease), so a durable flip cannot sit on a trial that is not.
// Best effort, like the rest of openTrial: the install has already succeeded, and the stub then simply never rolls back.
func writeFileDurable(c Config, path string, line []byte) {
	if err := os.MkdirAll(c.UpdatesDir(), 0o755); err != nil {
		return
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return
	}
	if d, err := os.Open(c.UpdatesDir()); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// installFiles is the live trial and its boot count. An install of a newer release while one is still on trial replaces
// the trial; if the flip then fails, the release that is still current must keep the trial that protects it, so the old
// bytes are put back. The rejected list is not touched before the flip succeeds.
type installFiles struct {
	trial, boots       []byte
	hasTrial, hasBoots bool
}

func saveInstallFiles(c Config) installFiles {
	var f installFiles
	if raw, err := os.ReadFile(c.trialPath()); err == nil {
		f.trial, f.hasTrial = raw, true
	}
	if raw, err := os.ReadFile(c.trialBootsPath()); err == nil {
		f.boots, f.hasBoots = raw, true
	}
	return f
}

// restore puts the files back as they were, or removes one that was absent.
func (f installFiles) restore(c Config) {
	put := func(path string, raw []byte, ok bool) {
		if ok {
			writeFileDurable(c, path, raw)
		} else {
			os.Remove(path)
		}
	}
	put(c.trialPath(), f.trial, f.hasTrial)
	put(c.trialBootsPath(), f.boots, f.hasBoots)
}

// rejected is the set of versions the stub rolled back from, one per line in updates/rejected.
func rejected(c Config) map[string]bool {
	raw, err := os.ReadFile(c.rejectedPath())
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			out[v] = true
		}
	}
	return out
}

// newestRejected is the highest rejected version above `installed`, with the time the list last changed: what the
// launcher shows as "v… did not start, so this device went back to v…". Versions at or below the installed one no
// longer refuse anything (forgetRejectedUpTo), so they are not reported.
func (u *Updater) newestRejected(installed string) (string, int64) {
	c := u.c
	newest := ""
	for v := range rejected(c) {
		if !ValidVersion(v) || (ValidVersion(installed) && CompareVersions(v, installed) <= 0) {
			continue
		}
		if newest == "" || CompareVersions(v, newest) > 0 {
			newest = v
		}
	}
	if newest == "" {
		return "", 0
	}
	info, err := os.Stat(c.rejectedPath())
	if err != nil {
		return newest, 0
	}
	return newest, info.ModTime().Unix()
}

// dropRejected clears a feed whose final release is one this device already rolled back from: offering it again would
// install it, fail to start, and roll back, around and around. A newer release ends the refusal by not being on the list.
func (u *Updater) dropRejected(feed Feed) Feed {
	c := u.c
	if final := feed.Final(); final != "" && rejected(c)[final] {
		c.logf("info", "%s was rolled back on this device; waiting for a newer release", final)
		feed.Steps = nil
	}
	return feed
}

// forgetRejectedUpTo drops every rejected version at or below `version`, once that version is installed: the feed never
// offers anything at or below the installed release (guard.go), so those lines can no longer refuse anything, and the
// list stays the short record of what this device is waiting past. A rejected version above it stays.
func forgetRejectedUpTo(c Config, version string) {
	list := rejected(c)
	if len(list) == 0 {
		return
	}
	var keep []string
	for v := range list {
		if ValidVersion(v) && ValidVersion(version) && CompareVersions(v, version) > 0 {
			keep = append(keep, v)
		}
	}
	if len(keep) == 0 {
		os.Remove(c.rejectedPath())
		return
	}
	sort.Strings(keep)
	_ = os.WriteFile(c.rejectedPath(), []byte(strings.Join(keep, "\n")+"\n"), 0o644)
}

// TrialResult is what one TrialBoot did.
type TrialResult struct {
	// Outcome is "none" (no trial), "counted" (a start of the release on trial), "rolled-back", "stuck" (the rollback
	// did not take), "stale" (a trial from an install that never flipped, discarded) or "ended" (an unreadable trial).
	Outcome  string
	New      string
	Previous string
	Boots    int
}

// DefaultTrialBoots is how many starts a release on trial gets before TrialBoot rolls it back.
const DefaultTrialBoots = 3

// TrialBoot is the boot stub's step, for products without their own: count this start of a release on trial, and past
// maxBoots starts point `current` back at the previous release and reject the new one. It reads and writes exactly the
// files a shell stub would. It never fails the boot: an unwritable disk only means no count.
func (u *Updater) TrialBoot(maxBoots int) TrialResult {
	c := u.c
	if maxBoots <= 0 {
		maxBoots = DefaultTrialBoots
	}
	raw, err := os.ReadFile(c.trialPath())
	if err != nil {
		return TrialResult{Outcome: "none"}
	}
	fields := strings.Fields(string(raw))
	end := func() {
		os.Remove(c.trialPath())
		os.Remove(c.trialBootsPath())
	}
	if len(fields) != 2 || !ValidVersion(fields[0]) || !ValidVersion(fields[1]) {
		end()
		c.logf("warn", "updates/trial is unreadable; ending the trial")
		return TrialResult{Outcome: "ended"}
	}
	r := TrialResult{New: fields[0], Previous: fields[1]}
	current := u.Installed()
	boots := 0
	if b, err := os.ReadFile(c.trialBootsPath()); err == nil {
		boots, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		if boots < 0 {
			boots = 0
		}
	}
	r.Boots = boots
	if current != "" && r.New != current {
		// The trial is written before `current` moves, so one naming another release is from an install that did not
		// flip. Past the limit with `current` back on the previous release, a rollback flipped and lost power before
		// writing `rejected`: write what it did not, once.
		if current == r.Previous && boots > maxBoots && !rejected(c)[r.New] {
			appendRejected(c, r.New)
		}
		end()
		r.Outcome = "stale"
		return r
	}
	boots++
	r.Boots = boots
	writeFileDurable(c, c.trialBootsPath(), []byte(strconv.Itoa(boots)+"\n"))
	if boots <= maxBoots {
		r.Outcome = "counted"
		c.logf("info", "v%s on trial, start %d of %d", r.New, boots, maxBoots)
		return r
	}
	c.logf("warn", "v%s failed to start %d times; rolling back to v%s", r.New, boots-1, r.Previous)
	if err := u.Rollback(r.Previous, RollbackOptions{Force: true}); err != nil {
		c.logf("error", "the rollback to v%s reported a problem: %v", r.Previous, err)
	}
	if u.Installed() == r.Previous {
		appendRejected(c, r.New)
		r.Outcome = "rolled-back"
	} else {
		r.Outcome = "stuck"
		c.logf("error", "could not roll back to v%s; staying on v%s", r.Previous, r.New)
	}
	end()
	return r
}

// TrialOK ends the trial: the release on trial started and stayed up.
func (u *Updater) TrialOK() {
	os.Remove(u.c.trialPath())
	os.Remove(u.c.trialBootsPath())
}

// TrialRelease is the release on trial, or "".
func (u *Updater) TrialRelease() string {
	raw, err := os.ReadFile(u.c.trialPath())
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return ""
	}
	return fields[0]
}

func appendRejected(c Config, version string) {
	_ = os.MkdirAll(c.UpdatesDir(), 0o755)
	f, err := os.OpenFile(c.rejectedPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(version + "\n")
}
