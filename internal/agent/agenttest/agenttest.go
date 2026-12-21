// Package agenttest gives tests a fake coding agent that speaks Claude
// Code's stream-json and Codex's exec --json as the real CLIs do, so that a
// task's session runs on the local engine without a model.
//
// Install builds the fake agent (package fakeagent) as the commands claude
// and codex into a directory for enginetest.Local.PathDirs. Called as
// claude it takes the driver's flags (-p, --input-format stream-json,
// --output-format stream-json, --verbose, --permission-mode, --model,
// --mcp-config, --settings, --setting-sources, and --session-id <uuid> for
// a new session or --resume <uuid> for one it started before), writes the system init line with the session id, and
// answers each user line on its standard input with a turn: assistant
// lines, then one result line. A line on standard input of any other shape
// than the driver's user line is answered with a result whose is_error is
// true. A line that arrives during a turn is steered into it: the turn
// answers it too before its result. Called as codex it takes `exec
// [resume <thread id>] --json --dangerously-bypass-approvals-and-sandbox
// --model <model> [--] <message>`, reads its standard input to the end,
// and writes thread.started with its thread id, turn.started, the turn's
// items and turn.completed.
//
// A message is answered "echo: <message>", except these, whose answer
// comes before the echo:
//
//	sleep N    sleeps N seconds (a decimal) first
//	late N     sleeps N seconds as sleep does, but a line that arrives
//	           meanwhile is not steered into the turn: it waits for the
//	           turn's result and then starts a turn of its own, as Claude
//	           Code does with a line that comes just after a result
//	           (claude; codex sleeps)
//	tool CMD   runs CMD with sh -c as a tool call (Bash, or a
//	           command_execution), its output the call's result
//	tool NAME JSON
//	           (claude) makes the call of the tool NAME with the input JSON:
//	           the PreToolUse hooks of --settings run first, with the call
//	           on their standard input, and a hook's deny (or exit code 2)
//	           skips the call, its reason the call's result; else Bash runs
//	           its command, Write and NotebookEdit write their file (a path
//	           under /outpost/ is under $OUTPOST_FAKE_ROOT, by default the
//	           directory above $HOME) and any other tool does nothing.
//	           A message of such calls is split into them at " ; ", which
//	           no JSON may hold
//	say N      answers N agent texts "say 1" … "say N" and no echo
//	fail       ends the turn with an error result (codex: turn.failed)
//	exit N     writes two lines to standard error and exits N with no result
//	mcp T ARGS calls the tool T with the JSON object ARGS on the MCP server
//	           outpost the agent was configured with (claude: --mcp-config,
//	           its headersHelper run for the headers; codex: config.toml,
//	           the bearer token from the variable it names), several calls
//	           separated by " ; "; it records each call and answers
//	           "mcp: " and the answers' bodies
//
// Called as claude -p <prompt> --output-format json it is the guard's
// reviewer: it prints one result object, as `claude -p --output-format
// json` does, whose result text holds the verdict written in
// $HOME/.fake-reviewer: allow (the default), refuse, garbage (text with no
// verdict), hang (it never answers) or allow-after <duration>.
//
// Every process appends a run to the record $HOME/fakeagent.json (Record),
// and each message it reads to that run, with the time, whether the agent
// was idle (every turn so far had written its result) when it came, and
// which ports of .agents/services.yaml accepted a connection.
//
// Called as fakeweb PORT it is a web service for a task's services: it
// listens on PORT of every interface and answers a request with status
// 200 (or N for a path /status/N, after N seconds for a path /sleep/N),
// the header X-Fake-Web: PORT and the body "<method> <path and query>\n"
// followed by the request's body.
package agenttest

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

// RecordFile is the name of the fake agent's record in its HOME.
const RecordFile = "fakeagent.json"

// Record is the fake agent's record: one run per process, in order.
type Record struct {
	Runs []RecordedRun `json:"runs"`
}

