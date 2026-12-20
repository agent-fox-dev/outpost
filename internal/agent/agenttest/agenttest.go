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
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	for _, f := range []string{file, filepath.Join(src, "main.go")} {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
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
