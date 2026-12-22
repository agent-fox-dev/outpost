// Package fakegitlab is a stand-in for GitLab's REST API v4 and its git
// over HTTP, for tests: projects addressed by their URL-encoded path, their
// branches, commits and commit statuses, issues with notes, and merge
// requests that merge with a merge commit in a backing bare repository.
// It records every request, and answers scripted errors and delays.
package fakegitlab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// The routes of the API, as Request.Route names them.
const (
	RouteProject      = "GET /api/v4/projects/{id}"
	RouteBranch       = "GET /api/v4/projects/{id}/repository/branches/{branch}"
	RouteCommit       = "GET /api/v4/projects/{id}/repository/commits/{sha}"
	RouteStatuses     = "GET /api/v4/projects/{id}/repository/commits/{sha}/statuses"
	RouteCreateStatus = "POST /api/v4/projects/{id}/statuses/{sha}"
	RouteIssues       = "GET /api/v4/projects/{id}/issues"
	RouteIssue        = "GET /api/v4/projects/{id}/issues/{iid}"
	RouteUpdateIssue  = "PUT /api/v4/projects/{id}/issues/{iid}"
	RouteCreateNote   = "POST /api/v4/projects/{id}/issues/{iid}/notes"
	RouteCreateMR     = "POST /api/v4/projects/{id}/merge_requests"
	RouteGetMR        = "GET /api/v4/projects/{id}/merge_requests/{iid}"
	RouteUpdateMR     = "PUT /api/v4/projects/{id}/merge_requests/{iid}"
	RouteMergeMR      = "PUT /api/v4/projects/{id}/merge_requests/{iid}/merge"
	// RouteGit is every request of git over HTTP.
	RouteGit = "git"
)

// DefaultToken is the token a new API accepts.
const DefaultToken = "glpat-testtoken"

// Request is one request the API received.
type Request struct {
	// Route is the route it matched, one of the Route constants, or "".
	Route  string
	Method string
	// Path is the path as sent, escaped: a project's path keeps its %2F.
	Path string
	// Query is the raw query, without "?".
	Query  string
	Header http.Header
	Body   []byte
	Status int
}

// Issue is an issue of a project.
type Issue struct {
	IID         int64
	Title       string
	Description string
	// State is opened or closed; empty is opened.
	State string
	// WebURL is its page; https://gitlab.example/<path>/-/issues/<iid>
	// when empty.
	WebURL string
	// Notes are the bodies of the notes posted to it, in order.
	Notes []string
}

// Status is a commit status.
type Status struct {
	Name        string
	Status      string
	Description string
}

// MergeRequest is a merge request opened through the API.
type MergeRequest struct {
	IID          int
	Title        string
	Description  string
	SourceBranch string
	TargetBranch string
	// State is opened, closed or merged.
	State  string
	WebURL string
	// MergeCommitSHA is the merge commit of a merged merge request.
	MergeCommitSHA string
	// MergedSHA is the sha the merge was asked at.
	MergedSHA string
	// DetailedMergeStatus is what GitLab says of its mergeability:
	// mergeable unless a test set it.
	DetailedMergeStatus string
}

type project struct {
	path        string
	git         *gitrepo.Repo
	mergeMethod string
	cloneURL    string // http_url_to_repo when a test set one
	issues      []*Issue
	statuses    map[string][]Status // commit -> its statuses, in order
	mrs         []*MergeRequest
}

// scripted is an answer a route gives in place of its own.
type scripted struct {
	status      int
	body        string
	contentType string
}

// Hub is a running fake GitLab.
type Hub struct {
	addr string

	mu       sync.Mutex
	srv      *http.Server
	quit     chan struct{}
	token    string
	projects map[string]*project
	answers  map[string]scripted
	delays   map[string]time.Duration
	requests []Request
	pageSize int
}

// New starts the API on a free loopback port, stopped when the test ends.
func New(t testing.TB) *Hub {
	t.Helper()
	h := &Hub{token: DefaultToken, projects: map[string]*project{}, answers: map[string]scripted{}, delays: map[string]time.Duration{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fakegitlab: %v", err)
	}
	h.addr = ln.Addr().String()
	h.serve(ln)
	t.Cleanup(h.Stop)
	return h
}

// URL is the instance's URL, http://<Addr>.
func (h *Hub) URL() string { return "http://" + h.addr }

// APIURL is the API's base URL, <URL>/api/v4, a workspace's hub_url.
func (h *Hub) APIURL() string { return h.URL() + "/api/v4" }

// Addr is the address the API listens on.
func (h *Hub) Addr() string { return h.addr }

// CloneURL is the project's http_url_to_repo, <URL>/<path>.git, unless a
// test set another.
func (h *Hub) CloneURL(path string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.projects[path]; p != nil && p.cloneURL != "" {
		return p.cloneURL
	}
	return h.URL() + "/" + path + ".git"
}

// Token is the token the API accepts.
func (h *Hub) Token() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}

