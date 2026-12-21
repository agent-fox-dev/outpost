package items_test

import (
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/items"
)

var itemEvents = []string{"plan", "planned", "approved", "revised", "refused", "abandon", "pause", "resume", "take_over", "give_back",
	"implement", "counted", "rework", "rereview", "passed", "accepted", "landed", "healthy", "published", "reverted"}

// transition is the move the table allows from state and hold by the
// event, and whether it allows one.
func transition(state, hold, event string) (string, string, bool) {
	final := state == "done" || state == "abandoned"
	switch event {
	case "plan":
		return "planning", hold, state == "new"
	case "planned", "revised":
		return "planning", hold, state == "planning"
	case "approved":
		return "ready", hold, state == "planning"
	case "refused":
		return "new", hold, state == "planning"
	case "abandon":
		return "abandoned", "", !final
	case "pause":
		return state, "paused", !final && hold == ""
	case "resume":
		return state, "", !final && hold == "paused"
	case "take_over":
		return state, "taken_over", !final && hold == ""
	case "give_back":
		return state, "", !final && hold == "taken_over"
	case "implement":
		return "implementing", hold, state == "ready" && hold == ""
	case "counted":
		return "reviewing", hold, state == "ready" || state == "implementing" || state == "reviewing"
	case "rework":
		return "implementing", hold, state == "reviewing" || state == "landing" || state == "planning"
	case "rereview":
		return "reviewing", hold, state == "implementing"
	case "passed", "accepted":
		return "landing", hold, state == "reviewing"
	case "landed":
		return "verifying", hold, state == "landing"
	case "healthy":
		return "publishing", hold, state == "verifying"
	case "reverted":
		return "planning", hold, state == "verifying"
	case "published":
		return "done", "", state == "publishing"
	}
	return "", "", false
}

// checkMove checks one move of Next from state and hold by the event and
// answers the state and hold after it.
func checkMove(t *rapid.T, state, hold, event string) (string, string) {
	to, toHold, err := items.Next(state, hold, event)
	if err == nil {
		want, wantHold, ok := transition(state, hold, event)
		if !ok || to != want || toHold != wantHold {
			t.Fatalf("%s (hold %q) -%s-> %s (hold %q): not a move of the table", state, hold, event, to, toHold)
		}
		return to, toHold
	}
	msg := err.Error()
	switch {
	case state == "done" && (event == "abandon" || event == "pause" || event == "take_over"):
		if msg != "item is done" {
			t.Fatalf("%s of a done item: %q, want \"item is done\"", event, msg)
		}
	case msg != "item is "+state && (hold == "" || msg != "item is "+hold):
		t.Fatalf("%s (hold %q) -%s->: error %q names neither the state nor the hold", state, hold, event, msg)
	}
	return state, hold
}

func TestNext_Transitions(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		state, hold := "new", ""
		for _, event := range rapid.SliceOfN(rapid.SampledFrom(itemEvents), 1, 30).Draw(t, "events") {
			state, hold = checkMove(t, state, hold, event)
		}
	})
	// Every state, done included, held or not, by every event.
	rapid.Check(t, func(t *rapid.T) {
		state := rapid.SampledFrom([]string{"new", "planning", "ready", "implementing", "reviewing", "landing",
			"verifying", "publishing", "done", "abandoned"}).Draw(t, "state")
		hold := ""
		if state != "done" && state != "abandoned" {
			hold = rapid.SampledFrom([]string{"", "paused", "taken_over"}).Draw(t, "hold")
		}
		checkMove(t, state, hold, rapid.SampledFrom(itemEvents).Draw(t, "event"))
	})
	for _, event := range []string{"abandon", "pause", "take_over"} {
		if _, _, err := items.Next("done", "", event); err == nil || err.Error() != "item is done" {
			t.Errorf("%s of a done item: %v, want \"item is done\"", event, err)
		}
	}
}