// RecordedRun is one process of the fake agent.
type RecordedRun struct {
	// Agent is claude or codex.
	Agent string `json:"agent"`
	// Args are the arguments after the command's name.
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
	UID  int               `json:"uid"`
	GID  int               `json:"gid"`
	Cwd  string            `json:"cwd"`
	// StartedAt is when the process started.
	StartedAt time.Time `json:"started_at"`
	Messages  []Message `json:"messages"`
	// MCP are the tool calls the prompt command mcp made, in order.
	MCP []MCPCall `json:"mcp,omitempty"`
}

// MCPCall is one tools/call the fake agent sent to the configured MCP
// server, and the answer.
type MCPCall struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	// Status is the HTTP status; 0 when no answer came, with Error.
	Status int    `json:"status"`
	Answer string `json:"answer"`
	Error  string `json:"error,omitempty"`
}

// Message is one message the fake agent read: a line on Claude Code's
// standard input, or Codex's prompt.
type Message struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
	// ResultWritten is true when no turn was running as the message came,
	// false for a message steered into a running turn.
	ResultWritten bool `json:"result_written"`
	// Ports are the ports .agents/services.yaml, in the agent's working
	// directory, declares when the message came, each with whether it
	// accepted a TCP connection on the loopback interface.
	Ports map[int]bool `json:"ports,omitempty"`
}

// ReadRecord reads the record in the fake agent's home directory; a home
// without one answers an empty record.
func ReadRecord(home string) (Record, error) {
	var r Record
	data, err := os.ReadFile(filepath.Join(home, RecordFile))
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(data, &r)
	return r, err
}

var (
	installOnce sync.Once
	installDir  string
	installErr  error
)

// Install returns a directory holding the fake agent as claude and codex,
// and as fakeweb.
// It is built once per test process, into a directory of the system's
// temporary directory named after its source, which later processes reuse
// until the source changes.
func Install(t testing.TB) string {
	t.Helper()
	installOnce.Do(func() { installDir, installErr = build() })
	if installErr != nil {
		t.Fatalf("building the fake agent: %v", installErr)
	}
	return installDir
}

func build() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("no source path")
	}
	here := filepath.Dir(file)
	src := filepath.Join(here, "fakeagent")
	h := sha256.New()
	fmt.Fprintln(h, runtime.Version(), os.Getenv("GOFLAGS"))
	// The fake is built from its own files, this package's and the fixture
	// package it embeds.
	sources, err := filepath.Glob(filepath.Join(src, "*.go"))
	if err != nil {
		return "", err
	}
	fixtures, err := filepath.Glob(filepath.Join(here, "testdata", "package", "*"))
	if err != nil {
		return "", err
	}
	for _, f := range append(append([]string{file}, sources...), fixtures...) {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		fmt.Fprintln(h, filepath.Base(f))
		h.Write(data)
	}
	dir := filepath.Join(os.TempDir(), "outpost-fakeagent-"+hex.EncodeToString(h.Sum(nil))[:16])
	if installed(dir) {
		return dir, nil
	}
	tmp, err := os.MkdirTemp(os.TempDir(), "outpost-fakeagent-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	claude := filepath.Join(tmp, "claude")
	cmd := exec.Command("go", "build", "-o", claude, ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build: %v\n%s", err, out)
	}
	for _, name := range []string{"codex", "fakeweb"} {
		if err := copyFile(claude, filepath.Join(tmp, name)); err != nil {
			return "", err
		}
	}
	// Another process may have built it meanwhile; either copy will do.
	if err := os.Rename(tmp, dir); err != nil && !installed(dir) {
		return "", err
	}
	return dir, nil
}

