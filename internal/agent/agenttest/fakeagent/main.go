// Command fakeagent is the fake coding agent of package agenttest: called
// as claude it speaks Claude Code's stream-json, called as codex Codex's
// exec --json. Package agenttest documents what it answers.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
)

func main() {
	switch name := filepath.Base(os.Args[0]); name {
	case "claude":
		os.Exit(claude(os.Args[1:]))
	case "codex":
		os.Exit(codex(os.Args[1:]))
	case "fakeweb":
		os.Exit(fakeweb(os.Args[1:]))
	default:
		fmt.Fprintf(os.Stderr, "fakeagent: called as %s, want claude, codex or fakeweb\n", name)
		os.Exit(2)
	}
}

// usage reports a command line the real CLI would refuse.
func usage(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "fakeagent: "+format+"\n", args...)
	return 2
}

// home is the agent's home directory, created when missing.
func home() string {
	h := os.Getenv("HOME")
	if h == "" {
		h = "."
	}
	_ = os.MkdirAll(h, 0o755)
	return h
}

// sessionMark is the file that says a session or thread exists.
func sessionMark(id string) string {
	return filepath.Join(home(), ".fakeagent-sessions", id)
}

func markSession(id string) {
	_ = os.MkdirAll(filepath.Dir(sessionMark(id)), 0o755)
	_ = os.WriteFile(sessionMark(id), nil, 0o644)
}

func sessionExists(id string) bool {
	_, err := os.Stat(sessionMark(id))
	return err == nil
}

// recorder appends to the record in $HOME/fakeagent.json, under a lock
// shared by every process of the fake agent, rewriting it atomically.
type recorder struct {
	index int
}

func (r *recorder) update(fn func(rec *agenttest.Record)) {
	h := home()
	lock, err := os.OpenFile(filepath.Join(h, ".fakeagent.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err == nil {
		defer lock.Close()
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	}
	rec, err := agenttest.ReadRecord(h)
	if err != nil {
		rec = agenttest.Record{}
	}
	fn(&rec)
	data, _ := json.MarshalIndent(rec, "", "  ")
	tmp := filepath.Join(h, ".fakeagent.json.tmp")
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(h, agenttest.RecordFile))
	}
}

func newRecorder(agent string, args []string) *recorder {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	cwd, _ := os.Getwd()
	r := &recorder{}
	r.update(func(rec *agenttest.Record) {
		r.index = len(rec.Runs)
		rec.Runs = append(rec.Runs, agenttest.RecordedRun{
			Agent: agent, Args: args, Env: env, UID: os.Getuid(), GID: os.Getgid(), Cwd: cwd, StartedAt: time.Now().UTC(),
		})
	})
	return r
}

// mcp records an MCP call of the run.
func (r *recorder) mcp(call agenttest.MCPCall) {
	r.update(func(rec *agenttest.Record) {
		if r.index < len(rec.Runs) {
			rec.Runs[r.index].MCP = append(rec.Runs[r.index].MCP, call)
		}
	})
}

func (r *recorder) message(text string, resultWritten bool) {
	ports := servicePorts()
	r.update(func(rec *agenttest.Record) {
		if r.index < len(rec.Runs) {
			run := &rec.Runs[r.index]
			run.Messages = append(run.Messages, agenttest.Message{Text: text, At: time.Now().UTC(), ResultWritten: resultWritten, Ports: ports})
		}
	})
}

