// Package fakeparley is a stand-in Parley hub for tests. It serves the
// routes Outpost calls, in the shapes of Parley's API reference and of
// nightshift's fake hub: a workspace and its sync, the landing policy with
// its revisions and If-Match, the open issues in pages, and each
// workspace's repository over git's smart HTTP protocol. It records every
// request, can answer a route with an error or after a delay, and can be
// stopped and started again on the same address.
package fakeparley

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// The routes of the hub, as SetError, SetDelay and RequestsTo name them.
// RouteForks creates a task fork.
const (
	RouteWorkspace    = "GET /api/v1/workspaces/{slug}"
	RouteSync         = "POST /api/v1/workspaces/{slug}/sync"
	RoutePolicy       = "GET /api/v1/workspaces/{slug}/policy"
	RoutePutPolicy    = "PUT /api/v1/workspaces/{slug}/policy"
	RouteIssues       = "GET /api/v1/workspaces/{slug}/issues"
	RouteForks        = "POST /api/v1/workspaces/{slug}/forks"
	RouteRef          = "GET /api/v1/workspaces/{slug}/scm/refs/{name...}"
	RouteChanges      = "GET /api/v1/workspaces/{slug}/changes"
	RouteCreateChange = "POST /api/v1/workspaces/{slug}/changes"
	RouteIssue        = "GET /api/v1/workspaces/{slug}/issues/{number}"
	RouteChecks       = "GET /api/v1/workspaces/{slug}/changes/{number}/checks"
	// RouteChangeByCommit finds the change and version of a commit.
	RouteChangeByCommit = "GET /api/v1/workspaces/{slug}/changes/by-commit/{sha}"
	// RouteUpdateChange changes a change's state, draft to open.
	RouteUpdateChange = "PATCH /api/v1/workspaces/{slug}/changes/{number}"
	// RoutePutCheck reports a check's result on a version of a change.
	RoutePutCheck = "PUT /api/v1/workspaces/{slug}/changes/{number}/checks/{name}"
	// RouteGit is every request of git over HTTP, under /git/.
	RouteGit = "git"
	// RouteLand lands a change's version; RouteLandStatus reads a landing.
	RouteLand       = "POST /api/v1/workspaces/{slug}/changes/{number}/land"
	RouteLandStatus = "GET /api/v1/workspaces/{slug}/lands/{id}"
	// RoutePush pushes a branch of the workspace to its origin.
	RoutePush = "POST /api/v1/workspaces/{slug}/branches/{name}/push"
	// RouteRevert opens a change that reverts a landed change's landing.
	RouteRevert = "POST /api/v1/workspaces/{slug}/changes/{number}/revert"
	// RouteChange reads a change.
	RouteChange = "GET /api/v1/workspaces/{slug}/changes/{number}"
	// RouteAbandon abandons an open or draft change.
	RouteAbandon = "POST /api/v1/workspaces/{slug}/changes/{number}/abandon"
	// RouteCommentIssue comments on an issue: {body}.
	RouteCommentIssue = "POST /api/v1/workspaces/{slug}/issues/{number}/comments"
	// RouteCloseIssue closes an issue, with {comment} when one is given.
	RouteCloseIssue = "POST /api/v1/workspaces/{slug}/issues/{number}/close"
)

// The answers QueueLand scripts for a land request.
const (
	// LandLanded merges the change's head into main and answers 200
	// landed with the merge commit.
	LandLanded = "landed"
	// LandRunning answers 202 running; the landing merges as LandLanded
	// at its first read.
	LandRunning = "running"
	// LandConflict answers 409 land_conflict.
	LandConflict = "conflict"
	// LandBlocked answers 409 policy_blocked.
	LandBlocked = "blocked"
	// LandFailed answers 503 land_failed.
	LandFailed = "failed"
	// LandRunningConflict answers 202 running; the landing ends conflict
	// at its first read, its reason the answer's message.
	LandRunningConflict = "running_conflict"
	// LandRunningBlocked answers 202 running; the landing ends blocked at
	// its first read, its reason the answer's message.
	LandRunningBlocked = "running_blocked"
	// LandLost merges as LandLanded, then answers 503 land_failed: the
	// answer to a landing that happened is lost.
	LandLost = "lost"
)

// LandAnswer is a scripted answer to one land request: its kind, one of
// the Land constants, and the message of an error answer ("" for a
// default one).
type LandAnswer struct {
	Kind    string
	Message string
}

// DefaultToken is the credential a new hub accepts.
const DefaultToken = "parley_pat_t1_secret"

// DefaultOrg is the organization AddWorkspace puts a workspace in.
const DefaultOrg = "acme"

// Request is one request the hub received.
type Request struct {
	// Route is the route it matched, one of the Route constants, or "" for
	// none.
	Route  string
	Method string
	Path   string
	// Query is the raw query, without "?".
	Query  string
	Header http.Header
	Body   []byte
	// Status is the status the hub answered.
	Status int
}

// SyncBranch is one branch a sync reports.
type SyncBranch struct {
	Name      string `json:"name"`
	Result    string `json:"result"`
	LocalSHA  string `json:"local_sha"`
	OriginSHA string `json:"origin_sha"`
}

// Issue is an issue of a workspace's forge.
type Issue struct {
	Number int64
	Title  string
	Body   string
	// State is open or closed; empty is open.
	State string
	// IsPR makes it a pull request.
	IsPR bool
	// URL is its web page; https://forge.example/<org>/<slug>/issues/<n>
	// when empty.
	URL string
}

// Policy is a landing policy in Parley's normal form.
type Policy struct {
	Revision int         `json:"revision"`
	Default  Requirement `json:"default"`
	Rules    []Rule      `json:"rules"`
}

// Rule is one rule of a policy.
type Rule struct {
	Name    string   `json:"name"`
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude"`
	// Targets is absent from the document when nil.
	Targets []string    `json:"targets,omitempty"`
	Require Requirement `json:"require"`
}

// Requirement is what a rule, or the default, demands of a change.
type Requirement struct {
	Approvals   int      `json:"approvals"`
	Approvers   []string `json:"approvers"`
	Checks      []string `json:"checks"`
	FreshChecks bool     `json:"fresh_checks"`
	Block       bool     `json:"block"`
	Agents      []string `json:"agents"`
	FreshAgents bool     `json:"fresh_agents"`
}

