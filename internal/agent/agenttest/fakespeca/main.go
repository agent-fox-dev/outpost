// Command fakespeca stands in for speca in tests. It prints the version
// in the file "version" beside its executable for --version, and serves
// the calls Outpost makes on a package of the spec root .specs in the
// current directory:
//
//	speca <NN> --validate       {ok, result: {spec_dir, valid, validation: {errors: [{check, message}]}}},
//	                            failing each rule named on a line of $HOME/.fake-validate
//	speca <NN> --status active  activates the package as speca does: prd.md's
//	                            status and intent_hash, the render and progress.json
//	speca <NN>                  {ok, result: {spec_dir, spec_id, spec_name, title, status, depends_on,
//	                            tasks: [{id, title, state}]}}: depends_on the specs of tasks.json's
//	                            dependencies, the tasks those of tasks.json with their states in
//	                            progress.json's array {tasks: [{id, state}]}, pending when absent
//	speca <NN> --gate full --timeout <d>
//	                            {ok, result: {gate: {level, verdict, reason, commands: [{name, exit_code, tail}]}}}:
//	                            the next entry of $HOME/.fake-gate, a JSON array of {verdict, reason,
//	                            commands, exit, error} taken in order (counted in .fake-gate.used),
//	                            waiting up to 30 s for one; an entry with exit answers {ok: false,
//	                            error: {stage, message: error}} and exits with it. Each run writes a
//	                            marker in $XDG_STATE_HOME and fails "state not empty" when it finds one.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		exe, err := os.Executable()
		if err != nil {
			return fail("speca: %v", err)
		}
		v, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "version"))
		if err != nil {
			return fail("speca: %v", err)
		}
		fmt.Println(strings.TrimRight(string(v), "\n"))
		return 0
	}
	if len(args) == 0 {
		return fail("speca: no package named")
	}
	dir, err := find(args[0])
	if err != nil {
		return answerError("resolve", err.Error(), 2)
	}
	switch {
	case len(args) == 1:
		return status(dir)
	case len(args) == 2 && args[1] == "--validate":
		return validate(dir)
	case len(args) == 3 && args[1] == "--status" && args[2] == "active":
		return activate(dir)
	case len(args) == 5 && args[1] == "--gate" && args[2] == "full" && args[3] == "--timeout":
		return gate()
	}
	return fail("speca: the fake does not take %q", strings.Join(args, " "))
}

func fail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	return 1
}

// answer writes speca's envelope of a result.
func answer(result map[string]any) int {
	out, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	fmt.Println(string(out))
	return 0
}

func answerError(stage, message string, code int) int {
	out, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]any{"stage": stage, "message": message}})
	fmt.Println(string(out))
	return code
}

// find resolves a package by its number or directory name under .specs.
func find(ref string) (string, error) {
	ref = strings.TrimPrefix(strings.TrimSuffix(ref, "/"), ".specs/")
	entries, err := os.ReadDir(".specs")
	if err != nil {
		return "", fmt.Errorf("no spec root .specs")
	}
	for _, e := range entries {
		if e.IsDir() && (e.Name() == ref || strings.HasPrefix(e.Name(), ref+"_")) {
			return filepath.Join(".specs", e.Name()), nil
		}
	}
	return "", fmt.Errorf("%s names no spec package", ref)
}

var frontField = regexp.MustCompile(`(?m)^(spec_id|spec_name|title|status|intent_hash): *"?([^"\n]*)"?$`)

// front reads the fields of prd.md's frontmatter.
func front(dir string) (map[string]string, string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "prd.md"))
	if err != nil {
		return nil, "", err
	}
	fields := map[string]string{}
	for _, m := range frontField.FindAllStringSubmatch(string(data), -1) {
		if _, seen := fields[m[1]]; !seen {
			fields[m[1]] = m[2]
		}
	}
	return fields, string(data), nil
}

func status(dir string) int {
	f, _, err := front(dir)
	if err != nil {
		return answerError("load", err.Error(), 1)
	}
	var plan struct {
		Dependencies []struct {
			Spec string `json:"spec"`
		} `json:"dependencies"`
		Tasks []struct {
			ID    int    `json:"id"`
			Title string `json:"title"`
		} `json:"tasks"`
	}
	if data, err := os.ReadFile(filepath.Join(dir, "tasks.json")); err == nil {
		if err := json.Unmarshal(data, &plan); err != nil {
			return answerError("load", "tasks.json: "+err.Error(), 1)
		}
	}
	// progress.json holds the tasks' states as an array; an earlier
	// object form, or none, leaves every task pending.
	var progress struct {
		Tasks json.RawMessage `json:"tasks"`
	}
	states := map[int]string{}
	if data, err := os.ReadFile(filepath.Join(dir, "progress.json")); err == nil && json.Unmarshal(data, &progress) == nil {
		var list []struct {
			ID    int    `json:"id"`
			State string `json:"state"`
		}
		if json.Unmarshal(progress.Tasks, &list) == nil {
			for _, t := range list {
				states[t.ID] = t.State
			}
		}
	}
	deps := []string{}
	for _, d := range plan.Dependencies {
		deps = append(deps, d.Spec)
	}
	tasks := []map[string]any{}
	for _, t := range plan.Tasks {
		state := states[t.ID]
		if state == "" {
			state = "pending"
		}
		tasks = append(tasks, map[string]any{"id": t.ID, "title": t.Title, "state": state})
	}
	return answer(map[string]any{"spec_dir": dir, "spec_id": f["spec_id"], "spec_name": f["spec_name"],
		"title": f["title"], "status": f["status"], "depends_on": deps, "tasks": tasks})
}

