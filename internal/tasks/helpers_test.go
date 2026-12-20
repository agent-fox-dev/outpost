package tasks_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// The paths and the user of a task's container, as the runner gives them.
const (
	repoDir   = "/outpost/repo"
	homeDir   = "/outpost/home"
	agentUser = "1000:1000"
)

// The scripts a repository may hold.
const (
	setupPath  = ".agents/setup"
	resumePath = ".agents/resume"
)

// fixture is a test server on the local engine, with the fake agent as
// claude and codex on every exec's PATH, an Admin, and the member mia, who
// holds a claude-code API key account named mine.
type fixture struct {
	s   *servertest.Server
	eng *enginetest.Local

	adminID, adminKey   string
	memberID, memberKey string
}

// newFixture starts the server with the options.
func newFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	local := enginetest.New()
	t.Cleanup(func() { _ = local.Close() })
	local.PathDirs(agenttest.Install(t))
	return newFixtureOn(t, local, opts...)
}

// gitWorkspace registers the workspace name over a new repository served
// by plain Git, whose main holds files beside README.md, and returns the
// repository.
func (f *fixture) gitWorkspace(t *testing.T, name string, files map[string]string) *gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	if len(files) > 0 {
		repo.Commit(t, gitrepo.DefaultBranch, files, "Add the files")
	}
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	f.register(t, map[string]any{
		"name": name, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": imageOf(name),
	})
	return repo
}

// parleyWorkspace registers the workspace slug of the Parley hub p, whose
// main holds files beside README.md, and returns its repository.
func (f *fixture) parleyWorkspace(t *testing.T, p *fakeparley.Hub, slug string, files map[string]string) *gitrepo.Repo {
	t.Helper()
	repo := p.AddWorkspace(t, slug)
	if len(files) > 0 {
		repo.Commit(t, gitrepo.DefaultBranch, files, "Add the files")
	}
	p.SetPolicy(slug, fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{
		Checks: []string{"outpost-gate", "outpost-review", "outpost-release"}, FreshChecks: true,
	}})
	f.register(t, map[string]any{
		"name": slug, "hub": "parley", "repo": slug, "hub_url": p.URL(), "credential": p.Token(),
		"default_branch": "main", "health_command": "test -f README.md", "image": imageOf(slug),
	})
	return repo
}

func (f *fixture) register(t *testing.T, body map[string]any) {
	t.Helper()
	if r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.adminKey, body); r.Status != http.StatusCreated {
		t.Fatalf("registering %s: status %d: %s", body["name"], r.Status, r.Body)
	}
}

// imageOf is the image of the workspace name.
func imageOf(name string) string { return "registry.test/outpost/" + name + ":1" }

// scripts are the files of a repository whose setup and resume run the
// bodies given, "" leaving the script out.
func scripts(setup, resume string) map[string]string {
	files := map[string]string{}
	if setup != "" {
		files[setupPath] = setup
	}
	if resume != "" {
		files[resumePath] = resume
	}
	return files
}

// appendTo is a script line appending word to $HOME/<file>.
func appendTo(file, word string) string { return "echo " + word + ` >> "$HOME/` + file + `"` + "\n" }

// view is a task as the API answers it.
type view struct {
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	Workspace struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
	BaseBranch     string   `json:"base_branch"`
	Branch         string   `json:"branch"`
	Agent          string   `json:"agent"`
	Model          string   `json:"model"`
	Owner          string   `json:"owner"`
	State          string   `json:"state"`
	Failure        *string  `json:"failure"`
	Scripts        []script `json:"scripts"`
	CreatedAt      string   `json:"created_at"`
	ArchivedAt     *string  `json:"archived_at"`
	FilesDeletedAt *string  `json:"files_deleted_at"`
	IdleTimeoutM   int      `json:"idle_timeout_m"`
}

// script is a script run as the task lists it.
type script struct {
	Name       string `json:"name"`
	ExitCode   int    `json:"exit_code"`
	OutputTail string `json:"output_tail"`
}