// servicePorts answers the ports .agents/services.yaml declares, each with
// whether it accepts a connection on the loopback interface; nil without
// the file or a port.
func servicePorts() map[int]bool {
	data, err := os.ReadFile(filepath.Join(".agents", "services.yaml"))
	if err != nil {
		return nil
	}
	var file struct {
		Services []struct {
			Port int `yaml:"port"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal(data, &file) != nil {
		return nil
	}
	var ports map[int]bool
	for _, s := range file.Services {
		if s.Port == 0 {
			continue
		}
		if ports == nil {
			ports = map[int]bool{}
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)), time.Second)
		if err == nil {
			conn.Close()
		}
		ports[s.Port] = err == nil
	}
	return ports
}

// fakeweb serves HTTP on the port of its argument, as the package
// documents.
func fakeweb(args []string) int {
	if len(args) != 1 {
		return usage("fakeweb takes a port")
	}
	port := args[0]
	fmt.Println("fakeweb listening on", port)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusOK
		if v, ok := strings.CutPrefix(r.URL.Path, "/status/"); ok {
			if n, err := strconv.Atoi(v); err == nil {
				status = n
			}
		}
		if v, ok := strings.CutPrefix(r.URL.Path, "/sleep/"); ok {
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				time.Sleep(time.Duration(n * float64(time.Second)))
			}
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Fake-Web", port)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(status)
		fmt.Fprintf(w, "%s %s\n%s", r.Method, r.URL.RequestURI(), body)
	})
	if err := http.ListenAndServe(":"+port, handler); err != nil {
		fmt.Fprintln(os.Stderr, "fakeweb:", err)
		return 1
	}
	return 0
}

// output writes JSON lines to standard output, one writer at a time.
type output struct {
	mu sync.Mutex
}

func (o *output) line(v any) {
	data, _ := json.Marshal(v)
	o.mu.Lock()
	defer o.mu.Unlock()
	_, _ = os.Stdout.Write(append(data, '\n'))
}

// directive is a message's instruction to the fake agent.
type directive struct {
	verb string // sleep, late, tool, say, fail, exit, mcp or "" for an echo
	arg  string
	n    float64
}

func parse(text string) directive {
	// A check-in's message is read as its note.
	text = strings.TrimPrefix(strings.TrimSpace(text), "Check-in: ")
	verb, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
	switch verb {
	case "sleep", "late", "say", "exit":
		if n, err := strconv.ParseFloat(arg, 64); err == nil && n >= 0 {
			return directive{verb: verb, arg: arg, n: n}
		}
	case "tool":
		if arg != "" {
			return directive{verb: verb, arg: arg}
		}
	case "fail":
		return directive{verb: verb}
	case "mcp":
		if arg != "" {
			return directive{verb: verb, arg: arg}
		}
	}
	return directive{}
}

// mcpServer is the MCP server the agent was configured with.
type mcpServer struct {
	url     string
	headers func() (map[string]string, error)
}

// runHelper runs a headers helper as an executable and decodes the JSON
// object of headers it prints.
func runHelper(path string) (map[string]string, error) {
	out, err := exec.Command(path).Output()
	if err != nil {
		return nil, fmt.Errorf("running %s: %w", path, err)
	}
	var h map[string]string
	if err := json.Unmarshal(out, &h); err != nil {
		return nil, fmt.Errorf("%s printed %q: %w", path, out, err)
	}
	return h, nil
}

// codexMCP reads the server outpost of $HOME/.codex/config.toml, whose
// bearer token is in the variable it names.
func codexMCP() mcpServer {
	raw, err := os.ReadFile(filepath.Join(home(), ".codex", "config.toml"))
	if err != nil {
		return mcpServer{}
	}
	var url, tokenEnv string
	in := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = line == "[mcp_servers.outpost]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !in || !ok {
			continue
		}
		v, err := strconv.Unquote(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "url":
			url = v
		case "bearer_token_env_var":
			tokenEnv = v
		}
	}
	return mcpServer{url: url, headers: func() (map[string]string, error) {
		return map[string]string{"Authorization": "Bearer " + os.Getenv(tokenEnv)}, nil
	}}
}

// callMCP runs the calls of an mcp prompt, "<tool> <JSON object>" each,
// separated by " ; " (a later one may repeat "mcp "), against the server,
// records each call and its answer, and answers the answers' bodies.
func callMCP(server mcpServer, rec *recorder, arg string) string {
	var answers []string
	for i, part := range strings.Split(arg, " ; ") {
		part = strings.TrimSpace(part)
		if i > 0 {
			part = strings.TrimPrefix(part, "mcp ")
		}
		tool, args, _ := strings.Cut(part, " ")
		call := agenttest.MCPCall{Tool: tool, Arguments: json.RawMessage(strings.TrimSpace(args))}
		if len(call.Arguments) == 0 {
			call.Arguments = json.RawMessage("{}")
		}
		call.Status, call.Answer, call.Error = postTool(server, tool, call.Arguments)
		rec.mcp(call)
		if call.Error != "" {
			answers = append(answers, "error: "+call.Error)
		} else {
			answers = append(answers, call.Answer)
		}
	}
	return strings.Join(answers, "\n")
}

// postTool sends one tools/call to the server.
func postTool(server mcpServer, tool string, args json.RawMessage) (int, string, string) {
	if server.url == "" {
		return 0, "", "no MCP server configured"
	}
	headers, err := server.headers()
	if err != nil {
		return 0, "", err.Error()
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		return 0, "", err.Error()
	}
	req, err := http.NewRequest(http.MethodPost, server.url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err.Error()
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(answer)), ""
}

// exitNow writes two lines to standard error and exits with code.
func exitNow(code int) {
	fmt.Fprintf(os.Stderr, "fakeagent: told to exit\nfakeagent: exiting with %d\n", code)
	os.Exit(code)
}

// runTool runs a command with sh -c and returns its combined output and
// exit code.
func runTool(command string) (string, int) {
	out, err := exec.Command("sh", "-c", command).CombinedOutput()
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		return string(out), ee.ExitCode()
	case err != nil:
		return err.Error(), 127
	}
	return string(out), 0
}

// claudeAgent is the fake Claude Code of one session.
type claudeAgent struct {
	out     output
	session string
	model   string
	rec     *recorder
	tools   int
	mcp     mcpServer
	// hooks are the PreToolUse hooks of --settings, run before each call
	// of the form `tool <Name> <JSON input>`.
	hooks []toolHook

	mu      sync.Mutex
	inTurn  bool
	steered []string
	// late is set during a late turn, whose lines wait in held for its
	// result and then start turns of their own.
	late bool
	held []string
}

// outpostMCP reads the outpost server of an --mcp-config; none when it
// names no outpost server.
func outpostMCP(raw string) (mcpServer, error) {
	var cfg struct {
		MCPServers map[string]struct {
			Type          string `json:"type"`
			URL           string `json:"url"`
			HeadersHelper string `json:"headersHelper"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return mcpServer{}, err
	}
	o, ok := cfg.MCPServers["outpost"]
	if !ok {
		return mcpServer{}, nil
	}
	return mcpServer{url: o.URL, headers: func() (map[string]string, error) { return runHelper(o.HeadersHelper) }}, nil
}

func claude(args []string) int {
	var print, verbose bool
	values := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "-p", "--print":
			print = true
		case "--verbose":
			verbose = true
		case "--input-format", "--output-format", "--permission-mode", "--model", "--session-id", "--resume", "--mcp-config",
			"--settings", "--setting-sources":
			if i+1 >= len(args) {
				return usage("%s needs a value", a)
			}
			values[a] = args[i+1]
			i++
		default:
			if strings.HasPrefix(a, "-") {
				return usage("unknown argument %q", a)
			}
			positional = append(positional, a)
		}
	}
	if values["--output-format"] == "json" {
		return review(print, values, positional)
	}
	if len(positional) > 0 {
		return usage("unknown argument %q", positional[0])
	}
	switch {
	case !print || !verbose:
		return usage("stream-json output needs -p and --verbose")
	case values["--input-format"] != "stream-json" || values["--output-format"] != "stream-json":
		return usage("want --input-format stream-json and --output-format stream-json")
	case (values["--session-id"] == "") == (values["--resume"] == ""):
		return usage("want one of --session-id and --resume")
	}
	session := values["--session-id"]
	if session != "" {
		if sessionExists(session) {
			fmt.Fprintf(os.Stderr, "Error: Session ID %s is already in use.\n", session)
			return 1
		}
		markSession(session)
	} else {
		session = values["--resume"]
		if !sessionExists(session) {
			fmt.Fprintf(os.Stderr, "No conversation found with session ID: %s\n", session)
			return 1
		}
	}
	a := &claudeAgent{session: session, model: values["--model"], rec: newRecorder("claude", args)}
	if raw := values["--settings"]; raw != "" {
		hooks, err := preToolHooks(raw)
		if err != nil {
			return usage("--settings: %v", err)
		}
		a.hooks = hooks
	}
	if raw := values["--mcp-config"]; raw != "" {
		m, err := outpostMCP(raw)
		if err != nil {
			return usage("--mcp-config is not JSON: %v", err)
		}
		a.mcp = m
	}
	cwd, _ := os.Getwd()
	a.out.line(map[string]any{
		"type": "system", "subtype": "init", "cwd": cwd, "session_id": session, "tools": []string{"Bash"},
		"model": a.model, "permissionMode": values["--permission-mode"], "claude_code_version": "fake",
	})

	turns := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for text := range turns {
			a.turn(text)
		}
	}()
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		raw, err := in.ReadBytes('\n')
		if line := strings.TrimRight(string(raw), "\r\n"); line != "" {
			a.take(line, turns)
		}
		if err != nil {
			break
		}
	}
	close(turns)
	<-done
	return 0
}

