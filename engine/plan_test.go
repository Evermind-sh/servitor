package engine

import (
	"reflect"
	"testing"
)

func full(v string) Step { return Step{ID: v + "-full", Version: v, Kind: KindFull, SHA256: goodSum} }
func patch(from, v string) Step {
	f := from
	return Step{ID: v + "-patch-" + from, Version: v, Kind: KindPatch, FromVersion: &f, SHA256: goodSum}
}

func ids(steps []Step) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.ID)
	}
	return out
}

func TestPlan(t *testing.T) {
	all := []Step{full("1.0.0"), full("1.2.0"), patch("1.0.0", "1.1.0"), patch("1.1.0", "1.2.0"), patch("0.9.0", "1.2.0")}
	yes := func(string) bool { return true }
	no := func(string) bool { return false }
	for _, c := range []struct {
		installed string
		patchable func(string) bool
		want      []string
	}{
		{"1.0.0", yes, []string{"1.1.0-patch-1.0.0", "1.2.0-patch-1.1.0"}}, // a chain reaching the newest wins
		{"1.0.0", no, []string{"1.2.0-full"}},                              // a base that does not verify takes the full
		{"0.9.0", yes, []string{"1.2.0-patch-0.9.0"}},
		{"0.8.0", yes, []string{"1.2.0-full"}},
		{"1.2.0", yes, nil}, // current
		{"2.0.0", yes, nil}, // newer than the feed: never a downgrade
		{"", yes, []string{"1.2.0-full"}},
		{"0.8", yes, []string{"1.2.0-full"}}, // outside the grammar: never a patch base
	} {
		if got := ids(Plan(c.installed, all, c.patchable)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("Plan(%q) = %v, want %v", c.installed, got, c.want)
		}
	}
	// A chain that does not reach the newest release falls back to the newest full one.
	if got := ids(Plan("1.0.0", []Step{full("1.2.0"), patch("1.0.0", "1.1.0")}, yes)); !reflect.DeepEqual(got, []string{"1.2.0-full"}) {
		t.Errorf("broken chain = %v", got)
	}
	// Only patches and none reachable: nothing to do rather than a step that cannot apply.
	if got := Plan("1.0.0", []Step{patch("0.5.0", "1.1.0")}, yes); got != nil {
		t.Errorf("unreachable patch = %v", ids(got))
	}
}