// PolicyPut is one PUT of a policy the hub received, whatever it answered.
type PolicyPut struct {
	IfMatch string
	Body    json.RawMessage
}

type workspace struct {
	slug, org string
	repo      *gitrepo.Repo
	sync      []SyncBranch // nil: every branch of the repository up_to_date
	issues    []Issue
	policy    map[string]any // the document without revision, updated_at, updated_by
	revision  int
	updatedAt string
	puts      []PolicyPut
	changes   []Change
	checks    map[string][]CheckResult // "<number>/<version>" → its check results
	reports   []CheckReport            // the checks reported through the API, in order
	lands     []LandAnswer             // the next land requests' answers, first first
	running   map[string]int           // the running landings' ids → their changes
	ends      map[string]LandAnswer    // how running landings that do not land end
}

// Change is a change of a workspace: its number, state, source (the
// workspace and branch it lands from) and current version with its head.
type Change struct {
	Number          int
	State           string // draft, open, landed or abandoned
	SourceWorkspace string
	SourceBranch    string
	Version         int
	HeadSHA         string
	Title           string
	Intent          string

	// shas are the heads of the change's versions, the first version's
	// first.
	shas []string
	// landed is the merge commit of the change's landing.
	landed string
}

// CheckResult is a check's result on a version of a change.
type CheckResult struct {
	Name    string
	Status  string // pending, passed or failed
	Summary string
}

// CheckReport is a check result reported through the API, on the version
// of the change.
type CheckReport struct {
	Change  int
	Version int
	CheckResult
}

// Hub is a running fake Parley hub.
type Hub struct {
	addr string

	mu         sync.Mutex
	srv        *http.Server
	quit       chan struct{}
	token      string
	workspaces map[string]*workspace
	errors     map[string]scripted
	delays     map[string]time.Duration
	requests   []Request
	pageSize   int

	dir    string     // where forks' repositories go
	forkMu sync.Mutex // serializes the creation of forks
}

type scripted struct {
	status  int
	message string
}

// New starts a hub on a free loopback port, stopped when the test ends.
func New(t testing.TB) *Hub {
	t.Helper()
	h := &Hub{
		token:      DefaultToken,
		workspaces: map[string]*workspace{},
		errors:     map[string]scripted{},
		delays:     map[string]time.Duration{},
		pageSize:   200,
		dir:        t.TempDir(),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fakeparley: %v", err)
	}
	h.addr = ln.Addr().String()
	h.serve(ln)
	t.Cleanup(h.Stop)
	return h
}

// URL is the hub's base URL, http://<Addr>.
func (h *Hub) URL() string { return "http://" + h.addr }

// Addr is the address the hub listens on.
func (h *Hub) Addr() string { return h.addr }

// Token is the credential the hub accepts.
func (h *Hub) Token() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}

// SetToken makes token the one credential the hub accepts.
func (h *Hub) SetToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
}

// AddWorkspace adds the workspace slug of DefaultOrg with a new repository
// holding main with one commit, and returns the repository.
func (h *Hub) AddWorkspace(t testing.TB, slug string) *gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.workspaces[slug] = &workspace{
		slug: slug, org: DefaultOrg, repo: repo,
		policy: normalized(map[string]any{}),
	}
	return repo
}

// GitURL is the clone URL of the workspace slug,
// <URL>/git/<org>/<slug>.git.
func (h *Hub) GitURL(slug string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	org := DefaultOrg
	if ws := h.workspaces[slug]; ws != nil {
		org = ws.org
	}
	return h.URL() + "/git/" + org + "/" + slug + ".git"
}

// SetSync makes a sync of slug answer branches; with none, a sync answers
// every branch of the repository up_to_date.
func (h *Hub) SetSync(slug string, branches ...SyncBranch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.workspace(slug).sync = slices.Clone(branches)
}

// AddIssue gives the workspace slug the issue, after those it has.
func (h *Hub) AddIssue(slug string, is Issue) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws := h.workspace(slug)
	if is.State == "" {
		is.State = "open"
	}
	if is.URL == "" {
		is.URL = fmt.Sprintf("https://forge.example/%s/%s/issues/%d", ws.org, slug, is.Number)
	}
	ws.issues = append(ws.issues, is)
}

// SetIssuePageSize makes a page of issues hold at most n, whatever limit
// the request asks for.
func (h *Hub) SetIssuePageSize(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pageSize = n
}

// SetPolicy stores p as the policy of slug, at p.Revision.
func (h *Hub) SetPolicy(slug string, p Policy) {
	raw, _ := json.Marshal(struct {
		Default Requirement `json:"default"`
		Rules   []Rule      `json:"rules"`
	}{p.Default, p.Rules})
	h.SetPolicyJSON(slug, p.Revision, string(raw))
}

// SetPolicyJSON stores the document as the policy of slug at revision,
// keeping every member it holds.
func (h *Hub) SetPolicyJSON(slug string, revision int, document string) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(document), &doc); err != nil {
		panic("fakeparley: SetPolicyJSON: " + err.Error())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ws := h.workspace(slug)
	ws.policy = normalized(doc)
	ws.revision = revision
	ws.updatedAt = "2026-12-01T00:00:00Z"
}

// Policy is the policy of slug as the hub holds it.
func (h *Hub) Policy(slug string) Policy {
	raw := h.PolicyJSON(slug)
	var p Policy
	_ = json.Unmarshal(raw, &p)
	return p
}

// PolicyJSON is the policy document of slug with its revision, as GET
// answers it.
func (h *Hub) PolicyJSON(slug string) json.RawMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, _ := json.Marshal(h.policyBody(h.workspace(slug)))
	return raw
}

// PolicyPuts is every PUT of the policy of slug, in order.
func (h *Hub) PolicyPuts(slug string) []PolicyPut {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.workspace(slug).puts)
}

// SetError makes every later request of route answer status with
// Parley's error envelope holding message; status 0 clears it.
func (h *Hub) SetError(route string, status int, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status == 0 {
		delete(h.errors, route)
		return
	}
	h.errors[route] = scripted{status: status, message: message}
}