// SetToken makes token the one token the API and git accept.
func (h *Hub) SetToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
}

// AddProject adds the project path (group/sub/name) with a new git
// repository holding main with one commit, merging with merge commits, and
// returns the git repository.
func (h *Hub) AddProject(t testing.TB, path string) *gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.projects[path] = &project{path: path, git: repo, mergeMethod: "merge", statuses: map[string][]Status{}}
	return repo
}

// SetMergeMethod sets the project's merge_method: merge, rebase_merge or
// ff.
func (h *Hub) SetMergeMethod(path, method string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.project(path).mergeMethod = method
}

// SetCloneURL makes the project answer url as its http_url_to_repo.
func (h *Hub) SetCloneURL(path, url string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.project(path).cloneURL = url
}

// AddIssue gives the project the issue.
func (h *Hub) AddIssue(path string, is Issue) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if is.State == "" {
		is.State = "opened"
	}
	if is.WebURL == "" {
		is.WebURL = fmt.Sprintf("https://gitlab.example/%s/-/issues/%d", path, is.IID)
	}
	p := h.project(path)
	p.issues = append(p.issues, &is)
}

// Issue is the project's issue iid as it stands, its notes included.
func (h *Hub) Issue(path string, iid int64) (Issue, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, is := range h.project(path).issues {
		if is.IID == iid {
			out := *is
			out.Notes = slices.Clone(is.Notes)
			return out, true
		}
	}
	return Issue{}, false
}

// AddStatus adds a commit status to the commit sha.
func (h *Hub) AddStatus(path, sha string, s Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.project(path)
	p.statuses[sha] = append(p.statuses[sha], s)
}

// Statuses are the commit statuses of the commit sha, in order.
func (h *Hub) Statuses(path, sha string) []Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.project(path).statuses[sha])
}

// MergeRequests are the project's merge requests, in order.
func (h *Hub) MergeRequests(path string) []MergeRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []MergeRequest
	for _, mr := range h.project(path).mrs {
		out = append(out, *mr)
	}
	return out
}

// SetMergeStatus sets the detailed_merge_status of the merge request iid.
func (h *Hub) SetMergeStatus(path string, iid int, status string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, mr := range h.project(path).mrs {
		if mr.IID == iid {
			mr.DetailedMergeStatus = status
		}
	}
}

// SetPageSize makes a page of a list hold at most n, whatever per_page
// asks for; 0 keeps per_page.
func (h *Hub) SetPageSize(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pageSize = n
}

// SetError makes every later request of route answer status with GitLab's
// error body {message}; status 0 clears it.
func (h *Hub) SetError(route string, status int, message string) {
	body, _ := json.Marshal(map[string]string{"message": message})
	h.SetAnswer(route, status, string(body), "application/json")
}

// SetAnswer makes every later request of route answer status with the body
// as given, of the content type; status 0 clears it.
func (h *Hub) SetAnswer(route string, status int, body, contentType string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status == 0 {
		delete(h.answers, route)
		return
	}
	h.answers[route] = scripted{status: status, body: body, contentType: contentType}
}

// SetDelay makes the API hold every later request of route for d before
// answering it; 0 clears it.
func (h *Hub) SetDelay(route string, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delays[route] = d
}

// Requests is every request the API received, in order.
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

// Stop closes the API's listener and every connection.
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

// Start listens again on the address the API had, with what it holds.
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
		panic("fakegitlab: listening again on " + h.addr + ": " + err.Error())
	}
	h.serve(ln)
}