func installed(dir string) bool {
	for _, name := range []string{"claude", "codex", "fakeweb"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode()&0o111 == 0 {
			return false
		}
	}
	return true
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// DefaultSpecaVersion is what a fake speca prints for --version until
// SetSpecaVersion changes it.
const DefaultSpecaVersion = "speca v1.6.3 (commit x, built y)"

// Speca is a fake speca in a directory of one test, for an engine's PATH.
type Speca struct {
	// Dir holds the fake as speca.
	Dir   string
	t     testing.TB
	built string
}

var (
	specaOnce  sync.Once
	specaBuilt string
	specaErr   error
)

// InstallSpeca puts a fake speca printing DefaultSpecaVersion in a
// directory of the test's own and answers its handle. The fake is built
// once per test process, as Install's agent is.
func InstallSpeca(t testing.TB) *Speca {
	t.Helper()
	specaOnce.Do(func() { specaBuilt, specaErr = buildSpeca() })
	if specaErr != nil {
		t.Fatalf("building the fake speca: %v", specaErr)
	}
	s := &Speca{Dir: t.TempDir(), t: t, built: specaBuilt}
	s.SetSpecaVersion(DefaultSpecaVersion)
	return s
}

// SetSpecaVersion makes the fake print out for --version, and puts it
// back when RemoveSpeca took it away.
func (s *Speca) SetSpecaVersion(out string) {
	s.t.Helper()
	if err := copyFile(s.built, filepath.Join(s.Dir, "speca")); err != nil {
		s.t.Fatalf("installing the fake speca: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "version"), []byte(out+"\n"), 0o644); err != nil {
		s.t.Fatalf("writing the fake speca's version: %v", err)
	}
}

// RemoveSpeca replaces the fake with a stub that prints "speca: not
// found" and exits 127, as a shell does for a command it cannot find.
func (s *Speca) RemoveSpeca() {
	s.t.Helper()
	stub := "#!/bin/sh\necho 'speca: not found' >&2\nexit 127\n"
	path := filepath.Join(s.Dir, "speca")
	_ = os.Remove(path)
	if err := os.WriteFile(path, []byte(stub), 0o755); err != nil {
		s.t.Fatalf("removing the fake speca: %v", err)
	}
}

// buildSpeca builds the fake speca into the system's temporary directory,
// named after its source, which later processes reuse.
func buildSpeca() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("no source path")
	}
	src := filepath.Join(filepath.Dir(file), "fakespeca")
	data, err := os.ReadFile(filepath.Join(src, "main.go"))
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintln(h, runtime.Version(), os.Getenv("GOFLAGS"))
	h.Write(data)
	path := filepath.Join(os.TempDir(), "outpost-fakespeca-"+hex.EncodeToString(h.Sum(nil))[:16])
	if info, err := os.Stat(path); err == nil && info.Mode()&0o111 != 0 {
		return path, nil
	}
	tmp := path + ".build-" + strconv.Itoa(os.Getpid())
	cmd := exec.Command("go", "build", "-o", tmp, ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build: %v\n%s", err, out)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}

//go:embed testdata/package
var packageFS embed.FS

// PackageFiles are the files of the fixture package the fake planner
// writes, by name: a valid package, spec_id "00" and spec_name greeting,
// whose task touches internal/a/a.go and docs/b.md.
func PackageFiles() map[string]string {
	out := map[string]string{}
	entries, _ := packageFS.ReadDir("testdata/package")
	for _, e := range entries {
		data, err := packageFS.ReadFile("testdata/package/" + e.Name())
		if err == nil {
			out[e.Name()] = string(data)
		}
	}
	return out
}

// PackageName is the spec_name of the fixture package.
const PackageName = "greeting"

// The files in the agent's HOME that script the fake planner, the fake
// reviewer and the fake speca, and the one the fake agent appends every
// prompt to.
const (
	AfSpecFile   = ".fake-afspec"
	ReviewFile   = ".fake-review"
	ValidateFile = ".fake-validate"
	PromptsFile  = ".fake-prompts"
)

// AfImplFile is the fake implementer's queue in the agent's HOME: a JSON
// array of AfImpl, taken in order, one per prompt starting /af-impl. A
// prompt that finds the queue used up waits up to AfImplWait for an
// entry.
const AfImplFile = ".fake-afimpl"

// UsageFile is the file in $HOME whose JSON list of Usage the fake
// claude-code pops one of per result line, writing it as the result's
// usage; without one, or once it is empty, a result carries none.
const UsageFile = ".fake-usage"

// Usage is the token usage of a result line.
type Usage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens,omitempty"`
}

// AfImplWait is how long the fake implementer waits for an entry of its
// queue.
const AfImplWait = 30 * time.Second

// AfImpl is one entry of the fake implementer's queue: the fake waits
// Sleep seconds, writes Files (a nil content deletes the file), marks the
// package's tasks as Done says, commits, pushes unless its outcome does
// not, and writes af-impl's result file.
//
// Outcome is af-impl's outcome, "" being complete (reworked in rework
// mode): complete, complete_with_open_items, parked, gate_failed and
// reworked push; push_failed, nothing_changed and rework_failed do not.
// Three are the fake's own: push_stale commits the done marks apart and
// pushes, and names as its head, the commit before them; no_result
// pushes nothing and writes no result; max_turns does neither and ends
// the agent's turn with the result subtype error_max_turns.
type AfImpl struct {
	Outcome string             `json:"outcome,omitempty"`
	Files   map[string]*string `json:"files,omitempty"`
	// Done is true to mark every task of the package done, "in_progress"
	// to mark its first task in progress, false or absent to leave the
	// tasks as they are.
	Done    any           `json:"done,omitempty"`
	Replies []AfImplReply `json:"replies,omitempty"`
	Sleep   float64       `json:"sleep,omitempty"`
}

// GateFile is the fake speca's gate queue in the agent's HOME: a JSON
// array of Gate, taken in order, one per speca --gate full, which waits
// up to 30 s for an entry when the queue is used up.
const GateFile = ".fake-gate"

// Gate is what the fake speca's --gate full answers: speca's result
// {gate: {verdict, reason, commands}}, or, with Exit, speca's error
// envelope with the message Error and that exit code.
type Gate struct {
	Verdict  string        `json:"verdict,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Commands []GateCommand `json:"commands,omitempty"`
	Exit     int           `json:"exit,omitempty"`
	Error    string        `json:"error,omitempty"`
}

// GateCommand is a command of the gate: its name, its exit code (nil for
// one the timeout ended) and the last lines of its output.
type GateCommand struct {
	Name     string `json:"name"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Tail     string `json:"tail,omitempty"`
}

// Code is a pointer to the exit code c.
func Code(c int) *int { return &c }

// AfImplReply is a rework's reply to a finding.
type AfImplReply struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Text   string `json:"text"`
}

