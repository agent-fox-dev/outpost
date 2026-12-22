package decisions

import "github.com/agent-fox-dev/outpost/internal/asks"

// The kinds of decision, and the options of each, in the order they are
// offered.
var kindOptions = map[string][]string{
	"plan":                {"approve", "revise", "abandon"},
	"blocked":             {"revise", "abandon", "take_over"},
	"review_disagreement": {"side_with_reviewer", "side_with_implementer", "abandon", "take_over"},
	"approval":            {"approve", "reject", "abandon"},
	"conflict":            {"retry", "abandon", "take_over"},
	"policy":              {"adopt", "recheck"},
	"main_red":            {"resume"},
	"origin":              {"retry"},
	"session_failed":      {"retry", "abandon", "take_over"},
	"session_limit":       {"retry", "abandon", "take_over"},
	KindRule:              {"approve", "revise", "discard"},
}

// KindApproval is the kind addressed to the member who approves, rather
// than the task's owner.
const KindApproval = "approval"

// KindRule is the kind addressed to the author of a rule, who alone
// answers it: approve lands the rule, revise rewrites it, discard drops
// it.
const KindRule = asks.KindRule

// OptionsOf is the options of the kind, nil for an unknown kind.
func OptionsOf(kind string) []string {
	if o, ok := kindOptions[kind]; ok {
		return append([]string(nil), o...)
	}
	return nil
}