func (h *Hub) serve(ln net.Listener) {
	mux := http.NewServeMux()
	for route, fn := range map[string]http.HandlerFunc{
		RouteProject: h.getProject, RouteBranch: h.getBranch, RouteCommit: h.getCommit,
		RouteStatuses: h.listStatuses, RouteCreateStatus: h.createStatus, RouteIssues: h.listIssues,
		RouteIssue: h.getIssue, RouteUpdateIssue: h.updateIssue, RouteCreateNote: h.createNote,
		RouteCreateMR: h.createMR, RouteGetMR: h.getMR, RouteUpdateMR: h.updateMR, RouteMergeMR: h.mergeMR,
	} {
		mux.HandleFunc(route, h.route(route, fn))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, ".git/") || strings.HasSuffix(r.URL.Path, ".git") {
			h.route(RouteGit, h.git)(w, r)
			return
		}
		h.record(r, "", nil, http.StatusNotFound)
		fail(w, http.StatusNotFound, "404 Not Found")
	})
	srv := &http.Server{Handler: mux}
	h.mu.Lock()
	h.srv, h.quit = srv, make(chan struct{})
	h.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
}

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
// delay, answers its scripted answer, and checks the token: PRIVATE-TOKEN
// on the API, Basic with the token as password on git.
func (h *Hub) route(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		sw := &statusWriter{ResponseWriter: w}
		defer func() { h.record(r, name, body, sw.status) }()

		h.mu.Lock()
		delay, scripted, token, quit := h.delays[name], h.answers[name], h.token, h.quit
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
		if scripted.status != 0 {
			if scripted.contentType != "" {
				sw.Header().Set("Content-Type", scripted.contentType)
			}
			sw.WriteHeader(scripted.status)
			_, _ = io.WriteString(sw, scripted.body)
			return
		}
		if name != RouteGit && r.Header.Get("Private-Token") != token {
			fail(sw, http.StatusUnauthorized, "401 Unauthorized")
			return
		}
		next(sw, r)
	}
}

func (h *Hub) record(r *http.Request, route string, body []byte, status int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, Request{
		Route: route, Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery,
		Header: r.Header.Clone(), Body: body, Status: status,
	})
}

// fail answers GitLab's error body {message}.
func fail(w http.ResponseWriter, status int, message string) {
	answer(w, status, map[string]any{"message": message})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// project returns the project, made without git when the API has none;
// the caller holds h.mu.
func (h *Hub) project(path string) *project {
	p, ok := h.projects[path]
	if !ok {
		p = &project{path: path, mergeMethod: "merge", statuses: map[string][]Status{}}
		h.projects[path] = p
	}
	return p
}

// found answers the project the request's id names, its URL-encoded path;
// 404 "404 Project Not Found" for one the API does not hold.
func (h *Hub) found(w http.ResponseWriter, r *http.Request) (*project, bool) {
	h.mu.Lock()
	p, ok := h.projects[r.PathValue("id")]
	h.mu.Unlock()
	if !ok || p.git == nil {
		fail(w, http.StatusNotFound, "404 Project Not Found")
		return nil, false
	}
	return p, true
}

func (h *Hub) getProject(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	method := p.mergeMethod
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{
		"id": 1, "path_with_namespace": p.path, "default_branch": gitrepo.DefaultBranch,
		"http_url_to_repo": h.CloneURL(p.path), "web_url": "https://gitlab.example/" + p.path,
		"merge_method": method,
	})
}

func (h *Hub) getBranch(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	branch := r.PathValue("branch")
	sha := p.git.Head(branch)
	if sha == "" {
		fail(w, http.StatusNotFound, "404 Branch Not Found")
		return
	}
	answer(w, http.StatusOK, map[string]any{"name": branch, "commit": map[string]any{"id": sha}})
}