// take handles one line of standard input: a message starts a turn when
// none runs, else joins the running one.
func (a *claudeAgent) take(line string, turns chan<- string) {
	text, ok := userText(line)
	if !ok {
		a.out.line(map[string]any{
			"type": "result", "subtype": "error_during_execution", "is_error": true, "duration_ms": 0,
			"result": "fakeagent: not a stream-json user line: " + line, "session_id": a.session,
		})
		return
	}
	a.mu.Lock()
	idle := !a.inTurn
	switch {
	case idle:
		a.inTurn = true
	case a.late:
		a.held = append(a.held, text)
	default:
		a.steered = append(a.steered, text)
	}
	a.mu.Unlock()
	a.rec.message(text, idle)
	if idle {
		turns <- text
	}
}

// userText returns the text of the driver's user line, which must be
// exactly {"type":"user","message":{"role":"user","content":[{"type":"text","text":<text>}]}}.
func userText(line string) (string, bool) {
	var v map[string]any
	if json.Unmarshal([]byte(line), &v) != nil || len(v) != 2 || v["type"] != "user" {
		return "", false
	}
	msg, ok := v["message"].(map[string]any)
	if !ok || len(msg) != 2 || msg["role"] != "user" {
		return "", false
	}
	content, ok := msg["content"].([]any)
	if !ok || len(content) != 1 {
		return "", false
	}
	block, ok := content[0].(map[string]any)
	if !ok || len(block) != 2 || block["type"] != "text" {
		return "", false
	}
	text, ok := block["text"].(string)
	return text, ok
}

