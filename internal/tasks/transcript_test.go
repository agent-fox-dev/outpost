package tasks_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestTranscript_Pages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", scripts("true\n", "true\n"))
	// A secret named like Outpost's variables gives every start a notice.
	f.sealSecret(t, "team", "", "OUTPOST_X", "x", nil)

	// notice, setup, resume, the turn, the prompt, the agent's texts and
	// the result.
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

	seven := run("say 1", 7)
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

	eight := run("say 2", 8)
	if _, p := read(eight, "?after=4&limit=4"); !slices.Equal(seqs(p), []int64{5, 6, 7, 8}) || p.NextAfter != nil {
		t.Errorf("the last full page: seqs %v, next_after %s; want [5 6 7 8] and null", seqs(p), next(p))
	}

	many := run("say 244", 250)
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

	tool := run(`tool head -c 70000 /dev/zero | tr '\000' a`, 9)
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
		"turn":   {{"account", "by"}},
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

// answerOf is what the fake agent writes as agent events for a message
// that starts a turn: "say k" says "say 1" to "say k", anything else is
// echoed.
func answerOf(text string) []string {
	if k, ok := strings.CutPrefix(text, "say "); ok {
		n, _ := strconv.Atoi(k)
		out := []string{}
		for i := 1; i <= n; i++ {
			out = append(out, fmt.Sprintf("say %d", i))
		}
		return out
	}
	return []string{"echo: " + text}
}

func TestTranscript_OrderAndNumbering(t *testing.T) {
	fewChecks(t, 6)
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	// Answers of 0 to 3 agent events, and turns that take a while.
	texts := rapid.SampledFrom([]string{"say 0", "say 1", "say 2", "say 3", "sleep 0.05", "sleep 0.2"})
	type send struct {
		text, mode string
		delay      time.Duration
	}

	rapid.Check(t, func(rt *rapid.T) {
		prompt := texts.Draw(rt, "prompt")
		sends := rapid.SliceOfN(rapid.Custom(func(rt *rapid.T) send {
			return send{
				text:  texts.Draw(rt, "text"),
				mode:  rapid.SampledFrom([]string{"queue", "steer"}).Draw(rt, "mode"),
				delay: time.Duration(rapid.IntRange(0, 100).Draw(rt, "delay ms")) * time.Millisecond,
			}
		}), 1, 10).Draw(rt, "messages")

		n := f.create(t, f.memberKey, taskBody("web", prompt, nil)).Number
		for _, s := range sends {
			time.Sleep(s.delay)
			f.sendMessage(t, n, s.text, s.mode)
		}

		// Settled: every message reached the agent, and every turn it ran
		// has its result stored.
		var received []agenttest.Message
		var events []event
		eventually(t, fmt.Sprintf("task %d did not settle", n), func() bool {
			if f.stored(t, n, "state") != "idle" {
				return false
			}
			if received = f.received(t, n); len(received) != 1+len(sends) {
				return false
			}
			turns := 0
			for _, m := range received {
				if m.ResultWritten {
					turns++
				}
			}
			events = f.storedEvents(t, n)
			return len(ofKind(events, "result")) == turns
		})

		for i, e := range events {
			if e.Seq != int64(i+1) {
				rt.Fatalf("event %d of task %d has seq %d, want %d: the seqs are not 1..%d without gaps", i, n, e.Seq, i+1, len(events))
			}
		}

		// The user events are the messages in the order the agent read them.
		users := ofKind(events, "user")
		if len(users) != len(received) {
			rt.Fatalf("task %d holds %d user events, the agent read %d messages", n, len(users), len(received))
		}
		for i, u := range users {
			if u.Data["text"] != received[i].Text {
				rt.Fatalf("user event %d holds %q, the agent's message %d was %q", i, u.Data["text"], i, received[i].Text)
			}
		}

		// What the agent wrote, in order: each turn's answer, the messages
		// steered into it echoed, then its result; and the output each
		// message caused first.
		type turn struct {
			answer  []string
			steered []int
		}
		var turns []turn
		for i, m := range received {
			if m.ResultWritten || len(turns) == 0 {
				turns = append(turns, turn{answer: answerOf(m.Text), steered: []int{i}})
				continue
			}
			turns[len(turns)-1].steered = append(turns[len(turns)-1].steered, i)
		}
		var want []string
		causedAt := make([]int, len(received)) // the index in want of the output message i caused first
		for _, tu := range turns {
			causedAt[tu.steered[0]] = len(want)
			want = append(want, tu.answer...)
			for _, i := range tu.steered[1:] {
				causedAt[i] = len(want)
				want = append(want, "echo: "+received[i].Text)
			}
			want = append(want, "result")
		}
		var outputs []event
		var got []string
		for _, e := range events {
			switch e.Kind {
			case "agent":
				outputs = append(outputs, e)
				got = append(got, fmt.Sprint(e.Data["text"]))
			case "result":
				outputs = append(outputs, e)
				got = append(got, "result")
			}
		}
		if !slices.Equal(got, want) {
			rt.Fatalf("task %d's agent events are %q, want them in the order the agent wrote them: %q", n, got, want)
		}
		for i, u := range users {
			if first := outputs[causedAt[i]]; first.Seq < u.Seq {
				rt.Fatalf("the %s event %d of the turn of %q comes before its user event %d", first.Kind, first.Seq, received[i].Text, u.Seq)
			}
		}
		f.archived(t, n)
	})
}

