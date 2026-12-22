package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
)

// notePrompt appends the prompt to the prompts file in HOME.
func notePrompt(text string) {
	f, err := os.OpenFile(filepath.Join(home(), agenttest.PromptsFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\n\x1e\n", text)
}

// reviewFirstLine begins the prompt of a reviewer session of a package,
// and reviewVersionFirstLine that of a version of its implementation.
const (
	reviewFirstLine        = "Review the specification package"
	reviewVersionFirstLine = "Review the implementation of the specification package"
)

// planOrReview answers a planner's, an implementer's or a reviewer's
// prompt with the subtype of an error result ("" for none), and reports
// whether the prompt was one.
func planOrReview(text string) (answer, subtype string, ok bool) {
	first, _, _ := strings.Cut(text, "\n")
	switch {
	case strings.HasPrefix(text, "/af-spec "):
		return plan(text), "", true
	case strings.HasPrefix(text, "/af-impl "):
		answer, subtype := implement(text)
		return answer, subtype, true
	case strings.TrimSpace(first) == reviewFirstLine || strings.TrimSpace(first) == reviewVersionFirstLine:
		return reviewPackage(), "", true
	}
	return "", "", false
}

// plan is the fake af-spec: it follows the script in HOME, writing the
// fixture package as .specs/<NN>_greeting, committing and pushing it, and
// writes the result file.
func plan(text string) string {
	args := strings.Fields(strings.SplitN(text, "\n", 2)[0])
	var number, result, findings, revised string
	if len(args) > 1 && strings.HasPrefix(args[1], ".specs/") {
		// A revision names the draft package instead of the item's text.
		revised = args[1]
		number, _, _ = strings.Cut(filepath.Base(revised), "_")
	}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--findings":
			if i+1 < len(args) {
				findings = args[i+1]
				i++
			}
		case "--number":
			if i+1 < len(args) {
				number = args[i+1]
				i++
			}
		case "--result":
			if i+1 < len(args) {
				result = args[i+1]
				i++
			}
		}
	}
	result = onHost(result)
	var script agenttest.AfSpec
	if data, err := os.ReadFile(filepath.Join(home(), agenttest.AfSpecFile)); err == nil {
		if err := json.Unmarshal(data, &script); err != nil {
			return "af-spec: the script is not JSON: " + err.Error()
		}
	}
	time.Sleep(time.Duration(script.Sleep * float64(time.Second)))
	outcome := script.Outcome
	if outcome == "" {
		outcome = "written"
	}
	if status, err := exec.Command("git", "status", "--porcelain").Output(); err == nil && len(status) > 0 &&
		!strings.HasPrefix(outcome, "refused_") {
		// af-spec refuses a working tree with changes.
		outcome, script.Reason = "refused_dirty", "the working tree has uncommitted changes"
	}
	name := number + "_" + agenttest.PackageName
	res := map[string]any{"skill": "af-spec", "mode": "unattended", "outcome": outcome}
	if script.Reason != "" {
		res["reason"] = script.Reason
	}
	if revised != "" && !strings.HasPrefix(outcome, "refused_") {
		data, err := os.ReadFile(onHost(findings))
		var list []map[string]any
		if err != nil || json.Unmarshal(data, &list) != nil || len(list) == 0 {
			outcome, res["outcome"], res["reason"] = "refused_findings", "refused_findings", "the findings file does not parse"
		}
	}
	if revised != "" && !strings.HasPrefix(outcome, "refused_") {
		if err := revise(revised, findings); err != nil {
			return "af-spec: " + err.Error()
		}
		if err := commitSpecs("docs: revise " + filepath.Base(revised)); err != nil {
			return "af-spec: " + err.Error()
		}
	}
	if revised == "" && !strings.HasPrefix(outcome, "refused_") {
		if script.Fixture != "none" {
			if err := writePackage(filepath.Join(".specs", name), number); err != nil {
				return "af-spec: " + err.Error()
			}
			if !script.Dirty {
				if err := commitSpecs("docs: specify " + name); err != nil {
					return "af-spec: " + err.Error()
				}
			}
		}
	}
	if !strings.HasPrefix(outcome, "refused_") {
		pushed := git("push", "--quiet", "origin", "HEAD") == nil
		if !pushed && outcome == "written" {
			outcome, res["outcome"], res["reason"] = "push_failed", "push_failed", "the push was refused"
		}
		res["pushed"] = pushed
		title := script.Title
		if title == "" {
			title = "Greet the reader"
		}
		res["package"] = map[string]any{"spec_dir": ".specs/" + name, "spec_id": number, "spec_name": agenttest.PackageName,
			"title": title, "status": "draft", "profile": "full"}
		res["decisions"], res["escalated"] = []any{}, []any{}
		scopes := script.RemainingScopes
		if scopes == nil {
			scopes = []agenttest.Scope{}
		}
		res["remaining_scopes"] = scopes
		res["activate_with"] = "speca " + number + " --status active"
	}
	if head, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
		res["head"] = strings.TrimSpace(string(head))
	}
	if branch, err := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		res["branch"] = strings.TrimSpace(string(branch))
	}
	if !script.NoResult && result != "" {
		data, _ := json.Marshal(res)
		if err := os.MkdirAll(filepath.Dir(result), 0o755); err != nil {
			return "af-spec: " + err.Error()
		}
		if err := os.WriteFile(result, data, 0o644); err != nil {
			return "result file not written: " + err.Error()
		}
	}
	return "af-spec: " + outcome
}