// FailIssues makes every later issue comment and close answer 500, or
// they work again.
func (h *Hub) FailIssues(fail bool) {
	status := 0
	if fail {
		status = http.StatusInternalServerError
	}
	h.SetError(RouteCommentIssue, status, "issues are failing")
	h.SetError(RouteCloseIssue, status, "issues are failing")
}

// FailForks makes every later fork answer 500, or forks work again.
func (h *Hub) FailForks(fail bool) {
	status := 0
	if fail {
		status = http.StatusInternalServerError
	}
	h.SetError(RouteForks, status, "forks are failing")
}

// SetDelay makes the hub hold every later request of route for d before
// answering it; 0 clears it.
func (h *Hub) SetDelay(route string, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delays[route] = d
}

// Requests is every request the hub received, in order.
func (h *Hub) Requests() []Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.requests)
}

// RequestsTo is every request of route, in order.
func (h *Hub) RequestsTo(route string) []Request {
	var out []Request
	for _, r := range h.Requests() {
		if r.Route == route {
			out = append(out, r)
		}
	}
	return out
}

// Stop closes the hub's listener and every connection; a request then
// fails to connect, as to a hub that is down.
func (h *Hub) Stop() {
	h.mu.Lock()
	srv, quit := h.srv, h.quit
	h.srv, h.quit = nil, nil
	h.mu.Unlock()
	if srv != nil {
		close(quit)
		_ = srv.Close()
	}
}

// Start listens again on the address the hub had, with what it holds.
func (h *Hub) Start() {
	h.mu.Lock()
	running := h.srv != nil
	h.mu.Unlock()
	if running {
		return
	}
	var ln net.Listener
	var err error
	for range 100 {
		if ln, err = net.Listen("tcp", h.addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		panic("fakeparley: listening again on " + h.addr + ": " + err.Error())
	}
	h.serve(ln)
}

func (h *Hub) serve(ln net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc(RouteWorkspace, h.route(RouteWorkspace, h.getWorkspace))
	mux.HandleFunc(RouteSync, h.route(RouteSync, h.syncWorkspace))
	mux.HandleFunc(RoutePolicy, h.route(RoutePolicy, h.getPolicy))
	mux.HandleFunc(RoutePutPolicy, h.route(RoutePutPolicy, h.putPolicy))
	mux.HandleFunc(RouteIssues, h.route(RouteIssues, h.listIssues))
	mux.HandleFunc(RouteForks, h.route(RouteForks, h.createFork))
	mux.HandleFunc(RouteRef, h.route(RouteRef, h.getRef))
	mux.HandleFunc(RouteChanges, h.route(RouteChanges, h.listChanges))
	mux.HandleFunc(RouteCreateChange, h.route(RouteCreateChange, h.createChange))
	mux.HandleFunc(RouteIssue, h.route(RouteIssue, h.getIssue))
	// The checks of a change and the change of a commit share one
	// pattern, which Go's mux could not tell apart.
	mux.HandleFunc("GET /api/v1/workspaces/{slug}/changes/{a}/{b}", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.PathValue("a") == "by-commit":
			r.SetPathValue("sha", r.PathValue("b"))
			h.route(RouteChangeByCommit, h.changeByCommit)(w, r)
		case r.PathValue("b") == "checks":
			r.SetPathValue("number", r.PathValue("a"))
			h.route(RouteChecks, h.listChecks)(w, r)
		default:
			h.record(r, "", nil, http.StatusNotFound)
			fail(w, http.StatusNotFound, "not_found", "no such route")
		}
	})
	mux.HandleFunc(RouteUpdateChange, h.route(RouteUpdateChange, h.updateChange))
	mux.HandleFunc(RoutePutCheck, h.route(RoutePutCheck, h.putCheck))
	mux.HandleFunc(RouteLand, h.route(RouteLand, h.land))
	mux.HandleFunc(RouteLandStatus, h.route(RouteLandStatus, h.landStatus))
	mux.HandleFunc(RouteRevert, h.route(RouteRevert, h.revert))
	mux.HandleFunc(RouteChange, h.route(RouteChange, h.getChange))
	mux.HandleFunc(RoutePush, h.route(RoutePush, h.push))
	mux.HandleFunc(RouteAbandon, h.route(RouteAbandon, h.abandonChange))
	mux.HandleFunc(RouteCommentIssue, h.route(RouteCommentIssue, h.commentIssue))
	mux.HandleFunc(RouteCloseIssue, h.route(RouteCloseIssue, h.closeIssue))
	mux.HandleFunc("/git/", h.route(RouteGit, h.git))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h.record(r, "", nil, http.StatusNotFound)
		fail(w, http.StatusNotFound, "not_found", "no such route")
	})
	srv := &http.Server{Handler: mux}
	h.mu.Lock()
	h.srv, h.quit = srv, make(chan struct{})
	h.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
}

// statusWriter keeps the status of an answer.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// route wraps a handler: it records the request, holds it for the route's
// delay, answers its scripted error, and checks the credential of the API.
func (h *Hub) route(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		sw := &statusWriter{ResponseWriter: w}
		defer func() { h.record(r, name, body, sw.status) }()

		h.mu.Lock()
		delay, failure, token, quit := h.delays[name], h.errors[name], h.token, h.quit
		h.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			case <-quit:
				return
			}
		}
		if failure.status != 0 {
			fail(sw, failure.status, errorType(failure.status), failure.message)
			return
		}
		if name != RouteGit && r.Header.Get("Authorization") != "Bearer "+token {
			fail(sw, http.StatusUnauthorized, "unauthenticated", "missing or unknown credential")
			return
		}
		next(sw, r)
	}
}

func (h *Hub) record(r *http.Request, route string, body []byte, status int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, Request{
		Route: route, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		Header: r.Header.Clone(), Body: body, Status: status,
	})
}

// errorType is Parley's error_type for a status.
func errorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusPreconditionFailed:
		return "revision_mismatch"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

