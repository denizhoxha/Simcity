package agents

import (
	"testing"

	"corridor/types"
)

// Every origin label renders (design v2 M3): the label is stamped onto
// the rendered prompt line. `inferred` has no producer until M2 (STEP 5);
// the type and rendering exist now.
func TestLabelLinePerOrigin(t *testing.T) {
	cases := []struct {
		origin types.Origin
		line   string
		want   string
	}{
		{types.OriginWitnessed, "- [public#1] Ada message: hi", "- [witnessed] [public#1] Ada message: hi"},
		{types.OriginRatified, "- phase = \"pilot\" (set by Ada at seq 1)", "- [ratified] phase = \"pilot\" (set by Ada at seq 1)"},
		{types.OriginInferred, "- summary text", "- [inferred] summary text"},
	}
	for _, c := range cases {
		if got := labelLine(c.origin, c.line); got != c.want {
			t.Fatalf("labelLine(%s) = %q, want %q", c.origin, got, c.want)
		}
	}
	for _, o := range []types.Origin{types.OriginWitnessed, types.OriginRatified, types.OriginInferred} {
		if !types.KnownOrigin(o) {
			t.Fatalf("origin %q not known", o)
		}
	}
	if types.KnownOrigin(types.Origin("guessed")) {
		t.Fatal("unknown origin accepted")
	}
}