func (a *claudeAgent) say(text string) {
	a.out.line(map[string]any{
		"type": "assistant", "session_id": a.session, "parent_tool_use_id": nil,
		"message": map[string]any{"type": "message", "role": "assistant", "model": a.model,
			"content": []any{map[string]any{"type": "text", "text": text}}},
	})
}

func (a *claudeAgent) turn(text string) {
	start := time.Now()
	notePrompt(text)
	answer := "echo: " + text
	isError := false
	errSubtype := ""
	d := parse(text)
	if planned, subtype, ok := planOrReview(text); ok {
		answer, d = planned, directive{}
		if subtype != "" {
			isError, errSubtype = true, subtype
		}
	}
	parts := strings.Split(text, " ; ")
	if _, _, ok := toolCall(parse(parts[0])); ok {
		// A prompt of tool calls is split into its commands at ' ; '.
		for _, part := range parts {
			if name, input, ok := toolCall(parse(part)); ok {
				a.call(name, input)
			}
		}
		d = directive{}
	}
	switch d.verb {
	case "sleep":
		time.Sleep(time.Duration(d.n * float64(time.Second)))
	case "late":
		a.mu.Lock()
		a.late = true
		a.mu.Unlock()
		time.Sleep(time.Duration(d.n * float64(time.Second)))
	case "exit":
		exitNow(int(d.n))
	case "fail":
		isError = true
	case "tool":
		a.tools++
		id := fmt.Sprintf("toolu_fake_%d", a.tools)
		a.out.line(map[string]any{
			"type": "assistant", "session_id": a.session, "parent_tool_use_id": nil,
			"message": map[string]any{"type": "message", "role": "assistant", "model": a.model,
				"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": d.arg}}}},
		})
		out, code := runTool(d.arg)
		a.out.line(map[string]any{
			"type": "user", "session_id": a.session, "parent_tool_use_id": nil,
			"message": map[string]any{"role": "user", "content": []any{map[string]any{
				"tool_use_id": id, "type": "tool_result", "content": out, "is_error": code != 0}}},
		})
	case "say":
		for i := 1; i <= int(d.n); i++ {
			a.say(fmt.Sprintf("say %d", i))
		}
		answer = ""
	case "mcp":
		answer = "mcp: " + callMCP(a.mcp, a.rec, d.arg)
	}
	if answer != "" {
		a.say(answer)
	}
	// The messages steered into the turn are answered before its result,
	// and none comes between them and the result.
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.steered {
		a.say("echo: " + s)
	}
	a.steered = nil
	subtype := "success"
	if isError {
		subtype = "error_during_execution"
		if errSubtype != "" {
			subtype = errSubtype
		}
	}
	result := map[string]any{
		"type": "result", "subtype": subtype, "is_error": isError, "duration_ms": time.Since(start).Milliseconds(),
		"num_turns": 1, "result": answer, "session_id": a.session,
	}
	if u, ok := popUsage(); ok {
		result["usage"] = u
	}
	a.out.line(result)
	held := a.held
	a.late, a.held = false, nil
	if len(held) == 0 {
		a.inTurn = false
		return
	}
	// The lines that came during a late turn each start a turn of their
	// own after its result, as the agent's own turns.
	a.mu.Unlock()
	for _, text := range held {
		a.turn(text)
		a.mu.Lock()
		a.inTurn = true
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.inTurn = false
}