func TestTranscript_GrowsWithNobodyConnected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)

	// A client of its own, whose connection is closed once the task is
	// created.
	transport := &http.Transport{}
	client := &http.Client{Transport: transport}
	data, err := json.Marshal(taskBody("web", "sleep 2", nil))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, f.s.URL+"/api/v1/tasks", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.memberKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var v view
	err = json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the task: status %d, %v", resp.StatusCode, err)
	}
	transport.CloseIdleConnections()

	// No request reaches the server from here on: the transcript is read
	// from the database.
	time.Sleep(3 * time.Second)
	eventually(t, "the transcript holds no answer and no result", func() bool {
		events := f.storedEvents(t, v.Number)
		return hasAgentText(events, "echo: sleep 2") && len(ofKind(events, "result")) == 1
	})
}

func TestTranscript_RestartEndsTheTurn(t *testing.T) {
	t.Parallel()
	const restarted = "the server restarted during this turn"
	configDir, dataDir := t.TempDir(), t.TempDir()
	f := newFixture(t, servertest.WithDirs(configDir, dataDir),
		servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 3 }))
	f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "cx")
	f.gitWorkspace(t, "web", scripts("", "true\n"))
	// The first setup of a task on slow takes 30 s; a later one does not.
	f.gitWorkspace(t, "slow", scripts(`[ -s "$HOME/slow-once" ] || { echo x > "$HOME/slow-once"; sleep 30; }`+"\n", ""))

	// Each agent's turn sleeps 30 s and writes no event before it ends:
	// the session ids are stored all the same.
	claude := f.create(t, f.memberKey, taskBody("web", "sleep 30", nil)).Number
	f.waitState(t, claude, "working")
	codex := f.create(t, f.memberKey, taskBody("web", "sleep 30", map[string]any{"agent": "codex", "model": "gpt-5"})).Number
	f.waitState(t, codex, "working")
	eventually(t, "the agents' session ids are not stored", func() bool {
		return f.stored(t, claude, "session_id") != "" && f.stored(t, codex, "agent_session_id") != ""
	})
	starting := f.create(t, f.memberKey, taskBody("slow", "hi", nil)).Number
	eventually(t, "the slow setup did not begin", func() bool {
		return f.eng.VolumeDir(containerName(starting)) != "" && f.volumeFile(t, starting, "home/slow-once") != ""
	})
	queued := f.create(t, f.memberKey, taskBody("web", "hi", nil))
	if queued.State != "queued" {
		t.Fatalf("the fourth task is %s, want queued behind the awake limit of 3", queued.State)
	}
	for n, want := range map[int64]string{claude: "working", codex: "working", starting: "starting"} {
		if got := f.stored(t, n, "state"); got != want {
			t.Fatalf("task %d is %s before the restart, want %s", n, got, want)
		}
	}
	sessionID, threadID := f.stored(t, claude, "session_id"), f.stored(t, codex, "agent_session_id")

	g := f.restart(t, configDir, dataDir, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 4 }))

	for _, n := range []int64{claude, codex} {
		eventually(t, fmt.Sprintf("task %d is not idle with the notice last", n), func() bool {
			if g.stored(t, n, "state") != "idle" {
				return false
			}
			events := g.transcript(t, g.memberKey, n)
			last := events[len(events)-1]
			return last.Kind == "notice" && last.Data["text"] == restarted
		})
		containers := g.containersOf(n)
		if len(containers) != 2 || !containers[0].Removed || containers[1].Removed {
			t.Fatalf("task %d's containers %+v, want the old one removed and a new one", n, containers)
		}
		if resume := g.scriptExecs(n, resumePath); len(resume) != 2 {
			t.Fatalf("task %d ran resume %d times, want again after the restart", n, len(resume))
		}
	}
	for _, n := range []int64{starting, queued.Number} {
		eventually(t, fmt.Sprintf("task %d was not started after the restart", n), func() bool {
			return g.stored(t, n, "state") == "idle" && hasAgentText(g.transcript(t, g.memberKey, n), "echo: hi")
		})
	}
	if containers := g.containersOf(starting); len(containers) != 2 || !containers[0].Removed {
		t.Fatalf("the starting task's containers %+v, want the old one removed and a new one", containers)
	}
	// Only the agents of the two tasks that sent their prompts after the
	// restart run: the interrupted ones are gone with their containers.
	eventually(t, fmt.Sprintf("the engine runs %d execs, want the 2 new agents", g.eng.Running()), func() bool {
		return g.eng.Running() == 2
	})

	g.sendMessage(t, claude, "again", "")
	eventually(t, "the claude task did not answer again", func() bool {
		return hasAgentText(g.transcript(t, g.memberKey, claude), "echo: again")
	})
	if args := g.lastAgentRun(t, claude).Args; !slices.Contains(args, "--resume") || !slices.Contains(args, sessionID) {
		t.Fatalf("claude ran with %q, want --resume %s", args, sessionID)
	}
	g.sendMessage(t, codex, "again", "")
	eventually(t, "the codex task did not answer again", func() bool {
		return hasAgentText(g.transcript(t, g.memberKey, codex), "echo: again")
	})
	if args := g.lastAgentRun(t, codex).Args; len(args) < 2 || args[1] != "resume" || !slices.Contains(args, threadID) {
		t.Fatalf("codex ran with %q, want exec resume %s", args, threadID)
	}
}

