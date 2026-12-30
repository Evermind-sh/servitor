// What the feed is allowed to say. The feed is unsigned metadata: only TLS (or the disk it was copied from) stands
// behind it, and the signature covers the artifact, not the step that names it. So every field the updater turns into a
// path or a decision is checked here before anything uses it:
//
//   - a step's id and version become file names (updates/download-<id>.zip, v<version>/), so they must be plain names: a
//     `../` in either was a way for a compromised server to write, replace or delete files outside the install root;
//   - a sha256 must be 64 hex characters, so a mangled feed is refused as unreadable rather than as a damaged download;
//   - versions must climb. A signed release is signed forever, so without this a server could offer an old, signed
//     release with a known bug and every device would "update" back to it (a downgrade attack). The rollback command is
//     the one deliberate way back, and it never reads the feed.

package engine

import (
	"fmt"
	"regexp"
	"strings"
)

// safeID is a step id: one path segment of letters, digits, dots, dashes, underscores and pluses. It is what the backend
// writes (`0.2.0-full`, `0.2.0-patch-0.1.0`) and nothing that can climb out of a folder.
var safeID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,127}$`)

// versionPattern is the release version, the one grammar products share: exactly three dotted numbers without leading zeros, at most 9 digits each, and an
// optional `-prerelease` of dot-separated alphanumerics. A feed naming anything else is a bad feed.
var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$`)

// validID reports whether s can name a file without leaving its folder.
func ValidID(s string) bool { return safeID.MatchString(s) && !strings.Contains(s, "..") }

// maxPrerelease caps the part after the first `-`, dots included, as the Worker does: a version stays a short folder
// name and a short feed field (the longest published so far is `qa22.1`).
const maxPrerelease = 32

// validVersion reports whether s is a version the updater can compare and name a folder after.
func ValidVersion(s string) bool {
	if !versionPattern.MatchString(s) {
		return false
	}
	_, pre, _ := strings.Cut(s, "-")
	return len(pre) <= maxPrerelease
}

// validSHA256 is 64 hex characters, either case (the comparison with the file's own hash is lower case, so an upper-case
// feed hash fails there as a damaged download rather than here).
func ValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// checkShape refuses a step whose fields could name a path outside the install or are not what they claim.
func checkShape(s Step) error {
	if !ValidID(s.ID) {
		return fmt.Errorf("feed: step id %q is not a plain name: %w", s.ID, ErrBadFeed)
	}
	if !ValidVersion(s.Version) {
		return fmt.Errorf("feed: step %s has version %q: %w", s.ID, s.Version, ErrBadFeed)
	}
	if !ValidSHA256(s.SHA256) {
		return fmt.Errorf("feed: step %s has sha256 %q: %w", s.ID, s.SHA256, ErrBadFeed)
	}
	if s.SizeBytes < 0 {
		return fmt.Errorf("feed: step %s has a negative size: %w", s.ID, ErrBadFeed)
	}
	switch s.Kind {
	case "", KindFull:
	case KindPatch:
		if s.FromVersion == nil || !ValidVersion(*s.FromVersion) {
			return fmt.Errorf("feed: patch %s names no valid base: %w", s.ID, ErrBadFeed)
		}
	default:
		return fmt.Errorf("feed: step %s has kind %q: %w", s.ID, s.Kind, ErrBadFeed)
	}
	return nil
}

// CheckSteps refuses a feed with a step that could name a path outside the install, or that does not climb from
// `installed`. An empty `installed` (nothing installed, only possible in a harness) skips the ordering of the first
// step, never the shape of any.
func CheckSteps(installed string, steps []Step) error {
	prev := installed
	for _, s := range steps {
		if err := checkShape(s); err != nil {
			return err
		}
		// A patch builds on the release before it in the chain (the installed one, for the first step), so it must
		// name that one: a patch from anything else would be laid over the wrong files.
		if s.Kind == KindPatch && prev != "" && *s.FromVersion != prev {
			return fmt.Errorf("feed: patch %s does not start from %s: %w", s.ID, prev, ErrBadFeed)
		}
		if prev != "" && ValidVersion(prev) && CompareVersions(s.Version, prev) <= 0 {
			return fmt.Errorf("feed: step %s is %s, not newer than %s: %w", s.ID, s.Version, prev, ErrDowngrade)
		}
		prev = s.Version
	}
	return nil
}

// CompareVersions orders two valid versions: -1, 0 or 1. Numbers compare as numbers part by part (a missing part is 0, so
// 0.2 == 0.2.0), and a prerelease sorts before its release (0.2.0-rc1 < 0.2.0), with prerelease tags compared by
// semver's rules: dot-separated, numeric parts as numbers and below alphanumeric ones.
func CompareVersions(a, b string) int {
	an, ap, _ := strings.Cut(a, "-")
	bn, bp, _ := strings.Cut(b, "-")
	if c := compareParts(strings.Split(an, "."), strings.Split(bn, "."), true); c != 0 {
		return c
	}
	switch {
	case ap == "" && bp == "":
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	return compareParts(strings.Split(ap, "."), strings.Split(bp, "."), false)
}

// compareParts compares dot-separated identifiers. With `pad`, a missing part counts as 0 (release numbers); without it, a
// shorter list sorts first (semver prerelease tags).
func compareParts(a, b []string, pad bool) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		if i >= len(a) || i >= len(b) {
			if !pad {
				if i >= len(a) {
					return -1
				}
				return 1
			}
		}
		x, y := "0", "0"
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := compareIdent(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// compareIdent compares one identifier: two numbers by value, a number below a word, two words by bytes.
func compareIdent(x, y string) int {
	xd, yd := allDigits(x), allDigits(y)
	switch {
	case xd && yd:
		// By the digit strings, not a conversion: a prerelease identifier can be longer than an int holds (and than a
		// JS Number keeps exact on the Worker), so both sides compare it this way. Leading zeros never change the value.
		x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
		if len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		return strings.Compare(x, y)
	case xd:
		return -1
	case yd:
		return 1
	}
	return strings.Compare(x, y)
}

// allDigits reports whether s is a non-empty run of ASCII digits.
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