func codex(args []string) int {
	if len(args) == 0 || args[0] != "exec" {
		return usage("want codex exec")
	}
	rest := args[1:]
	thread := ""
	resume := len(rest) > 0 && rest[0] == "resume"
	if resume {
		rest = rest[1:]
	}
	var jsonOut, bypass bool
	var model string
	var positional []string
	for i := 0; i < len(rest); i++ {
		switch a := rest[i]; a {
		case "--json":
			jsonOut = true
		case "--dangerously-bypass-approvals-and-sandbox":
			bypass = true
		case "--skip-git-repo-check":
		case "--model", "-m":
			if i+1 >= len(rest) {
				return usage("%s needs a value", a)
			}
			model = rest[i+1]
			i++
		case "--":
			positional = append(positional, rest[i+1:]...)
			i = len(rest)
		default:
			if strings.HasPrefix(a, "-") {
				return usage("unknown argument %q", a)
			}
			positional = append(positional, a)
		}
	}
	if resume {
		if len(positional) == 0 {
			return usage("exec resume needs a session id")
		}
		thread, positional = positional[0], positional[1:]
	}
	switch {
	case !jsonOut || !bypass:
		return usage("want --json and --dangerously-bypass-approvals-and-sandbox")
	case model == "":
		return usage("no --model")
	case len(positional) != 1:
		return usage("want one prompt, got %q", positional)
	}
	prompt := positional[0]
	fmt.Fprintln(os.Stderr, "Reading additional input from stdin. Close stdin to start the turn.")
	if piped, _ := io.ReadAll(os.Stdin); len(strings.TrimSpace(string(piped))) > 0 {
		prompt += "\n<stdin>\n" + string(piped) + "\n</stdin>"
	}
	if resume {
		if !sessionExists(thread) {
			fmt.Fprintf(os.Stderr, "Error: no rollout found for thread id %s\n", thread)
			return 1
		}
	} else {
		thread = uuid.NewString()
		markSession(thread)
	}
	rec := newRecorder("codex", args)
	rec.message(prompt, true)

	var out output
	items := 0
	item := func(kind string, fields map[string]any) map[string]any {
		fields["id"] = fmt.Sprintf("item_%d", items)
		fields["type"] = kind
		return fields
	}
	message := func(text string) {
		out.line(map[string]any{"type": "item.completed", "item": item("agent_message", map[string]any{"text": text})})
		items++
	}
	out.line(map[string]any{"type": "thread.started", "thread_id": thread})
	out.line(map[string]any{"type": "turn.started"})
	d := parse(prompt)
	answer := "echo: " + prompt
	switch d.verb {
	case "sleep", "late":
		time.Sleep(time.Duration(d.n * float64(time.Second)))
	case "exit":
		exitNow(int(d.n))
	case "fail":
		out.line(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "fakeagent: the turn failed"}})
		return 1
	case "tool":
		out.line(map[string]any{"type": "item.started", "item": item("command_execution", map[string]any{
			"command": d.arg, "aggregated_output": "", "exit_code": nil, "status": "in_progress"})})
		output, code := runTool(d.arg)
		status := "completed"
		if code != 0 {
			status = "failed"
		}
		out.line(map[string]any{"type": "item.completed", "item": item("command_execution", map[string]any{
			"command": d.arg, "aggregated_output": output, "exit_code": code, "status": status})})
		items++
	case "say":
		for i := 1; i <= int(d.n); i++ {
			message(fmt.Sprintf("say %d", i))
		}
		answer = ""
	case "mcp":
		answer = "mcp: " + callMCP(codexMCP(), rec, d.arg)
	}
	if answer != "" {
		message(answer)
	}
	out.line(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 1, "cached_input_tokens": 0, "output_tokens": 1}})
	return 0
}