// fail answers Parley's error envelope.
func fail(w http.ResponseWriter, status int, errorType, message string) {
	answer(w, status, map[string]any{"error": map[string]any{"code": status, "message": message, "error_type": errorType}})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// workspace returns the workspace slug, made without a repository when the
// hub has none; the caller holds h.mu.
func (h *Hub) workspace(slug string) *workspace {
	ws, ok := h.workspaces[slug]
	if !ok {
		ws = &workspace{slug: slug, org: DefaultOrg, policy: normalized(map[string]any{})}
		h.workspaces[slug] = ws
	}
	return ws
}

// found answers 404 and false for a workspace the hub does not hold.
func (h *Hub) found(w http.ResponseWriter, r *http.Request) (*workspace, bool) {
	h.mu.Lock()
	ws, ok := h.workspaces[r.PathValue("slug")]
	h.mu.Unlock()
	if !ok || ws.repo == nil {
		fail(w, http.StatusNotFound, "not_found", "workspace not found")
		return nil, false
	}
	return ws, true
}

func (h *Hub) workspaceObject(ws *workspace) map[string]any {
	head := ws.repo.Head(gitrepo.DefaultBranch)
	return map[string]any{
		"slug":            ws.slug,
		"kind":            "repository",
		"display_name":    ws.slug,
		"default_branch":  gitrepo.DefaultBranch,
		"owner_id":        "u_owner",
		"org_id":          "org_" + ws.org,
		"org_slug":        ws.org,
		"status":          "ready",
		"head_sha":        head,
		"origin_head_sha": head,
		"hub_url":         h.URL() + "/git/" + ws.org + "/" + ws.slug + ".git",
		"access":          "owner",
	}
}

func (h *Hub) getWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	answer(w, http.StatusOK, h.workspaceObject(ws))
}

// createFork creates the task fork {name} of a workspace: the workspace
// <slug>--<name> of the same organization, whose repository is a clone of
// the parent's, answered 201 as a workspace object. A fork that exists
// answers 409.
func (h *Hub) createFork(w http.ResponseWriter, r *http.Request) {
	parent, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		fail(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	slug := parent.slug + "--" + body.Name
	h.forkMu.Lock()
	defer h.forkMu.Unlock()
	h.mu.Lock()
	_, exists := h.workspaces[slug]
	h.mu.Unlock()
	if exists {
		fail(w, http.StatusConflict, "conflict", "workspace "+slug+" exists")
		return
	}
	dir := filepath.Join(h.dir, slug+".git")
	for _, args := range [][]string{
		{"clone", "--quiet", "--bare", parent.repo.Dir, dir},
		{"-C", dir, "config", "http.receivepack", "true"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = gitrepo.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			fail(w, http.StatusInternalServerError, "internal", fmt.Sprintf("git %s: %v: %s", args[0], err, out))
			return
		}
	}
	fork := &workspace{slug: slug, org: parent.org, repo: &gitrepo.Repo{Dir: dir}, policy: normalized(map[string]any{})}
	h.mu.Lock()
	h.workspaces[slug] = fork
	h.mu.Unlock()
	answer(w, http.StatusCreated, h.workspaceObject(fork))
}

func (h *Hub) syncWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	branches := slices.Clone(ws.sync)
	h.mu.Unlock()
	if branches == nil {
		for _, b := range ws.repo.Branches() {
			sha := ws.repo.Head(b)
			branches = append(branches, SyncBranch{Name: b, Result: "up_to_date", LocalSHA: sha, OriginSHA: sha})
		}
	}
	if branches == nil {
		branches = []SyncBranch{}
	}
	body := h.workspaceObject(ws)
	body["branches"] = branches
	answer(w, http.StatusOK, body)
}

// policyBody is the policy as GET answers it; the caller holds h.mu.
func (h *Hub) policyBody(ws *workspace) map[string]any {
	body := maps.Clone(ws.policy)
	body["revision"] = ws.revision
	if ws.revision == 0 {
		body["updated_at"], body["updated_by"] = nil, nil
	} else {
		body["updated_at"] = ws.updatedAt
		body["updated_by"] = map[string]any{"actor_type": "user", "actor_id": "u_owner", "username": "owner"}
	}
	return body
}

func (h *Hub) getPolicy(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	body, rev := h.policyBody(ws), ws.revision
	h.mu.Unlock()
	w.Header().Set("ETag", `"`+strconv.Itoa(rev)+`"`)
	answer(w, http.StatusOK, body)
}

var ruleName = regexp.MustCompile(`^[a-z0-9_-]{1,63}$`)

func (h *Hub) putPolicy(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	raw, _ := io.ReadAll(r.Body)
	ifMatch := r.Header.Get("If-Match")
	h.mu.Lock()
	ws.puts = append(ws.puts, PolicyPut{IfMatch: ifMatch, Body: raw})
	current := ws.revision
	h.mu.Unlock()

	if ifMatch != "" {
		if rev, err := strconv.Atoi(strings.Trim(ifMatch, `"`)); err != nil || rev != current {
			fail(w, http.StatusPreconditionFailed, "revision_mismatch",
				fmt.Sprintf("the policy is at revision %d, not %s", current, ifMatch))
			return
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		fail(w, http.StatusBadRequest, "invalid_policy", "the body is not a policy document")
		return
	}
	if msg := validate(doc); msg != "" {
		fail(w, http.StatusBadRequest, "invalid_policy", msg)
		return
	}
	h.mu.Lock()
	ws.policy = normalized(doc)
	ws.revision = current + 1
	ws.updatedAt = time.Now().UTC().Format(time.RFC3339)
	body, rev := h.policyBody(ws), ws.revision
	h.mu.Unlock()
	w.Header().Set("ETag", `"`+strconv.Itoa(rev)+`"`)
	answer(w, http.StatusOK, body)
}

// validate names the first thing in a written document that breaks
// Parley's policy format, or answers "".
func validate(doc map[string]any) string {
	for _, k := range []string{"revision", "updated_at", "updated_by"} {
		if _, ok := doc[k]; ok {
			return k + " is the hub's to set, not the writer's"
		}
	}
	rules, _ := doc["rules"].([]any)
	if _, ok := doc["rules"]; ok && doc["rules"] != nil && rules == nil {
		return "rules must be a list"
	}
	seen := map[string]bool{}
	for i, item := range rules {
		rule, ok := item.(map[string]any)
		if !ok {
			return fmt.Sprintf("rules[%d] is not an object", i)
		}
		name, _ := rule["name"].(string)
		switch {
		case name == "default" || !ruleName.MatchString(name):
			return fmt.Sprintf("rules[%d].name %q is not a rule name", i, name)
		case seen[name]:
			return fmt.Sprintf("rules[%d].name %q is taken by an earlier rule", i, name)
		}
		seen[name] = true
		paths, _ := rule["paths"].([]any)
		if len(paths) == 0 {
			return fmt.Sprintf("rule %q has no paths", name)
		}
		if _, ok := rule["require"].(map[string]any); !ok {
			return fmt.Sprintf("rule %q has no require", name)
		}
	}
	return ""
}

// normalized gives a document Parley's normal form: every requirement
// member present with its default, exclude present on every rule, and
// whatever else the document holds kept as it is.
func normalized(doc map[string]any) map[string]any {
	out := maps.Clone(doc)
	def, _ := doc["default"].(map[string]any)
	out["default"] = normalRequirement(def)
	rules, _ := doc["rules"].([]any)
	norm := make([]any, 0, len(rules))
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		rule = maps.Clone(rule)
		if _, ok := rule["exclude"]; !ok {
			rule["exclude"] = []any{}
		}
		req, _ := rule["require"].(map[string]any)
		rule["require"] = normalRequirement(req)
		norm = append(norm, rule)
	}
	out["rules"] = norm
	return out
}