// revise notes in the draft package dir's PRD that it was revised from
// the findings file.
func revise(dir, findings string) error {
	f, err := os.OpenFile(filepath.Join(dir, "prd.md"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n<!-- revised from %s -->\n", filepath.Base(findings))
	return err
}

// writePackage writes the fixture package numbered NN into dir.
func writePackage(dir, number string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, content := range agenttest.PackageFiles() {
		content = strings.ReplaceAll(content, `"spec_id": "00"`, `"spec_id": "`+number+`"`)
		content = strings.ReplaceAll(content, `spec_id: "00"`, `spec_id: "`+number+`"`)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// git runs git in the current directory.
func git(args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

// commitSpecs commits the spec root with the message, and nothing when no
// file of it changed.
func commitSpecs(msg string) error {
	if err := git("add", ".specs"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if git("diff", "--cached", "--quiet") == nil {
		return nil
	}
	if err := git("-c", "user.name=fake", "-c", "user.email=fake@agent.test", "commit", "--quiet", "-m", msg); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}

// reviewPackage answers the next entry of the review file in HOME, and
// agrees when there is none.
func reviewPackage() string {
	path := filepath.Join(home(), agenttest.ReviewFile)
	var answers []agenttest.ReviewAnswer
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &answers); err != nil {
			return "review: the file is not JSON: " + err.Error()
		}
	}
	used := 0
	if data, err := os.ReadFile(path + ".used"); err == nil {
		if _, err := fmt.Sscan(string(data), &used); err != nil {
			return "review: the counter is not a number: " + err.Error()
		}
	}
	if used >= len(answers) {
		return `{"verdict":"agree","findings":[]}`
	}
	_ = os.WriteFile(path+".used", []byte(fmt.Sprint(used+1)), 0o644)
	a := answers[used]
	if a.Raw != "" {
		return a.Raw
	}
	if a.Findings == nil {
		a.Findings = []agenttest.ReviewFinding{}
	}
	data, _ := json.Marshal(map[string]any{"verdict": a.Verdict, "findings": a.Findings})
	return string(data)
}

// volumeHome begins the paths of the agent's HOME in a session's container.
const volumeHome = "/outpost/home/"

// onHost is the path a prompt names in the container's HOME, where the
// agent runs: on the local engine HOME is a directory of the host, which
// the prompt's text does not name.
func onHost(path string) string {
	if rest, ok := strings.CutPrefix(path, volumeHome); ok {
		return filepath.Join(home(), rest)
	}
	return path
}