// taskBody is a create body for the workspace with the agent claude-code,
// the model sonnet and the prompt, changed by the extra fields.
func taskBody(workspace, prompt string, extra map[string]any) map[string]any {
	b := map[string]any{"workspace": workspace, "agent": "claude-code", "model": "sonnet", "prompt": prompt}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// create sends the create body with the credential and returns the task
// view, failing the test on anything but 201.
func (f *fixture) create(t *testing.T, credential string, body map[string]any) view {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/tasks", credential, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: status %d: %s", r.Status, r.Body)
	}
	var v view
	r.JSON(t, &v)
	return v
}

// get answers the view of task n through the credential.
func (f *fixture) get(t *testing.T, credential string, n int64) view {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d", n), credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET task %d: status %d: %s", n, r.Status, r.Body)
	}
	var v view
	r.JSON(t, &v)
	return v
}

// stored reads the column of task n.
func (f *fixture) stored(t *testing.T, n int64, column string) string {
	t.Helper()
	var v *string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT `+column+` FROM outpost_tasks WHERE number = ?`, n).Scan(&v); err != nil {
		t.Fatalf("reading %s of task %d: %v", column, n, err)
	}
	if v == nil {
		return ""
	}
	return *v
}

// countTasks counts the stored tasks.
func (f *fixture) countTasks(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_tasks`).Scan(&n); err != nil {
		t.Fatalf("counting tasks: %v", err)
	}
	return n
}

// waitState waits until task n is in the state, failing the test after
// 20 s or when the task fails instead.
func (f *fixture) waitState(t *testing.T, n int64, state string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		err := f.s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&last)
		if err == nil && last == state {
			return
		}
		if err == nil && last == "failed" && state != "failed" {
			t.Fatalf("task %d failed: %s", n, f.stored(t, n, "failure"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %d is %q after 20 s, want %q", n, last, state)
}

// eventually polls cond every 20 ms until it holds, failing the test with
// what after 20 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// event is a transcript event as the API answers it.
type event struct {
	Seq    int64          `json:"seq"`
	At     string         `json:"at"`
	Kind   string         `json:"kind"`
	Author *string        `json:"author"`
	Data   map[string]any `json:"data"`
}

// page is a page of the transcript.
type page struct {
	Events    []event `json:"events"`
	NextAfter *int64  `json:"next_after"`
}

// transcript reads the whole transcript of task n through the credential.
func (f *fixture) transcript(t *testing.T, credential string, n int64) []event {
	t.Helper()
	var out []event
	after := int64(0)
	for {
		r := f.s.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d/transcript?after=%d&limit=500", n, after), credential, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("reading the transcript of task %d: status %d: %s", n, r.Status, r.Body)
		}
		var p page
		r.JSON(t, &p)
		out = append(out, p.Events...)
		if p.NextAfter == nil {
			return out
		}
		after = *p.NextAfter
	}
}

// ofKind is the events of the kind.
func ofKind(events []event, kind string) []event {
	var out []event
	for _, e := range events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// hasAgentText reports whether an agent event holds text.
func hasAgentText(events []event, text string) bool {
	for _, e := range ofKind(events, "agent") {
		if e.Data["text"] == text {
			return true
		}
	}
	return false
}

// containerName is the name of task n's container and volume.
func containerName(n int64) string { return fmt.Sprintf("outpost-task-%d", n) }

// containersOf is every container of task n the engine started, in order.
func (f *fixture) containersOf(n int64) []enginetest.ContainerRecord {
	var out []enginetest.ContainerRecord
	for _, c := range f.eng.Containers() {
		if c.Name == containerName(n) {
			out = append(out, c)
		}
	}
	return out
}

// execsOf is every exec in a container of task n, in order.
func (f *fixture) execsOf(n int64) []enginetest.ExecRecord {
	ids := map[string]bool{}
	for _, c := range f.containersOf(n) {
		ids[c.ID] = true
	}
	var out []enginetest.ExecRecord
	for _, e := range f.eng.Execs() {
		if ids[e.ContainerID] {
			out = append(out, e)
		}
	}
	return out
}

// isScriptRun reports whether the exec runs the script at path, not only
// asks whether it exists.
func isScriptRun(e enginetest.ExecRecord, path string) bool {
	joined := strings.Join(e.Cmd, " ")
	return strings.Contains(joined, repoDir+"/"+path) && !strings.HasPrefix(joined, "test ")
}

// scriptExecs is every exec of task n that ran the script at path.
func (f *fixture) scriptExecs(n int64, path string) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if isScriptRun(e, path) {
			out = append(out, e)
		}
	}
	return out
}