func normalRequirement(req map[string]any) map[string]any {
	out := maps.Clone(req)
	if out == nil {
		out = map[string]any{}
	}
	defaults := map[string]any{
		"approvals": 0, "approvers": []any{"owner"}, "checks": []any{},
		"fresh_checks": false, "block": false, "agents": []any{}, "fresh_agents": false,
	}
	for k, v := range defaults {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	return out
}

func (h *Hub) listIssues(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	limit := 50
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 200 {
			fail(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 200")
			return
		}
		limit = n
	}
	offset := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "invalid_request", "cursor is not one the hub gave")
			return
		}
		offset = n
	}
	h.mu.Lock()
	limit = min(limit, h.pageSize)
	var matching []Issue
	for _, is := range ws.issues {
		if state == "all" || is.State == state {
			matching = append(matching, is)
		}
	}
	h.mu.Unlock()
	items := []map[string]any{}
	end := min(offset+limit, len(matching))
	for _, is := range matching[min(offset, len(matching)):end] {
		var closedAt any
		if is.State == "closed" {
			closedAt = "2026-11-02T00:00:00Z"
		}
		items = append(items, map[string]any{
			"number": is.Number, "title": is.Title, "body": is.Body, "state": is.State,
			"url": is.URL, "author": map[string]any{"login": "someone"}, "labels": []string{},
			"created_at": "2026-11-01T00:00:00Z", "updated_at": "2026-11-01T00:00:00Z",
			"closed_at": closedAt, "is_pr": is.IsPR,
		})
	}
	var next any
	if end < len(matching) {
		next = strconv.Itoa(end)
	}
	answer(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// Repo answers the repository of the workspace slug, a task fork's
// included; nil when the hub holds none.
func (h *Hub) Repo(slug string) *gitrepo.Repo {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ws, ok := h.workspaces[slug]; ok {
		return ws.repo
	}
	return nil
}

// AddChange adds a change to the workspace slug, or replaces the one of
// the same number.
func (h *Hub) AddChange(slug string, c Change) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws := h.workspace(slug)
	for i := range ws.changes {
		if ws.changes[i].Number == c.Number {
			ws.changes[i] = c
			return
		}
	}
	ws.changes = append(ws.changes, c)
}

// SetChangeChecks sets the check results of the version of the change
// number of the workspace slug.
func (h *Hub) SetChangeChecks(slug string, number, version int, results []CheckResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws := h.workspace(slug)
	if ws.checks == nil {
		ws.checks = map[string][]CheckResult{}
	}
	ws.checks[fmt.Sprintf("%d/%d", number, version)] = append([]CheckResult(nil), results...)
}

// getRef answers the ref object of a branch, named short or in full; a
// branch the repository lacks is 404 ref_not_found.
func (h *Hub) getRef(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	branch := strings.TrimPrefix(r.PathValue("name"), "refs/heads/")
	sha := ws.repo.Head(branch)
	if sha == "" {
		fail(w, http.StatusNotFound, "ref_not_found", "ref "+r.PathValue("name")+" not found")
		return
	}
	answer(w, http.StatusOK, map[string]any{
		"name": "refs/heads/" + branch, "kind": "branch", "sha": sha, "protected": false, "tracking": false, "change": nil,
	})
}

// page answers the items from the cursor's offset as one page of a list
// with the hub's page size.
func (h *Hub) page(w http.ResponseWriter, r *http.Request, items []map[string]any) {
	offset := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "invalid_request", "cursor is not one the hub gave")
			return
		}
		offset = n
	}
	h.mu.Lock()
	size := h.pageSize
	h.mu.Unlock()
	end := min(offset+size, len(items))
	var next any
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	out := append([]map[string]any{}, items[min(offset, len(items)):end]...)
	answer(w, http.StatusOK, map[string]any{"items": out, "next_cursor": next})
}

// listChanges answers the workspace's changes in the states asked (draft
// and open by default) whose source is in source_workspace when given.
func (h *Hub) listChanges(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	states := q["state"]
	if len(states) == 0 {
		states = []string{"draft", "open"}
	}
	source := q.Get("source_workspace")
	h.mu.Lock()
	h.versions(ws)
	changes := append([]Change(nil), ws.changes...)
	h.mu.Unlock()
	items := []map[string]any{}
	for _, c := range changes {
		if !slices.Contains(states, c.State) || (source != "" && c.SourceWorkspace != source) {
			continue
		}
		items = append(items, map[string]any{
			"workspace_slug": ws.slug, "number": c.Number, "ref": fmt.Sprintf("%s#%d", ws.slug, c.Number),
			"state": c.State, "target_branch": gitrepo.DefaultBranch,
			"source":  map[string]any{"workspace_slug": c.SourceWorkspace, "branch": c.SourceBranch},
			"version": c.Version, "head_sha": c.HeadSHA,
		})
	}
	h.page(w, r, items)
}