// Text is a pointer to s, for the files of an AfImpl.
func Text(s string) *string { return &s }

// AfSpec is the fake planner's script, in AfSpecFile: what the fake does
// when its prompt starts with /af-spec. With no script it writes the
// fixture package and reports it written.
type AfSpec struct {
	// Outcome is the result's outcome; "" is written. An outcome
	// beginning refused_ writes nothing but the result.
	Outcome string `json:"outcome,omitempty"`
	// Reason is the result's reason.
	Reason string `json:"reason,omitempty"`
	// Title is the package title the result names; "" is the fixture's.
	Title string `json:"title,omitempty"`
	// Fixture is "" for the fixture package, "none" for no package.
	Fixture string `json:"fixture,omitempty"`
	// RemainingScopes are the result's remaining_scopes.
	RemainingScopes []Scope `json:"remaining_scopes,omitempty"`
	// Dirty leaves the package uncommitted.
	Dirty bool `json:"dirty,omitempty"`
	// NoResult writes no result file.
	NoResult bool `json:"no_result,omitempty"`
	// Sleep is how long, in seconds, the fake works before it writes.
	Sleep float64 `json:"sleep,omitempty"`
}

// Scope is a scope af-spec did not write.
type Scope struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Text    string `json:"text"`
}

// ReviewAnswer is one answer of the fake reviewer, in the JSON array of
// ReviewFile, taken in order: Raw is answered as it is, else the verdict
// and findings as JSON. When the file is absent or used up the fake
// agrees.
type ReviewAnswer struct {
	Verdict  string          `json:"verdict,omitempty"`
	Findings []ReviewFinding `json:"findings,omitempty"`
	Raw      string          `json:"raw,omitempty"`
}

// ReviewFinding is a finding of the fake reviewer.
type ReviewFinding struct {
	Text      string `json:"text"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
	Task      int    `json:"task,omitempty"`
}