// agentExecs is every exec of task n that ran the agent's CLI.
func (f *fixture) agentExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if len(e.Cmd) > 0 && (e.Cmd[0] == "claude" || e.Cmd[0] == "codex") {
			out = append(out, e)
		}
	}
	return out
}

// cloneExecs is every exec of task n that ran git clone.
func (f *fixture) cloneExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if strings.Contains(strings.Join(e.Cmd, " "), "git clone") {
			out = append(out, e)
		}
	}
	return out
}

// volumeFile reads a file of task n's volume, "" when it is missing.
func (f *fixture) volumeFile(t *testing.T, n int64, rel string) string {
	t.Helper()
	dir := f.eng.VolumeDir(containerName(n))
	if dir == "" {
		t.Fatalf("task %d has no volume", n)
	}
	data, err := os.ReadFile(filepath.Join(dir, rel))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// lines splits s into its lines, none for "".
func lines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// git runs git in task n's repository on its volume and answers its
// output.
func (f *fixture) git(t *testing.T, n int64, args ...string) string {
	t.Helper()
	dir := filepath.Join(f.eng.VolumeDir(containerName(n)), "repo")
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitrepo.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s in task %d's repository: %v", strings.Join(args, " "), n, err)
	}
	return strings.TrimSpace(string(out))
}

// auditEntry is an entry of the audit log.
type auditEntry struct {
	Action  string `json:"action"`
	Subject struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"subject"`
	Actor struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"actor"`
	Details map[string]any `json:"details"`
}

// auditOfTask is every audit entry of the action whose details name task
// n.
func (f *fixture) auditOfTask(t *testing.T, action string, n int64) []auditEntry {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, "/api/v1/team/audit?limit=500&action="+action, f.adminKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading the audit log: status %d: %s", r.Status, r.Body)
	}
	var log struct {
		Entries []auditEntry `json:"entries"`
	}
	r.JSON(t, &log)
	var out []auditEntry
	for _, e := range log.Entries {
		if task, ok := e.Details["task"].(float64); ok && int64(task) == n {
			out = append(out, e)
		}
	}
	return out
}

// fataler is a test or a rapid check.
type fataler interface {
	Helper()
	Fatal(args ...any)
}