func TestTranscript_RestartBeforeASessionSendsThePromptAgain(t *testing.T) {
	t.Parallel()
	const restarted = "the server restarted during this turn"
	configDir, dataDir := t.TempDir(), t.TempDir()
	f := newFixture(t, servertest.WithDirs(configDir, dataDir))
	f.s.ConnectAccount(t, f.memberKey, "codex", "api_key", "cx")
	f.gitWorkspace(t, "web", scripts("", "true\n"))

	n := f.create(t, f.memberKey, taskBody("web", "sleep 6", map[string]any{"agent": "codex", "model": "gpt-5"})).Number
	f.waitState(t, n, "working")
	eventually(t, "the thread id is not stored", func() bool { return f.stored(t, n, "agent_session_id") != "" })
	// As if the server stopped before Codex started its thread.
	if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_tasks SET agent_session_id = '' WHERE number = ?`, n); err != nil {
		t.Fatal(err)
	}

	g := f.restart(t, configDir, dataDir)
	eventually(t, "the prompt was not answered after the restart", func() bool {
		return g.stored(t, n, "state") == "idle" && hasAgentText(g.transcript(t, g.memberKey, n), "echo: sleep 6")
	})
	var kinds []string
	for _, e := range g.transcript(t, g.memberKey, n) {
		if e.Kind == "user" || e.Kind == "notice" && e.Data["text"] == restarted {
			kinds = append(kinds, e.Kind)
		}
	}
	if !slices.Equal(kinds, []string{"user", "notice", "user"}) {
		t.Fatalf("the prompt and the notice are %q, want the prompt, the notice and the prompt again", kinds)
	}
	if args := g.lastAgentRun(t, n).Args; len(args) < 2 || args[1] == "resume" {
		t.Fatalf("codex ran with %q after the restart, want a new session", args)
	}
	if g.stored(t, n, "prompt_sent") != "1" || g.stored(t, n, "agent_session_id") == "" {
		t.Fatal("the prompt sent again is not recorded with its new session")
	}
}