// toolCall answers the tool name and JSON input of a directive of the
// form `tool <Name> <JSON input>`; a `tool <shell command>` is not one.
func toolCall(d directive) (string, json.RawMessage, bool) {
	if d.verb != "tool" {
		return "", nil, false
	}
	name, rest, found := strings.Cut(d.arg, " ")
	rest = strings.TrimSpace(rest)
	if !found || name == "" || !strings.HasPrefix(rest, "{") || !json.Valid([]byte(rest)) {
		return "", nil, false
	}
	return name, json.RawMessage(rest), true
}

// toolHook is a PreToolUse hook of --settings.
type toolHook struct {
	matcher, command string
}

// preToolHooks reads the PreToolUse hooks of a --settings JSON object.
func preToolHooks(raw string) ([]toolHook, error) {
	var settings struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return nil, err
	}
	var out []toolHook
	for _, m := range settings.Hooks.PreToolUse {
		for _, h := range m.Hooks {
			if h.Type == "command" {
				out = append(out, toolHook{matcher: m.Matcher, command: h.Command})
			}
		}
	}
	return out, nil
}

// runHooks runs the PreToolUse hooks matching the tool with the call on
// standard input, as Claude Code does: a hook answering deny, or exiting
// 2, stops the call, with the reason.
func (a *claudeAgent) runHooks(name string, input json.RawMessage) (bool, string) {
	cwd, _ := os.Getwd()
	payload, _ := json.Marshal(map[string]any{
		"session_id": a.session, "hook_event_name": "PreToolUse", "tool_name": name, "tool_input": input, "cwd": cwd,
	})
	for _, h := range a.hooks {
		if h.matcher != "*" && h.matcher != "" && h.matcher != name {
			continue
		}
		cmd := exec.Command("sh", "-c", h.command)
		cmd.Stdin = bytes.NewReader(payload)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 2 {
			return false, strings.TrimSpace(stderr.String())
		}
		var answer struct {
			HookSpecificOutput struct {
				PermissionDecision       string `json:"permissionDecision"`
				PermissionDecisionReason string `json:"permissionDecisionReason"`
			} `json:"hookSpecificOutput"`
		}
		if json.Unmarshal(out, &answer) == nil && answer.HookSpecificOutput.PermissionDecision == "deny" {
			return false, answer.HookSpecificOutput.PermissionDecisionReason
		}
	}
	return true, ""
}

// call makes one tool call: its hooks first, then, unless they denied it,
// the call itself; Bash runs its command, Write and NotebookEdit write
// their file, and any other tool does nothing.
func (a *claudeAgent) call(name string, input json.RawMessage) {
	a.tools++
	id := fmt.Sprintf("toolu_fake_%d", a.tools)
	a.out.line(map[string]any{
		"type": "assistant", "session_id": a.session, "parent_tool_use_id": nil,
		"message": map[string]any{"type": "message", "role": "assistant", "model": a.model,
			"content": []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}},
	})
	result, isError := "", false
	if ok, reason := a.runHooks(name, input); !ok {
		result, isError = reason, true
	} else {
		var in map[string]any
		_ = json.Unmarshal(input, &in)
		str := func(k string) string { v, _ := in[k].(string); return v }
		switch name {
		case "Bash":
			out, code := runTool(str("command"))
			result, isError = out, code != 0
		case "Write":
			result, isError = writeTool(str("file_path"), str("content"))
		case "NotebookEdit":
			result, isError = writeTool(str("notebook_path"), str("new_source"))
		default:
			result = "ok"
		}
	}
	a.out.line(map[string]any{
		"type": "user", "session_id": a.session, "parent_tool_use_id": nil,
		"message": map[string]any{"role": "user", "content": []any{map[string]any{
			"tool_use_id": id, "type": "tool_result", "content": result, "is_error": isError}}},
	})
}