// listChecks answers the check results of the change's version (its
// current one by default), ordered by name.
func (h *Hub) listChecks(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	number, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	h.mu.Lock()
	var change *Change
	for i := range ws.changes {
		if ws.changes[i].Number == number {
			change = &ws.changes[i]
		}
	}
	version := 0
	if change != nil {
		version = change.Version
	}
	if v := r.URL.Query().Get("version"); v != "" {
		version, _ = strconv.Atoi(v)
	}
	results := append([]CheckResult(nil), ws.checks[fmt.Sprintf("%d/%d", number, version)]...)
	h.mu.Unlock()
	if change == nil {
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	slices.SortFunc(results, func(a, b CheckResult) int { return strings.Compare(a.Name, b.Name) })
	items := []map[string]any{}
	for _, c := range results {
		items = append(items, map[string]any{"name": c.Name, "change": number, "version": version, "status": c.Status})
	}
	h.page(w, r, items)
}

// git serves /git/<org>/<slug>.git/... with HTTP Basic: the password is the
// credential and the user name is ignored, as on Parley.
func (h *Hub) git(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/git/"), "/", 3)
	if len(parts) < 2 || !strings.HasSuffix(parts[1], ".git") {
		fail(w, http.StatusNotFound, "not_found", "no such repository")
		return
	}
	org, slug := parts[0], strings.TrimSuffix(parts[1], ".git")
	h.mu.Lock()
	ws := h.workspaces[slug]
	token := h.token
	h.mu.Unlock()
	if _, password, _ := r.BasicAuth(); password != token {
		w.Header().Set("WWW-Authenticate", `Basic realm="Parley"`)
		fail(w, http.StatusUnauthorized, "unauthenticated", "missing or unknown credential")
		return
	}
	if ws == nil || ws.repo == nil || ws.org != org {
		fail(w, http.StatusNotFound, "not_found", "no such repository")
		return
	}
	ws.repo.Handler("/git/"+org+"/"+slug+".git", nil).ServeHTTP(w, r)
}

// Changes are the changes of the workspace slug, in order.
func (h *Hub) Changes(slug string) []Change {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ws := h.workspaces[slug]; ws != nil {
		h.versions(ws)
		return append([]Change(nil), ws.changes...)
	}
	return nil
}

// createChange opens a change of the workspace from a branch of a
// workspace, itself or a fork, draft when asked: the source branch must
// exist, and the change is numbered after the workspace's last.
func (h *Hub) createChange(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		Source struct {
			WorkspaceSlug string `json:"workspace_slug"`
			Branch        string `json:"branch"`
		} `json:"source"`
		TargetBranch string `json:"target_branch"`
		Title        string `json:"title"`
		Intent       string `json:"intent"`
		Draft        bool   `json:"draft"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Source.Branch == "" || body.Title == "" {
		fail(w, http.StatusBadRequest, "invalid_request", "source.branch and title are required")
		return
	}
	source := body.Source.WorkspaceSlug
	if source == "" {
		source = ws.slug
	}
	h.mu.Lock()
	src := h.workspaces[source]
	h.mu.Unlock()
	if src == nil || src.repo == nil || !slices.Contains(src.repo.Branches(), body.Source.Branch) {
		fail(w, http.StatusUnprocessableEntity, "invalid_source", "no branch "+body.Source.Branch+" in workspace "+source)
		return
	}
	state := "open"
	if body.Draft {
		state = "draft"
	}
	h.mu.Lock()
	c := Change{Number: len(ws.changes) + 1, State: state, SourceWorkspace: source, SourceBranch: body.Source.Branch,
		Version: 1, HeadSHA: src.repo.Head(body.Source.Branch), Title: body.Title, Intent: body.Intent}
	c.shas = []string{c.HeadSHA}
	for _, old := range ws.changes {
		c.Number = max(c.Number, old.Number+1)
	}
	ws.changes = append(ws.changes, c)
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{
		"workspace_slug": ws.slug, "number": c.Number, "ref": fmt.Sprintf("%s#%d", ws.slug, c.Number),
		"state": c.State, "target_branch": gitrepo.DefaultBranch, "title": c.Title, "intent": c.Intent,
		"source":  map[string]any{"workspace_slug": c.SourceWorkspace, "branch": c.SourceBranch},
		"version": c.Version, "head_sha": c.HeadSHA,
	})
}

// versions moves each draft or open change of the workspace to a new
// version when the head of its source branch moved, keeping the head of
// every version. The hub's lock is held.
func (h *Hub) versions(ws *workspace) {
	for i := range ws.changes {
		c := &ws.changes[i]
		if len(c.shas) == 0 && c.HeadSHA != "" {
			c.shas = []string{c.HeadSHA}
		}
		if c.State == "landed" {
			continue
		}
		src := h.workspaces[c.SourceWorkspace]
		if src == nil || src.repo == nil {
			continue
		}
		if head := src.repo.Head(c.SourceBranch); head != "" && head != c.HeadSHA {
			c.HeadSHA = head
			c.shas = append(c.shas, head)
			c.Version = len(c.shas)
		}
	}
}

// changeByCommit answers the change and version whose head is the commit
// sha, {change, version, landed}; 404 change_not_found when no version of
// a change of the workspace has it.
func (h *Hub) changeByCommit(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	h.mu.Lock()
	h.versions(ws)
	var found map[string]any
	for _, c := range ws.changes {
		for i, head := range c.shas {
			if head == sha {
				found = map[string]any{"change": c.Number, "version": i + 1, "landed": c.State == "landed"}
			}
		}
	}
	h.mu.Unlock()
	if found == nil {
		fail(w, http.StatusNotFound, "change_not_found", "no change has the commit "+sha)
		return
	}
	answer(w, http.StatusOK, found)
}

// updateChange changes the state of a change: {"state": "open"} makes a
// draft open. 404 change_not_found for a change the workspace lacks.
func (h *Hub) updateChange(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.State != "open" {
		fail(w, http.StatusBadRequest, "invalid_request", "state must be open")
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	h.versions(ws)
	var c *Change
	for i := range ws.changes {
		if ws.changes[i].Number == number {
			c = &ws.changes[i]
		}
	}
	if c == nil {
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	if c.State == "draft" {
		c.State = "open"
	}
	out := map[string]any{"workspace_slug": ws.slug, "number": c.Number, "state": c.State, "version": c.Version, "head_sha": c.HeadSHA}
	h.mu.Unlock()
	answer(w, http.StatusOK, out)
}

// issueOf answers the issue of the path's number in the path's workspace,
// with the lock held; nil, the lock released and a 404 written, for none.
func (h *Hub) issueOf(w http.ResponseWriter, r *http.Request) *Issue {
	ws, ok := h.found(w, r)
	if !ok {
		return nil
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.mu.Lock()
	for i := range ws.issues {
		if err == nil && ws.issues[i].Number == number && !ws.issues[i].IsPR {
			return &ws.issues[i]
		}
	}
	h.mu.Unlock()
	fail(w, http.StatusNotFound, "not_found", "issue not found")
	return nil
}

// commentIssue takes {body}, a non-empty comment on an issue.
func (h *Hub) commentIssue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Body == "" {
		fail(w, http.StatusBadRequest, "invalid_request", "body is required")
		return
	}
	is := h.issueOf(w, r)
	if is == nil {
		return
	}
	n := is.Number
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{"issue": n, "body": body.Body})
}

// closeIssue closes an issue, taking an optional {comment}.
func (h *Hub) closeIssue(w http.ResponseWriter, r *http.Request) {
	is := h.issueOf(w, r)
	if is == nil {
		return
	}
	is.State = "closed"
	n := is.Number
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"number": n, "state": "closed"})
}

// abandonChange abandons a change that has not landed: its state becomes
// abandoned; 404 change_not_found for none, 409 conflict for a landed
// one.
func (h *Hub) abandonChange(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	var c *Change
	for i := range ws.changes {
		if ws.changes[i].Number == number {
			c = &ws.changes[i]
		}
	}
	switch {
	case c == nil:
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	case c.State == "landed":
		h.mu.Unlock()
		fail(w, http.StatusConflict, "conflict", "the change has landed")
		return
	}
	c.State = "abandoned"
	out := map[string]any{"workspace_slug": ws.slug, "number": c.Number, "state": c.State}
	h.mu.Unlock()
	answer(w, http.StatusOK, out)
}

// putCheck reports the check name's result on a version of the change,
// {status, version, summary}: status pending, passed or failed, and
// version a version the change has had; it replaces the check's earlier
// result on that version.
func (h *Hub) putCheck(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		Status  string `json:"status"`
		Version int    `json:"version"`
		Summary string `json:"summary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !slices.Contains([]string{"pending", "passed", "failed"}, body.Status) {
		fail(w, http.StatusBadRequest, "invalid_request", "status must be pending, passed or failed")
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	name := r.PathValue("name")
	h.mu.Lock()
	h.versions(ws)
	var c *Change
	for i := range ws.changes {
		if ws.changes[i].Number == number {
			c = &ws.changes[i]
		}
	}
	if c == nil {
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	if body.Version < 1 || body.Version > c.Version {
		h.mu.Unlock()
		fail(w, http.StatusUnprocessableEntity, "invalid_version", fmt.Sprintf("change %d has no version %d", number, body.Version))
		return
	}
	if ws.checks == nil {
		ws.checks = map[string][]CheckResult{}
	}
	key := fmt.Sprintf("%d/%d", number, body.Version)
	result := CheckResult{Name: name, Status: body.Status, Summary: body.Summary}
	results := slices.DeleteFunc(ws.checks[key], func(c CheckResult) bool { return c.Name == name })
	ws.checks[key] = append(results, result)
	ws.reports = append(ws.reports, CheckReport{Change: number, Version: body.Version, CheckResult: result})
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"name": name, "change": number, "version": body.Version, "status": body.Status, "summary": body.Summary})
}

