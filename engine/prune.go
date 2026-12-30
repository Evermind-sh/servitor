// Pruning: what an install leaves behind. A device that kept every release would fill its storage and the next
// download would fail with ENOSPC. Config.Keep releases stay (two by default: current and its rollback target).

package engine

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PruneReleases removes every v<version>/ except the ones named in keep, the one `current` resolves to, and the newest
// others up to Config.Keep in all, plus every leftover download. Best effort: nothing here can fail an install that
// already succeeded.
func (u *Updater) PruneReleases(keep ...string) []string {
	c := u.c
	kept := map[string]bool{}
	for _, v := range keep {
		if v != "" {
			kept["v"+v] = true
		}
	}
	if target, err := filepath.EvalSymlinks(c.CurrentDir()); err == nil {
		kept[filepath.Base(target)] = true
	}
	var others []string
	entries, _ := os.ReadDir(c.Root)
	for _, e := range entries {
		name := e.Name()
		// Only directories shaped like a release are candidates; nothing a person put there by hand matches.
		if !e.IsDir() || !strings.HasPrefix(name, "v") || !ValidVersion(name[1:]) || kept[name] {
			continue
		}
		others = append(others, name)
	}
	sort.Slice(others, func(i, j int) bool { return CompareVersions(others[i][1:], others[j][1:]) > 0 })
	room := c.keep() - len(kept)
	var removed []string
	for i, name := range others {
		if i < room {
			continue
		}
		if err := os.RemoveAll(filepath.Join(c.Root, name)); err == nil {
			removed = append(removed, name)
		}
	}
	downloads, _ := filepath.Glob(filepath.Join(c.UpdatesDir(), "download-*"))
	for _, d := range downloads {
		os.Remove(d)
	}
	return removed
}

// RollbackTarget is the release the boot stub will roll back to: the `previous` in updates/trial while a trial for the
// release now installed is open, else fallback. A leftover trial from an install that never flipped names another
// version as its new release, so it is ignored; a failed removal can leave an extra release on disk for PreviousRelease
// to trip over too, while the stub's real target is the one the live trial recorded.
func (u *Updater) RollbackTarget(fallback string) string {
	c := u.c
	installed := u.Installed()
	if raw, err := os.ReadFile(c.trialPath()); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) == 2 && installed != "" && fields[0] == installed && ValidVersion(fields[1]) {
			return fields[1]
		}
	}
	return fallback
}

// PreviousRelease is the release the boot stub rolls back to when no trial names one: the highest installed release below
// the current one, or "" when there is only one (a target that can use any bundle, so the newest below current is kept).
func (u *Updater) PreviousRelease() string {
	c := u.c
	game := u.Installed()
	if !ValidVersion(game) {
		return ""
	}
	best := ""
	entries, _ := os.ReadDir(c.Root)
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, "v") {
			continue
		}
		v := name[1:]
		if v == game || !ValidVersion(v) || CompareVersions(v, game) >= 0 {
			continue
		}
		if best == "" || CompareVersions(v, best) > 0 {
			best = v
		}
	}
	return best
}