// sealSecret stores a secret directly, for tests that set many.
func (f *fixture) sealSecret(t fataler, scope, owner, name, value string, workspaces []string) {
	t.Helper()
	sealed, err := f.s.Vault().Seal([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if workspaces == nil {
		workspaces = []string{}
	}
	list, _ := json.Marshal(workspaces)
	if _, err := f.s.DB().SqlDB.Exec(
		`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at, workspaces) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), scope, owner, name, sealed, "2026-01-01T00:00:00.000Z", string(list),
	); err != nil {
		t.Fatal(err)
	}
}

// fewChecks lowers rapid's number of checks to n for the test, which must
// not run in parallel: every check starts whole sessions.
func fewChecks(t *testing.T, n int) {
	t.Helper()
	fl := flag.Lookup("rapid.checks")
	if fl == nil {
		return
	}
	old := fl.Value.String()
	if cur, err := strconv.Atoi(old); err == nil && cur <= n {
		return
	}
	if err := fl.Value.Set(strconv.Itoa(n)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fl.Value.Set(old) })
}

// bg is the context of the tests' direct calls.
func bg() context.Context { return context.Background() }

// sortedKeys are the keys of m, sorted.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// message is a message as the API answers it.
type message struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Mode      string `json:"mode"`
	State     string `json:"state"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
}

// messagesPath is the path of task n's messages, or of the message id.
func messagesPath(n int64, id ...string) string {
	p := fmt.Sprintf("/api/v1/tasks/%d/messages", n)
	for _, s := range id {
		p += "/" + s
	}
	return p
}

// send posts the body as a message to task n with the member's key.
func (f *fixture) send(t *testing.T, n int64, body any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, messagesPath(n), f.memberKey, body)
}

// sendMessage sends the text to task n with the mode, none when "", and
// answers the message, failing the test on anything but 201.
func (f *fixture) sendMessage(t *testing.T, n int64, text, mode string) message {
	t.Helper()
	body := map[string]any{"text": text}
	if mode != "" {
		body["mode"] = mode
	}
	r := f.send(t, n, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("sending %q to task %d: status %d: %s", text, n, r.Status, r.Body)
	}
	var m message
	r.JSON(t, &m)
	return m
}

// queue lists the queued messages of task n with the member's key.
func (f *fixture) queue(t *testing.T, n int64) []message {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, messagesPath(n), f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("listing the messages of task %d: status %d: %s", n, r.Status, r.Body)
	}
	var list struct {
		Messages []message `json:"messages"`
	}
	r.JSON(t, &list)
	return list.Messages
}

// countMessages counts the stored messages of task n, whatever their
// state.
func (f *fixture) countMessages(t *testing.T, n int64) int {
	t.Helper()
	var c int
	if err := f.s.DB().SqlDB.QueryRow(
		`SELECT COUNT(*) FROM outpost_messages m JOIN outpost_tasks t ON t.id = m.task_id WHERE t.number = ?`, n).Scan(&c); err != nil {
		t.Fatalf("counting the messages of task %d: %v", n, err)
	}
	return c
}

// agentRecord reads the fake agent's record of task n.
func (f *fixture) agentRecord(t *testing.T, n int64) agenttest.Record {
	t.Helper()
	rec, err := agenttest.ReadRecord(filepath.Join(f.eng.VolumeDir(containerName(n)), "home"))
	if err != nil {
		t.Fatalf("reading the fake agent's record of task %d: %v", n, err)
	}
	return rec
}

// received is every message the fake agent read for task n, in order,
// across its runs.
func (f *fixture) received(t *testing.T, n int64) []agenttest.Message {
	t.Helper()
	var out []agenttest.Message
	for _, run := range f.agentRecord(t, n).Runs {
		out = append(out, run.Messages...)
	}
	return out
}

// texts are the texts of the messages.
func texts(msgs []agenttest.Message) []string {
	out := []string{}
	for _, m := range msgs {
		out = append(out, m.Text)
	}
	return out
}

// userEvent is the user event holding text, failing the test when there
// is none.
func userEvent(t *testing.T, events []event, text string) event {
	t.Helper()
	for _, e := range ofKind(events, "user") {
		if e.Data["text"] == text {
			return e
		}
	}
	t.Fatalf("no user event holds %q", text)
	return event{}
}

// newFixtureOn starts the server on the local engine eng, which must have
// the fake agent on its PATH, with the options; the engine may outlive the
// server.
func newFixtureOn(t *testing.T, eng *enginetest.Local, opts ...servertest.Option) *fixture {
	t.Helper()
	f := &fixture{eng: eng}
	f.s = servertest.New(t, append([]servertest.Option{servertest.WithEngine(eng)}, opts...)...)
	f.adminID, f.adminKey = f.s.AdminKey(t)
	f.memberID, f.memberKey = f.s.MakeMember(t, "mia")
	f.s.ConnectAccount(t, f.memberKey, "claude-code", "api_key", "mine")
	return f
}

// taskPath is the path of task n, followed by the parts given.
func taskPath(n int64, parts ...string) string {
	p := fmt.Sprintf("/api/v1/tasks/%d", n)
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

// retry posts a retry of task n with the member's key.
func (f *fixture) retry(t *testing.T, n int64) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, taskPath(n, "retry"), f.memberKey, nil)
}

// archive posts the archive of task n with the member's key.
func (f *fixture) archive(t *testing.T, n int64) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, taskPath(n, "archive"), f.memberKey, nil)
}

// archived archives task n, failing the test on anything but 200, and
// answers the task.
func (f *fixture) archived(t *testing.T, n int64) view {
	t.Helper()
	r := f.archive(t, n)
	if r.Status != http.StatusOK {
		t.Fatalf("archiving task %d: status %d: %s", n, r.Status, r.Body)
	}
	var v view
	r.JSON(t, &v)
	return v
}

