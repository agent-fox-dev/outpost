package tasks_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestTranscript_Pages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", scripts("true\n", "true\n"))
	// A secret named like Outpost's variables gives every start a notice.
	f.sealSecret(t, "team", "", "OUTPOST_X", "x", nil)

	// notice, setup, resume, the prompt, the agent's texts and the result.
	run := func(prompt string, events int) int64 {
		t.Helper()
		v := f.create(t, f.memberKey, taskBody("web", prompt, nil))
		f.waitState(t, v.Number, "idle")
		if got := len(f.transcript(t, f.memberKey, v.Number)); got != events {
			t.Fatalf("the task of %q holds %d events, want %d", prompt, got, events)
		}
		return v.Number
	}
	read := func(n int64, query string) (*servertest.Response, page) {
		t.Helper()
		r := f.s.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d/transcript%s", n, query), f.memberKey, nil)
		var p page
		if r.Status == http.StatusOK {
			r.JSON(t, &p)
		}
		return r, p
	}
	seqs := func(p page) []int64 {
		var out []int64
		for _, e := range p.Events {
			out = append(out, e.Seq)
		}
		return out
	}
	next := func(p page) string {
		if p.NextAfter == nil {
			return "null"
		}
		return fmt.Sprint(*p.NextAfter)
	}

	seven := run("say 2", 7)
	for _, tc := range []struct {
		query string
		seqs  []int64
		next  string
	}{
		{"?limit=3", []int64{1, 2, 3}, "3"},
		{"?after=3&limit=3", []int64{4, 5, 6}, "6"},
		{"?after=6&limit=3", []int64{7}, "null"},
	} {
		r, p := read(seven, tc.query)
		if r.Status != http.StatusOK || !slices.Equal(seqs(p), tc.seqs) || next(p) != tc.next {
			t.Errorf("%s: %d, seqs %v, next_after %s; want %v and %s", tc.query, r.Status, seqs(p), next(p), tc.seqs, tc.next)
		}
	}
	r, _ := read(seven, "")
	var raw struct {
		Events []map[string]json.RawMessage `json:"events"`
	}
	r.JSON(t, &raw)
	for _, e := range raw.Events {
		if keys := sortedKeys(e); !slices.Equal(keys, []string{"at", "author", "data", "kind", "seq"}) {
			t.Fatalf("an event holds %v, want at, author, data, kind and seq", keys)
		}
	}

	six := run("say 1", 6)
	if _, p := read(six, "?after=3&limit=3"); !slices.Equal(seqs(p), []int64{4, 5, 6}) || p.NextAfter != nil {
		t.Errorf("the last full page: seqs %v, next_after %s; want [4 5 6] and null", seqs(p), next(p))
	}

	many := run("say 245", 250)
	if _, p := read(many, ""); len(p.Events) != 200 || next(p) != "200" {
		t.Errorf("no limit: %d events, next_after %s; want 200 and 200", len(p.Events), next(p))
	}
	if r, p := read(many, "?limit=500"); r.Status != http.StatusOK || len(p.Events) != 250 || p.NextAfter != nil {
		t.Errorf("limit=500: %d with %d events, want 200 with 250", r.Status, len(p.Events))
	}
	for _, q := range []string{"?limit=0", "?limit=501"} {
		if r, _ := read(many, q); r.Status != http.StatusBadRequest || r.ErrorMessage() != "limit must be 1 to 500" {
			t.Errorf("%s: %d %q, want 400 \"limit must be 1 to 500\"", q, r.Status, r.ErrorMessage())
		}
	}

	tool := run(`tool head -c 70000 /dev/zero | tr '\000' a`, 8)
	events := f.transcript(t, f.memberKey, tool)
	var output string
	for _, e := range ofKind(events, "tool") {
		if out, ok := e.Data["output"].(string); ok {
			output = out
		}
	}
	if output != strings.Repeat("a", 65536) {
		t.Errorf("the tool result holds %d bytes, want the first 65536 of 70000", len(output))
	}

	fields := map[string][][]string{
		"user":   {{"mode", "text"}},
		"agent":  {{"text"}},
		"tool":   {{"input", "name"}, {"output", "tool_use_id"}},
		"result": {{"duration_ms", "is_error", "subtype"}},
		"script": {{"exit_code", "name", "output_tail"}},
		"notice": {{"text"}},
	}
	seen := map[string]bool{}
	for _, e := range append(f.transcript(t, f.memberKey, seven), events...) {
		seen[e.Kind] = true
		keys := sortedKeys(e.Data)
		if !slices.ContainsFunc(fields[e.Kind], func(want []string) bool { return slices.Equal(keys, want) }) {
			t.Errorf("a %s event's data holds %v, want one of %v", e.Kind, keys, fields[e.Kind])
		}
		if !servertest.MillisUTC.MatchString(e.At) {
			t.Errorf("event %d at %q", e.Seq, e.At)
		}
		switch {
		case e.Kind == "user" && (e.Author == nil || *e.Author != f.memberID):
			t.Errorf("the prompt's author is %v, want the owner %s", e.Author, f.memberID)
		case e.Kind != "user" && e.Author != nil:
			t.Errorf("a %s event has the author %q, want null", e.Kind, *e.Author)
		}
	}
	for kind := range fields {
		if !seen[kind] {
			t.Errorf("no %s event was read", kind)
		}
	}
}