// CheckReports are the checks reported on the changes of the workspace
// slug through the API, in order.
func (h *Hub) CheckReports(slug string) []CheckReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ws := h.workspaces[slug]; ws != nil {
		return slices.Clone(ws.reports)
	}
	return nil
}

// getIssue answers the issue of the number, 404 for none.
func (h *Hub) getIssue(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.mu.Lock()
	var found *Issue
	for i := range ws.issues {
		if err == nil && ws.issues[i].Number == number {
			is := ws.issues[i]
			found = &is
		}
	}
	h.mu.Unlock()
	if found == nil {
		fail(w, http.StatusNotFound, "not_found", "issue not found")
		return
	}
	answer(w, http.StatusOK, map[string]any{
		"number": found.Number, "title": found.Title, "body": found.Body, "state": found.State,
		"url": found.URL, "author": map[string]any{"login": "someone"}, "labels": []string{},
		"created_at": "2026-11-01T00:00:00Z", "updated_at": "2026-11-01T00:00:00Z", "is_pr": found.IsPR,
	})
}

// QueueLand scripts the answers of the workspace slug's next land
// requests, one each, after those queued before; a land request with
// none queued lands.
func (h *Hub) QueueLand(slug string, answers ...LandAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws := h.workspace(slug)
	ws.lands = append(ws.lands, answers...)
}