// isSHA reports whether ref is a full commit id.
func isSHA(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for _, c := range ref {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func (h *Hub) getCommit(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	ref := r.PathValue("sha")
	sha := p.git.Head(ref)
	if sha == "" && isSHA(ref) {
		sha = ref
	}
	if sha == "" {
		fail(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	answer(w, http.StatusOK, map[string]any{"id": sha, "short_id": sha[:8], "title": "a commit"})
}

// page answers the page of n items the request asks for, from per_page
// (20 by default, at most 100, or the page size a test set) and page, and
// sets X-Next-Page, X-Page and X-Per-Page as GitLab does.
func (h *Hub) page(w http.ResponseWriter, r *http.Request, n int) (start, end int) {
	q := r.URL.Query()
	perPage, page := 20, 1
	if v, err := strconv.Atoi(q.Get("per_page")); err == nil && v >= 1 {
		perPage = min(v, 100)
	}
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v >= 1 {
		page = v
	}
	h.mu.Lock()
	if h.pageSize > 0 {
		perPage = h.pageSize
	}
	h.mu.Unlock()
	start = min((page-1)*perPage, n)
	end = min(start+perPage, n)
	next := ""
	if end < n {
		next = strconv.Itoa(page + 1)
	}
	w.Header().Set("X-Next-Page", next)
	w.Header().Set("X-Page", strconv.Itoa(page))
	w.Header().Set("X-Per-Page", strconv.Itoa(perPage))
	return start, end
}

func (h *Hub) listStatuses(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	all := slices.Clone(p.statuses[r.PathValue("sha")])
	h.mu.Unlock()
	start, end := h.page(w, r, len(all))
	out := []map[string]any{}
	for i, s := range all[start:end] {
		out = append(out, map[string]any{
			"id": start + i + 1, "sha": r.PathValue("sha"), "name": s.Name, "status": s.Status,
			"description": s.Description,
		})
	}
	answer(w, http.StatusOK, out)
}

// statusStates are the states a commit status is created with.
var statusStates = []string{"pending", "running", "success", "failed", "canceled", "skipped"}

func (h *Hub) createStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		State       string `json:"state"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.State == "" {
		fail(w, http.StatusBadRequest, "400 Bad request - state is missing")
		return
	}
	if !slices.Contains(statusStates, in.State) {
		fail(w, http.StatusBadRequest, "400 Bad request - state does not have a valid value")
		return
	}
	sha := r.PathValue("sha")
	if !isSHA(sha) {
		fail(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	if in.Name == "" {
		in.Name = "default"
	}
	h.mu.Lock()
	p.statuses[sha] = append(p.statuses[sha], Status{Name: in.Name, Status: in.State, Description: in.Description})
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{"sha": sha, "name": in.Name, "status": in.State, "description": in.Description})
}

func issueJSON(is *Issue) map[string]any {
	return map[string]any{
		"id": 1000 + is.IID, "iid": is.IID, "title": is.Title, "description": is.Description,
		"state": is.State, "web_url": is.WebURL,
	}
}

// listIssues answers the issues of the state asked (opened, closed or
// all, all by default), newest first as GitLab orders them, a page at a
// time.
func (h *Hub) listIssues(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	h.mu.Lock()
	var matching []map[string]any
	for i := len(p.issues) - 1; i >= 0; i-- {
		if is := p.issues[i]; state == "" || state == "all" || is.State == state {
			matching = append(matching, issueJSON(is))
		}
	}
	h.mu.Unlock()
	start, end := h.page(w, r, len(matching))
	out := []map[string]any{}
	out = append(out, matching[start:end]...)
	answer(w, http.StatusOK, out)
}

// issue answers the issue the request's iid names, or 404 "404 Not found".
func (h *Hub) issue(w http.ResponseWriter, r *http.Request, p *project) *Issue {
	iid, _ := strconv.ParseInt(r.PathValue("iid"), 10, 64)
	for _, is := range p.issues {
		if is.IID == iid {
			return is
		}
	}
	fail(w, http.StatusNotFound, "404 Not found")
	return nil
}

func (h *Hub) getIssue(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if is := h.issue(w, r, p); is != nil {
		answer(w, http.StatusOK, issueJSON(is))
	}
}

func (h *Hub) updateIssue(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		StateEvent string `json:"state_event"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	h.mu.Lock()
	defer h.mu.Unlock()
	is := h.issue(w, r, p)
	if is == nil {
		return
	}
	switch in.StateEvent {
	case "close":
		is.State = "closed"
	case "reopen":
		is.State = "opened"
	case "":
	default:
		fail(w, http.StatusBadRequest, "400 Bad request - state_event does not have a valid value")
		return
	}
	answer(w, http.StatusOK, issueJSON(is))
}

func (h *Hub) createNote(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Body == "" {
		fail(w, http.StatusBadRequest, "400 Bad request - body is missing")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	is := h.issue(w, r, p)
	if is == nil {
		return
	}
	is.Notes = append(is.Notes, in.Body)
	answer(w, http.StatusCreated, map[string]any{"id": len(is.Notes), "body": in.Body})
}

func (h *Hub) mrJSON(p *project, mr *MergeRequest) map[string]any {
	var merge any
	if mr.MergeCommitSHA != "" {
		merge = mr.MergeCommitSHA
	}
	return map[string]any{
		"id": 2000 + mr.IID, "iid": mr.IID, "title": mr.Title, "description": mr.Description,
		"source_branch": mr.SourceBranch, "target_branch": mr.TargetBranch, "state": mr.State,
		"draft": strings.HasPrefix(mr.Title, "Draft:"), "web_url": mr.WebURL,
		"sha": p.git.Head(mr.SourceBranch), "merge_commit_sha": merge,
		"detailed_merge_status": mr.DetailedMergeStatus,
	}
}

func (h *Hub) createMR(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		Title        string `json:"title"`
		Description  string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.SourceBranch == "" || in.TargetBranch == "" || in.Title == "" {
		fail(w, http.StatusBadRequest, "400 Bad request - source_branch, target_branch and title are required")
		return
	}
	if p.git.Head(in.SourceBranch) == "" {
		fail(w, http.StatusNotFound, "404 Source branch Not Found")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	mr := &MergeRequest{
		IID: len(p.mrs) + 1, Title: in.Title, Description: in.Description, SourceBranch: in.SourceBranch,
		TargetBranch: in.TargetBranch, State: "opened", DetailedMergeStatus: "mergeable",
	}
	mr.WebURL = fmt.Sprintf("https://gitlab.example/%s/-/merge_requests/%d", p.path, mr.IID)
	p.mrs = append(p.mrs, mr)
	answer(w, http.StatusCreated, h.mrJSON(p, mr))
}

// mr answers the merge request the request's iid names, or 404; the
// caller holds h.mu.
func (h *Hub) mr(w http.ResponseWriter, r *http.Request, p *project) *MergeRequest {
	iid, _ := strconv.Atoi(r.PathValue("iid"))
	for _, mr := range p.mrs {
		if mr.IID == iid {
			return mr
		}
	}
	fail(w, http.StatusNotFound, "404 Not found")
	return nil
}

func (h *Hub) getMR(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if mr := h.mr(w, r, p); mr != nil {
		answer(w, http.StatusOK, h.mrJSON(p, mr))
	}
}

func (h *Hub) updateMR(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
		StateEvent  string  `json:"state_event"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	h.mu.Lock()
	defer h.mu.Unlock()
	mr := h.mr(w, r, p)
	if mr == nil {
		return
	}
	if in.Title != nil {
		mr.Title = *in.Title
	}
	if in.Description != nil {
		mr.Description = *in.Description
	}
	switch in.StateEvent {
	case "close":
		if mr.State == "opened" {
			mr.State = "closed"
		}
	case "reopen":
		if mr.State == "closed" {
			mr.State = "opened"
		}
	case "":
	default:
		fail(w, http.StatusBadRequest, "400 Bad request - state_event does not have a valid value")
		return
	}
	answer(w, http.StatusOK, h.mrJSON(p, mr))
}

// mergeMR merges the merge request as GitLab does: 405 while it is not
// open, a draft, or its detailed_merge_status is not mergeable; 409 when
// sha is not its source branch's head; 406 when it does not merge cleanly.
// A project whose merge_method is merge merges with a merge commit, any
// other fast-forwards and answers a null merge_commit_sha.
func (h *Hub) mergeMR(w http.ResponseWriter, r *http.Request) {
	p, ok := h.found(w, r)
	if !ok {
		return
	}
	var in struct {
		SHA                      string `json:"sha"`
		ShouldRemoveSourceBranch *bool  `json:"should_remove_source_branch"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	h.mu.Lock()
	mr := h.mr(w, r, p)
	if mr == nil {
		h.mu.Unlock()
		return
	}
	m, method := *mr, p.mergeMethod
	h.mu.Unlock()
	if m.State != "opened" || strings.HasPrefix(m.Title, "Draft:") || m.DetailedMergeStatus != "mergeable" {
		fail(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	head := p.git.Head(m.SourceBranch)
	if in.SHA != "" && in.SHA != head {
		fail(w, http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	}
	var merged string
	if method == "merge" {
		var err error
		merged, err = p.git.Merge(nil, m.TargetBranch, head, fmt.Sprintf("Merge branch '%s' into '%s'", m.SourceBranch, m.TargetBranch))
		if err != nil {
			fail(w, http.StatusNotAcceptable, "Branch cannot be merged")
			return
		}
	}
	h.mu.Lock()
	mr.State, mr.MergeCommitSHA, mr.MergedSHA, mr.DetailedMergeStatus = "merged", merged, head, "not_open"
	body := h.mrJSON(p, mr)
	h.mu.Unlock()
	answer(w, http.StatusOK, body)
}

// git serves git over HTTP for <URL>/<path>.git, taking the token as the
// password of HTTP Basic, the user oauth2 as GitLab's documentation gives
// it or any other.
func (h *Hub) git(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	i := strings.Index(path, ".git")
	if i < 0 {
		fail(w, http.StatusNotFound, "404 Not Found")
		return
	}
	full := path[:i]
	h.mu.Lock()
	p := h.projects[full]
	token := h.token
	h.mu.Unlock()
	if _, password, _ := r.BasicAuth(); password != token {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitLab"`)
		http.Error(w, "HTTP Basic: Access denied", http.StatusUnauthorized)
		return
	}
	if p == nil || p.git == nil {
		http.Error(w, "The project you were looking for could not be found.", http.StatusNotFound)
		return
	}
	p.git.Handler("/"+full+".git", nil).ServeHTTP(w, r)
}
