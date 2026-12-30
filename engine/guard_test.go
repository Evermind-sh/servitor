package engine

import (
	"strings"
	"testing"
)

// The version grammar is the Worker's, exactly (server/src/version.ts): three parts, no leading zeros, at most 9 digits
// a part, an optional prerelease of dot-separated alphanumerics no longer than 32 characters. What the Worker would
// order by plain string comparison, the updater refuses as a bad feed.
func TestValidVersionIsTheSharedGrammar(t *testing.T) {
	for _, v := range []string{"0.0.0", "0.7.1", "10.200.3000", "999999999.0.1", "0.7.2-qa22.1", "1.0.0-rc.1",
		"0.4.0-" + strings.Repeat("a", 32)} {
		if !ValidVersion(v) {
			t.Errorf("%q is in the grammar but refused", v)
		}
	}
	for _, v := range []string{"", "0.4", "0.4.0.1", "01.2.3", "0.04.1", "1234567890.0.0", "0.4.0+build", "0.4.0-",
		"0.4.0-a..b", "0.4.0-a_b", "v0.4.0", " 0.4.0", "0.4.0-" + strings.Repeat("a", 33)} {
		if ValidVersion(v) {
			t.Errorf("%q is outside the grammar but accepted", v)
		}
	}
}

// Numeric prerelease identifiers compare by their digits at any length, as the Worker compares them: 20 digits overflow
// an int (and round in a JS Number), and must neither fail over to byte order nor tie.
func TestCompareLongNumericPrerelease(t *testing.T) {
	for _, c := range [][2]string{
		{"0.4.0-99999999999999999998", "0.4.0-99999999999999999999"},
		{"0.4.0-99999999999999999999", "0.4.0-100000000000000000000"}, // byte order would say the opposite
		{"0.4.0-9", "0.4.0-10"},
		{"0.4.0-99999999999999999999", "0.4.0-a"},
		{"0.4.0-rc.9", "0.4.0-rc.10"},
	} {
		if CompareVersions(c[0], c[1]) != -1 || CompareVersions(c[1], c[0]) != 1 {
			t.Errorf("%s should sort before %s", c[0], c[1])
		}
	}
}