// setArchivedAt stores at as the time task n was archived.
func (f *fixture) setArchivedAt(t *testing.T, n int64, at time.Time) {
	t.Helper()
	if _, err := f.s.DB().SqlDB.Exec(`UPDATE outpost_tasks SET archived_at = ? WHERE number = ?`,
		at.UTC().Format(audit.TimeLayout), n); err != nil {
		t.Fatal(err)
	}
}

// createAll sends the create bodies from workers goroutines at once and
// answers each one's status and task, in the order of the bodies.
func (f *fixture) createAll(t *testing.T, workers int, bodies []map[string]any) ([]int, []view) {
	t.Helper()
	statuses, views := make([]int, len(bodies)), make([]view, len(bodies))
	errs := make([]error, len(bodies))
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				statuses[i], errs[i] = postJSON(f.s.URL+"/api/v1/tasks", f.memberKey, bodies[i], &views[i])
			}
		})
	}
	for i := range bodies {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("creating task %d of %d: %v", i+1, len(bodies), err)
		}
	}
	return statuses, views
}

// postJSON posts body as JSON to url with the credential and decodes the
// answer into v; it answers the status.
func postJSON(url, credential string, body, v any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+credential)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(v)
}

// noContainerLeft fails the test unless every container of task n was
// removed and none of the engine's execs still runs.
func (f *fixture) noContainerLeft(t *testing.T, n int64) {
	t.Helper()
	for _, c := range f.containersOf(n) {
		if !c.Removed {
			t.Fatalf("task %d's container %s was not removed", n, c.ID)
		}
	}
	eventually(t, fmt.Sprintf("the engine still runs %d execs", f.eng.Running()), func() bool { return f.eng.Running() == 0 })
}

// gitShim is a git on the engine's PATH, before the host's, that runs the
// host's git unless told to fail one of its commands.
type gitShim struct{ dir string }

// shimGit puts a gitShim on the engine's PATH.
func (f *fixture) shimGit(t *testing.T) *gitShim {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ -e '" + dir + "/fail-'\"$1\" ]; then\n" +
		"  echo \"fatal: $1 told to fail\" >&2\n" +
		"  echo \"fatal: exiting with 128\" >&2\n" +
		"  exit 128\n" +
		"fi\n" +
		"exec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.eng.PathDirs(dir)
	return &gitShim{dir: dir}
}

// fail makes git's command (clone, checkout) exit 128, or, with false, run
// again.
func (g *gitShim) fail(t *testing.T, command string, on bool) {
	t.Helper()
	path := filepath.Join(g.dir, "fail-"+command)
	if !on {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// restart shuts the fixture's server down and builds another on the same
// directories and engine, with the options, as a restarted server; the
// fixture's people keep their keys.
func (f *fixture) restart(t *testing.T, configDir, dataDir string, opts ...servertest.Option) *fixture {
	t.Helper()
	f.s.Shutdown()
	g := *f
	g.s = servertest.New(t, append([]servertest.Option{servertest.WithDirs(configDir, dataDir), servertest.WithEngine(f.eng)}, opts...)...)
	return &g
}

// storedEvents reads task n's transcript from the database, in order,
// without asking the server, which would be a client action.
func (f *fixture) storedEvents(t *testing.T, n int64) []event {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(
		`SELECT e.seq, e.at, e.kind, e.author, e.data FROM outpost_transcript e JOIN outpost_tasks t ON t.id = e.task_id
		  WHERE t.number = ? ORDER BY e.seq`, n)
	if err != nil {
		t.Fatalf("reading the transcript of task %d: %v", n, err)
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var e event
		var data string
		if err := rows.Scan(&e.Seq, &e.At, &e.Kind, &e.Author, &data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(data), &e.Data); err != nil {
			t.Fatalf("event %d of task %d holds %q: %v", e.Seq, n, data, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// lastAgentRun is the fake agent's latest run for task n.
func (f *fixture) lastAgentRun(t *testing.T, n int64) agenttest.RecordedRun {
	t.Helper()
	runs := f.agentRecord(t, n).Runs
	if len(runs) == 0 {
		t.Fatalf("the fake agent never ran for task %d", n)
	}
	return runs[len(runs)-1]
}