// land lands the version {expected_version} of the change, which must be
// the change's current one (409 version_mismatch otherwise), as the next
// queued answer says: by default it merges the change's head into main
// and answers {id, state: landed, landed_sha}.
func (h *Hub) land(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		ExpectedVersion *int `json:"expected_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ExpectedVersion == nil {
		fail(w, http.StatusBadRequest, "invalid_request", "expected_version is required")
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	h.versions(ws)
	c := ws.change(number)
	switch {
	case c == nil:
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	case c.State == "landed":
		h.mu.Unlock()
		fail(w, http.StatusConflict, "already_landed", "the change has landed")
		return
	case c.Version != *body.ExpectedVersion:
		h.mu.Unlock()
		fail(w, http.StatusConflict, "version_mismatch", fmt.Sprintf("the change is at version %d", c.Version))
		return
	}
	next := LandAnswer{Kind: LandLanded}
	if len(ws.lands) > 0 {
		next, ws.lands = ws.lands[0], ws.lands[1:]
	}
	if next.Kind == LandRunning || next.Kind == LandRunningConflict || next.Kind == LandRunningBlocked {
		id := fmt.Sprintf("land_%d_%d", number, len(h.requests))
		if ws.running == nil {
			ws.running, ws.ends = map[string]int{}, map[string]LandAnswer{}
		}
		ws.running[id] = number
		if next.Kind != LandRunning {
			ws.ends[id] = next
		}
		h.mu.Unlock()
		answer(w, http.StatusAccepted, map[string]any{"id": id, "state": "running"})
		return
	}
	h.mu.Unlock()
	switch next.Kind {
	case LandConflict:
		fail(w, http.StatusConflict, "land_conflict", cmp.Or(next.Message, "the change conflicts with main"))
		return
	case LandBlocked:
		fail(w, http.StatusConflict, "policy_blocked", cmp.Or(next.Message, "the policy does not allow the landing"))
		return
	case LandFailed:
		fail(w, http.StatusServiceUnavailable, "land_failed", cmp.Or(next.Message, "the landing failed"))
		return
	case LandLost:
		h.merge(httptest.NewRecorder(), ws, number, fmt.Sprintf("land_%d_%d", number, *body.ExpectedVersion))
		fail(w, http.StatusServiceUnavailable, "land_failed", cmp.Or(next.Message, "the answer was lost"))
		return
	}
	h.merge(w, ws, number, fmt.Sprintf("land_%d_%d", number, *body.ExpectedVersion))
}

// getChange answers a change of the workspace, {number, state, version,
// landed: {sha} or null}; 404 change_not_found for none.
func (h *Hub) getChange(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	h.versions(ws)
	c := ws.change(number)
	var out map[string]any
	if c != nil {
		var landed any
		if c.State == "landed" {
			landed = map[string]any{"sha": c.landed}
		}
		out = map[string]any{"number": c.Number, "state": c.State, "version": c.Version, "landed": landed}
	}
	h.mu.Unlock()
	if out == nil {
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	answer(w, http.StatusOK, out)
}

// landStatus reads a landing: a running one merges now, or ends as its
// answer says.
func (h *Hub) landStatus(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	h.mu.Lock()
	number, running := ws.running[id]
	end, ends := ws.ends[id]
	delete(ws.running, id)
	delete(ws.ends, id)
	h.mu.Unlock()
	if !running {
		fail(w, http.StatusNotFound, "land_not_found", "landing not found")
		return
	}
	if ends {
		state, reason := "conflict", cmp.Or(end.Message, "the change conflicts with main")
		if end.Kind == LandRunningBlocked {
			state, reason = "blocked", cmp.Or(end.Message, "the policy does not allow the landing")
		}
		answer(w, http.StatusOK, map[string]any{"id": id, "state": state, "reason": reason})
		return
	}
	h.merge(w, ws, number, id)
}

// merge merges the change's head, fetched from its source workspace, into
// the workspace's main, marks the change landed and answers the landing
// id as landed; a head that does not merge answers 409 land_conflict.
func (h *Hub) merge(w http.ResponseWriter, ws *workspace, number int, id string) {
	h.mu.Lock()
	c := ws.change(number)
	if c == nil {
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	}
	head := c.HeadSHA
	var from *gitrepo.Repo
	if src := h.workspaces[c.SourceWorkspace]; src != nil {
		from = src.repo
	}
	h.mu.Unlock()
	landed, err := ws.repo.Merge(from, gitrepo.DefaultBranch, head, fmt.Sprintf("Land change %d", number))
	if errors.Is(err, gitrepo.ErrConflict) {
		fail(w, http.StatusConflict, "land_conflict", "the change conflicts with main")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	h.mu.Lock()
	if c := ws.change(number); c != nil {
		c.State, c.landed = "landed", landed
	}
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"id": id, "state": "landed", "landed_sha": landed})
}

// push answers the push of a branch of the workspace to its origin as
// pushed, at the branch's head; a branch the workspace lacks answers 404
// branch_not_found. SetError answers a refusal.
func (h *Hub) push(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	head := ws.repo.Head(name)
	if head == "" {
		fail(w, http.StatusNotFound, "branch_not_found", fmt.Sprintf("workspace %q has no branch %q", ws.slug, name))
		return
	}
	answer(w, http.StatusOK, map[string]any{"branch": name, "sha": head, "remote": "origin",
		"remote_url": "https://origin.example/" + ws.slug + ".git", "result": "pushed"})
}

// revert opens the change that reverts a landed change: the branch
// revert-<n> of the workspace, one commit on main undoing the landing's
// merge, as an open change at version 1; a change that has not landed
// answers 409 not_landed.
func (h *Hub) revert(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.found(w, r)
	if !ok {
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	c := ws.change(number)
	var landed string
	if c != nil {
		landed = c.landed
	}
	h.mu.Unlock()
	switch {
	case c == nil:
		fail(w, http.StatusNotFound, "change_not_found", "change not found")
		return
	case landed == "":
		fail(w, http.StatusConflict, "not_landed", "the change has not landed")
		return
	}
	branch := fmt.Sprintf("revert-%d", number)
	head, err := ws.repo.Revert(branch, gitrepo.DefaultBranch, landed, fmt.Sprintf("Revert change %d", number))
	if errors.Is(err, gitrepo.ErrConflict) {
		fail(w, http.StatusConflict, "revert_conflict", "the revert conflicts with main")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	h.mu.Lock()
	rc := Change{Number: 1, State: "open", SourceWorkspace: ws.slug, SourceBranch: branch, Version: 1, HeadSHA: head,
		Title: fmt.Sprintf("Revert change %d", number), shas: []string{head}}
	for _, old := range ws.changes {
		rc.Number = max(rc.Number, old.Number+1)
	}
	ws.changes = append(ws.changes, rc)
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{
		"workspace_slug": ws.slug, "number": rc.Number, "ref": fmt.Sprintf("%s#%d", ws.slug, rc.Number),
		"state": rc.State, "target_branch": gitrepo.DefaultBranch, "title": rc.Title, "intent": "",
		"source":  map[string]any{"workspace_slug": rc.SourceWorkspace, "branch": rc.SourceBranch},
		"version": rc.Version, "head_sha": rc.HeadSHA,
	})
}

// change is the workspace's change of the number, nil for none. The
// hub's lock is held.
func (ws *workspace) change(number int) *Change {
	for i := range ws.changes {
		if ws.changes[i].Number == number {
			return &ws.changes[i]
		}
	}
	return nil
}
