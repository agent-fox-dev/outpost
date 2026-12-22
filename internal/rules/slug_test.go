package rules_test

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/rules"
)

// slugShape is what a slug that is not empty looks like.
var slugShape = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// refSlug is the slug by its definition: lower-cased, every run of other
// characters than a-z and 0-9 one '-', trimmed, cut to 60 characters
// without a trailing '-', 'rule' when nothing is left.
func refSlug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			continue
		}
		dash = true
	}
	s := b.String()
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "-")
	}
	if s == "" {
		return "rule"
	}
	return s
}

func TestSlug(t *testing.T) {
	t.Parallel()
	alphabet := []rune("abcXYZ019 -_.:,!?/()é")
	rapid.Check(t, func(rt *rapid.T) {
		runes := rapid.SliceOfN(rapid.SampledFrom(alphabet), 0, 90).Draw(rt, "title")
		title := string(runes)
		got := rules.Slug(title)
		if want := refSlug(title); got != want {
			rt.Fatalf("Slug(%q) = %q, want %q", title, got, want)
		}
		if got != "rule" && !slugShape.MatchString(got) {
			rt.Fatalf("Slug(%q) = %q, not a slug", title, got)
		}
		if len(got) > 60 {
			rt.Fatalf("Slug(%q) is %d characters", title, len(got))
		}
	})

	for _, tc := range []struct{ title, want string }{
		{"Plan for item 1: Greet the world", "plan-for-item-1-greet-the-world"},
		{"  --Keep plans small!  ", "keep-plans-small"},
		{"Café au lait", "caf-au-lait"},
		{"!!!", "rule"},
		{"", "rule"},
		{strings.Repeat("a", 59), strings.Repeat("a", 59)},
		{strings.Repeat("a", 60), strings.Repeat("a", 60)},
		{strings.Repeat("a", 61), strings.Repeat("a", 60)},
		{strings.Repeat("a", 59) + " b", strings.Repeat("a", 59)},
	} {
		if got := rules.Slug(tc.title); got != tc.want {
			t.Errorf("Slug(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestNextADR(t *testing.T) {
	t.Parallel()
	pool := []string{"0001-a.md", "0012-b.md", "README.md", "12-c.md", "0007-x.md", "9999-last.md"}
	rapid.Check(t, func(rt *rapid.T) {
		names := rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, len(pool), func(s string) string { return s }).Draw(rt, "names")
		high := 0
		for _, n := range names {
			if len(n) > 5 && n[4] == '-' {
				if v, err := strconv.Atoi(n[:4]); err == nil && v > high {
					high = v
				}
			}
		}
		if got, want := rules.NextADR(names), fmt.Sprintf("%04d", high+1); got != want {
			rt.Fatalf("NextADR(%q) = %q, want %q", names, got, want)
		}
	})
	if got := rules.NextADR(nil); got != "0001" {
		t.Fatalf("NextADR(nil) = %q, want 0001", got)
	}
}
