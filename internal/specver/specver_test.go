package specver_test

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/specver"
)

// For any version and suffix, Parse reads the version from the first line
// and Supported accepts it exactly from 1.6.3 up to, not including, 2.0.
func TestSupported(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		major := rapid.IntRange(0, 3).Draw(t, "major")
		minor := rapid.IntRange(0, 12).Draw(t, "minor")
		patch := rapid.IntRange(0, 12).Draw(t, "patch")
		suffix := rapid.SampledFrom([]string{"", "-143-g08af364", " (commit x, built y)"}).Draw(t, "suffix")
		v, err := specver.Parse(fmt.Sprintf("speca v%d.%d.%d%s\nmore output", major, minor, patch, suffix))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if v.Major != major || v.Minor != minor || v.Patch != patch {
			t.Fatalf("Parse gave %+v, want %d.%d.%d", v, major, minor, patch)
		}
		if got := v.String(); got != fmt.Sprintf("%d.%d.%d", major, minor, patch) {
			t.Fatalf("String() = %q", got)
		}
		atLeast := major > 1 || major == 1 && (minor > 6 || minor == 6 && patch >= 3)
		want := atLeast && major < 2
		if got := specver.Supported(v); got != want {
			t.Fatalf("Supported(%s) = %v, want %v", v, got, want)
		}
	})

	rows := map[string]bool{"1.6.2": false, "1.6.3": true, "1.6.4": true, "1.99.0": true, "2.0.0": false}
	for v, want := range rows {
		parsed, err := specver.Parse("speca v" + v)
		if err != nil {
			t.Fatalf("Parse(%s): %v", v, err)
		}
		if got := specver.Supported(parsed); got != want {
			t.Errorf("Supported(%s) = %v, want %v", v, got, want)
		}
	}
	for _, out := range []string{"spec v1.7.0", "", "warning: x\nspeca v1.7.0", "speca v1.7"} {
		if _, err := specver.Parse(out); err == nil || err.Error() != "cannot read the spec version" {
			t.Errorf("Parse(%q) = %v, want the error \"cannot read the spec version\"", out, err)
		}
	}
}
