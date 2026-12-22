package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
)

// The fake implementer's own outcomes, which af-impl does not have.
const (
	outcomePushStale = "push_stale"
	outcomeNoResult  = "no_result"
	outcomeMaxTurns  = "max_turns"
)

// subtypeMaxTurns is the result subtype of a turn that reached its limit.
const subtypeMaxTurns = "error_max_turns"

// implement is the fake af-impl: it takes the next entry of the queue in
// HOME, waiting for one while the queue is used up, and does what it
// says in the package the prompt names. It answers its last text and the
// subtype of an error result, "" for none.
func implement(text string) (string, string) {
	args := strings.Fields(strings.SplitN(text, "\n", 2)[0])
	var dir, result string
	mode := "no_merge"
	if len(args) > 1 {
		dir = args[1]
	}
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--rework":
			mode = "rework"
			i++
		case "--result":
			if i+1 < len(args) {
				result = onHost(args[i+1])
				i++
			}
		}
	}
	entry, err := nextAfImpl()
	if err != nil {
		return "af-impl: " + err.Error(), ""
	}
	time.Sleep(time.Duration(entry.Sleep * float64(time.Second)))
	outcome := entry.Outcome
	if outcome == "" {
		outcome = "complete"
		if mode == "rework" {
			outcome = "reworked"
		}
	}
	if outcome == outcomeMaxTurns {
		return "af-impl: the turn limit was reached", subtypeMaxTurns
	}
	if err := writeFiles(entry.Files); err != nil {
		return "af-impl: " + err.Error(), ""
	}
	if outcome == outcomePushStale {
		commitAll("feat: the work")
	}
	if err := markTasks(dir, entry.Done); err != nil {
		return "af-impl: " + err.Error(), ""
	}
	commitAll("chore: record the tasks")
	head := revParse("HEAD")
	if outcome == outcomePushStale {
		head = revParse("HEAD~1")
	}
	pushes := false
	switch outcome {
	case "complete", "complete_with_open_items", "parked", "gate_failed", "reworked", outcomePushStale:
		pushes = true
	}
	if pushes {
		// The agent may have no credential for the hub; Outpost pushes
		// the head the result names.
		_ = git("push", "--quiet", "origin", head+":refs/heads/"+revParseAbbrev())
	}
	if outcome == outcomeNoResult {
		return "af-impl: " + outcome, ""
	}
	reported := outcome
	if outcome == outcomePushStale {
		reported = "complete"
	}
	res := map[string]any{"skill": "af-impl", "mode": mode, "outcome": reported, "pushed": pushes, "head": head,
		"branch": revParseAbbrev(), "replies": replies(entry.Replies)}
	if outcome == "push_failed" {
		res["reason"] = "the push was refused"
	}
	if result != "" {
		data, _ := json.Marshal(res)
		if err := os.MkdirAll(filepath.Dir(result), 0o755); err != nil {
			return "af-impl: " + err.Error(), ""
		}
		if err := os.WriteFile(result, data, 0o644); err != nil {
			return "result file not written: " + err.Error(), ""
		}
	}
	return "af-impl: " + reported, ""
}

func replies(r []agenttest.AfImplReply) []agenttest.AfImplReply {
	if r == nil {
		return []agenttest.AfImplReply{}
	}
	return r
}

// writeFiles writes each file under the working directory; a nil
// content deletes it.
func writeFiles(files map[string]*string) error {
	for name, content := range files {
		if content == nil {
			if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(name, []byte(*content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// markTasks records the tasks of the package dir in its progress.json as
// done says: true every task done, "in_progress" the first task in
// progress, anything else nothing.
func markTasks(dir string, done any) error {
	if done != true && done != "in_progress" {
		return nil
	}
	var tasks struct {
		Tasks []struct {
			ID int `json:"id"`
		} `json:"tasks"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "tasks.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &tasks); err != nil {
		return fmt.Errorf("%s/tasks.json: %w", dir, err)
	}
	progress := map[string]any{}
	if data, err := os.ReadFile(filepath.Join(dir, "progress.json")); err == nil {
		_ = json.Unmarshal(data, &progress)
	}
	states := map[int]string{}
	if list, ok := progress["tasks"].([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				id, _ := m["id"].(float64)
				state, _ := m["state"].(string)
				states[int(id)] = state
			}
		}
	}
	for i, t := range tasks.Tasks {
		switch {
		case done == true:
			states[t.ID] = "done"
		case i == 0:
			states[t.ID] = "in_progress"
		}
	}
	list := []map[string]any{}
	for _, t := range tasks.Tasks {
		if s := states[t.ID]; s != "" {
			list = append(list, map[string]any{"id": t.ID, "state": s})
		}
	}
	progress["tasks"] = list
	out, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "progress.json"), append(out, '\n'), 0o644)
}

// commitAll commits every change of the working tree, when there is one.
func commitAll(message string) {
	_ = git("add", "-A")
	if exec.Command("git", "diff", "--cached", "--quiet").Run() == nil {
		return
	}
	_ = git("-c", "user.name=fake", "-c", "user.email=fake@agent.test", "commit", "--quiet", "-m", message)
}

func revParse(rev string) string {
	out, err := exec.Command("git", "rev-parse", rev).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func revParseAbbrev() string {
	out, err := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// nextAfImpl takes the next entry of the fake implementer's queue,
// counting the entries taken in a file beside it, and waits up to
// agenttest.AfImplWait for one when the queue is used up.
func nextAfImpl() (agenttest.AfImpl, error) {
	path := filepath.Join(home(), agenttest.AfImplFile)
	deadline := time.Now().Add(agenttest.AfImplWait)
	for {
		var entries []agenttest.AfImpl
		if data, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(data, &entries); err != nil {
				return agenttest.AfImpl{}, fmt.Errorf("the queue is not JSON: %w", err)
			}
		}
		used := 0
		if data, err := os.ReadFile(path + ".used"); err == nil {
			if _, err := fmt.Sscan(strings.TrimSpace(string(data)), &used); err != nil {
				return agenttest.AfImpl{}, fmt.Errorf("the queue's counter is not a number: %w", err)
			}
		}
		if used < len(entries) {
			if err := os.WriteFile(path+".used", []byte(fmt.Sprint(used+1)), 0o644); err != nil {
				return agenttest.AfImpl{}, err
			}
			return entries[used], nil
		}
		if time.Now().After(deadline) {
			return agenttest.AfImpl{}, fmt.Errorf("no entry in %s", agenttest.AfImplFile)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