func validate(dir string) int {
	if _, _, err := front(dir); err != nil {
		return answerError("load", err.Error(), 1)
	}
	errs := []map[string]string{}
	if data, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".fake-validate")); err == nil {
		for _, rule := range strings.Fields(string(data)) {
			errs = append(errs, map[string]string{"check": rule, "message": "rule " + rule + " fails"})
		}
	}
	return answer(map[string]any{"spec_dir": dir, "valid": len(errs) == 0,
		"validation": map[string]any{"valid": len(errs) == 0, "error_count": len(errs), "errors": errs}})
}

func activate(dir string) int {
	f, prd, err := front(dir)
	if err != nil {
		return answerError("load", err.Error(), 1)
	}
	if f["status"] != "draft" {
		return answerError("status", "the package is "+f["status"]+", not draft", 1)
	}
	sum := sha256.Sum256([]byte(prd))
	hash := hex.EncodeToString(sum[:])
	prd = strings.Replace(prd, `status: "draft"`, `status: "active"`, 1)
	prd = regexp.MustCompile(`(?m)^intent_hash: .*$`).ReplaceAllString(prd, `intent_hash: "`+hash+`"`)
	if err := os.WriteFile(filepath.Join(dir, "prd.md"), []byte(prd), 0o644); err != nil {
		return answerError("write", err.Error(), 1)
	}
	// The library writes the requirements again in its own encoding.
	if data, err := os.ReadFile(filepath.Join(dir, "requirements.json")); err == nil {
		var v any
		if json.Unmarshal(data, &v) == nil {
			out, _ := json.MarshalIndent(v, "", "  ")
			_ = os.WriteFile(filepath.Join(dir, "requirements.json"), append(out, '\n'), 0o644)
		}
	}
	render := "# " + f["title"] + "\n\nstatus: active\n"
	if err := os.WriteFile(filepath.Join(dir, "spec.md"), []byte(render), 0o644); err != nil {
		return answerError("write", err.Error(), 1)
	}
	progress, _ := json.MarshalIndent(map[string]any{
		"spec_id": f["spec_id"], "spec_name": f["spec_name"], "schema_version": 3,
		"updated_at": time.Now().UTC().Format(time.RFC3339), "activation": map[string]any{"intent_hash": hash},
		"tasks": []any{},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "progress.json"), append(progress, '\n'), 0o644); err != nil {
		return answerError("write", err.Error(), 1)
	}
	return answer(map[string]any{"spec_dir": dir, "status": "active", "intent_hash": hash})
}

// gateMarker is the file each gate run leaves in XDG_STATE_HOME, where
// speca would record a pass it reuses.
const gateMarker = "fake-speca-gate-ran"

// gateWait is how long the gate waits for an entry of its queue.
const gateWait = 30 * time.Second

// gateEntry is an entry of the gate's queue in $HOME/.fake-gate.
type gateEntry struct {
	Verdict  string `json:"verdict"`
	Reason   string `json:"reason,omitempty"`
	Commands []struct {
		Name     string `json:"name"`
		ExitCode *int   `json:"exit_code,omitempty"`
		Tail     string `json:"tail,omitempty"`
	} `json:"commands,omitempty"`
	Exit  int    `json:"exit,omitempty"`
	Error string `json:"error,omitempty"`
}

// gate answers the next entry of the gate's queue, after checking that
// XDG_STATE_HOME holds no earlier run's state.
func gate() int {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		return gateResult(map[string]any{"verdict": "fail",
			"commands": []any{map[string]any{"name": "all_tests", "exit_code": 1, "tail": "XDG_STATE_HOME is not set"}}})
	}
	marker := filepath.Join(state, gateMarker)
	if _, err := os.Stat(marker); err == nil {
		return gateResult(map[string]any{"verdict": "fail",
			"commands": []any{map[string]any{"name": "all_tests", "exit_code": 1, "tail": "state not empty"}}})
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return answerError("gate", err.Error(), 1)
	}
	if err := os.WriteFile(marker, []byte("ran\n"), 0o644); err != nil {
		return answerError("gate", err.Error(), 1)
	}
	entry, err := nextGate()
	if err != nil {
		return answerError("gate", err.Error(), 1)
	}
	if entry.Exit != 0 {
		return answerError("gate", entry.Error, entry.Exit)
	}
	g := map[string]any{"level": "full", "verdict": entry.Verdict}
	if entry.Reason != "" {
		g["reason"] = entry.Reason
	}
	if entry.Commands != nil {
		g["commands"] = entry.Commands
	} else {
		g["commands"] = []any{}
	}
	return gateResult(g)
}

func gateResult(g map[string]any) int {
	return answer(map[string]any{"gate": g})
}

// nextGate takes the next entry of the gate's queue in HOME, counting the
// entries taken in a file beside it, and waits up to gateWait for one when
// the queue is used up.
func nextGate() (gateEntry, error) {
	path := filepath.Join(os.Getenv("HOME"), ".fake-gate")
	deadline := time.Now().Add(gateWait)
	for {
		var entries []gateEntry
		if data, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(data, &entries); err != nil {
				return gateEntry{}, fmt.Errorf("the gate's queue is not JSON: %w", err)
			}
		}
		used := 0
		if data, err := os.ReadFile(path + ".used"); err == nil {
			if _, err := fmt.Sscan(strings.TrimSpace(string(data)), &used); err != nil {
				return gateEntry{}, fmt.Errorf("the gate's counter is not a number: %w", err)
			}
		}
		if used < len(entries) {
			if err := os.WriteFile(path+".used", []byte(fmt.Sprint(used+1)), 0o644); err != nil {
				return gateEntry{}, err
			}
			return entries[used], nil
		}
		if time.Now().After(deadline) {
			return gateEntry{}, fmt.Errorf("no entry in .fake-gate")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