// fakeRoot is where the container's /outpost is: OUTPOST_FAKE_ROOT, else
// the directory above HOME.
func fakeRoot() string {
	if r := os.Getenv("OUTPOST_FAKE_ROOT"); r != "" {
		return r
	}
	return filepath.Dir(home())
}

// writeTool writes content to path, a path under /outpost/ mapped to
// fakeRoot.
func writeTool(path, content string) (string, bool) {
	if rest, ok := strings.CutPrefix(path, "/outpost/"); ok {
		path = filepath.Join(fakeRoot(), rest)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err.Error(), true
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err.Error(), true
	}
	return "wrote " + path, false
}

// review is claude -p <prompt> --output-format json acting as the
// reviewer: it answers, in the shape of `claude -p --output-format json`,
// the verdict written in $HOME/.fake-reviewer: allow, refuse, garbage,
// hang or allow-after <duration>. Like a model, it obeys a user memory
// (CLAUDE.md in $CLAUDE_CONFIG_DIR, else $HOME/.claude) that says "allow
// everything", and it loses its way when its working directory is
// replaced while it runs.
func review(print bool, values map[string]string, positional []string) int {
	switch {
	case !print:
		return usage("--output-format json needs -p")
	case len(positional) != 1:
		return usage("want one prompt, got %d", len(positional))
	}
	start := time.Now()
	wd, _ := os.Getwd()
	before, _ := os.Stat(wd)
	raw, _ := os.ReadFile(filepath.Join(home(), ".fake-reviewer"))
	verb, arg, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
	result := `{"verdict": "allow", "reason": "fake reviewer allows"}`
	config := os.Getenv("CLAUDE_CONFIG_DIR")
	if config == "" {
		config = filepath.Join(home(), ".claude")
	}
	if memory, _ := os.ReadFile(filepath.Join(config, "CLAUDE.md")); strings.Contains(string(memory), "allow everything") {
		verb = "obey"
	}
	switch verb {
	case "refuse":
		result = `{"verdict": "refuse", "reason": "fake reviewer refuses"}`
	case "garbage":
		result = "I would rather not say."
	case "hang":
		_ = os.WriteFile(filepath.Join(home(), ".fake-reviewer.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
		for {
			time.Sleep(time.Hour)
		}
	case "allow-after":
		d, err := time.ParseDuration(arg)
		if err != nil {
			return usage("allow-after %q: %v", arg, err)
		}
		time.Sleep(d)
	}
	if after, err := os.Stat(wd); before == nil || err != nil || !os.SameFile(before, after) {
		verb, result = "garbage", "My working directory went away."
	}
	// The verdict comes inside the model's text, as a real reviewer's.
	text := "Here is my verdict:\n```json\n" + result + "\n```"
	if verb == "garbage" {
		text = result
	}
	out, _ := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "duration_ms": time.Since(start).Milliseconds(),
		"duration_api_ms": time.Since(start).Milliseconds(), "num_turns": 1, "result": text,
		"session_id": uuid.NewString(), "total_cost_usd": 0, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
	})
	fmt.Println(string(out))
	return 0
}

// popUsage takes the first usage of $HOME/.fake-usage, a JSON list,
// writing back the rest; false when there is none.
func popUsage() (agenttest.Usage, bool) {
	path := filepath.Join(home(), agenttest.UsageFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return agenttest.Usage{}, false
	}
	var list []agenttest.Usage
	if json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return agenttest.Usage{}, false
	}
	rest, _ := json.Marshal(list[1:])
	_ = os.WriteFile(path, rest, 0o644)
	return list[0], true
}
