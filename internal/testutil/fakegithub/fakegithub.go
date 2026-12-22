// Package fakegithub is a stand-in GitHub REST API for tests. It serves the
// routes Outpost calls, in GitHub's documented shapes: a repository, a
// branch, a branch's required status checks, the issues in pages joined by
// Link headers, GitHub's error bodies, and each repository over git's smart
// HTTP protocol. It records every request, can answer a route with an error
// or after a delay, and can be stopped and started again on the same
// address.
package fakegithub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// The routes of the API, as SetError, SetDelay and RequestsTo name them.
const (
	RouteRepo           = "GET /repos/{owner}/{repo}"
	RouteBranch         = "GET /repos/{owner}/{repo}/branches/{branch}"
	RouteRequiredChecks = "GET /repos/{owner}/{repo}/branches/{branch}/protection/required_status_checks"
	RouteIssues         = "GET /repos/{owner}/{repo}/issues"
	RouteCommit         = "GET /repos/{owner}/{repo}/commits/{ref...}"
	RouteCheckRuns      = "GET /repos/{owner}/{repo}/commits/{sha}/check-runs"
	RouteCreatePull     = "POST /repos/{owner}/{repo}/pulls"
	RouteIssue          = "GET /repos/{owner}/{repo}/issues/{number}"
	// RouteGraphQL is GraphQL at the API's root, as on github.com;
	// RouteEnterpriseGraphQL at /api/graphql, as on GitHub Enterprise,
	// whose REST API is under /api/v3.
	RouteGraphQL           = "POST /graphql"
	RouteEnterpriseGraphQL = "POST /api/graphql"
	// RouteCreateStatus creates a commit status.
	RouteCreateStatus = "POST /repos/{owner}/{repo}/statuses/{sha}"
	// RouteGit is every request of git over HTTP, /<owner>/<repo>.git/...
	RouteGit = "git"
	// RouteMergePull merges a pull request.
	RouteMergePull = "PUT /repos/{owner}/{repo}/pulls/{number}/merge"
	// RouteGetPull reads a pull request.
	RouteGetPull = "GET /repos/{owner}/{repo}/pulls/{number}"
	// RouteUpdatePull updates a pull request; {state: closed} closes it.
	RouteUpdatePull = "PATCH /repos/{owner}/{repo}/pulls/{number}"
	// RouteCommentIssue comments on an issue: {body}.
	RouteCommentIssue = "POST /repos/{owner}/{repo}/issues/{number}/comments"
	// RouteUpdateIssue updates an issue; {state: closed} closes it.
	RouteUpdateIssue = "PATCH /repos/{owner}/{repo}/issues/{number}"
)

// DefaultToken is the credential a new API accepts.
const DefaultToken = "ghp_testtoken"

// DocumentationURL is the documentation_url of every error body.
const DocumentationURL = "https://docs.github.com/rest"

// Request is one request the API received.
type Request struct {
	// Route is the route it matched, one of the Route constants, or "".
	Route  string
	Method string
	Path   string
	// Query is the raw query, without "?".
	Query  string
	Header http.Header
	Body   []byte
	Status int
}

// Check is one entry of required_status_checks.checks; a nil AppID is
// answered as null.
type Check struct {
	Context string `json:"context"`
	AppID   *int64 `json:"app_id"`
}

// Protection is a branch's required status checks.
type Protection struct {
	Strict   bool
	Contexts []string
	Checks   []Check
}

// Issue is an issue, or a pull request, of a repository.
type Issue struct {
	Number int64
	Title  string
	Body   string
	// State is open or closed; empty is open.
	State string
	// PullRequest makes the item a pull request: it carries a pull_request
	// key, as GitHub's issues list answers one.
	PullRequest bool
	// HTMLURL is its web page; https://github.example/<repo>/issues/<n>
	// when empty.
	HTMLURL string
}

type repository struct {
	full       string
	git        *gitrepo.Repo
	protection map[string]json.RawMessage // branch → required_status_checks body
	issues     []Issue
	checkRuns  map[string][]CheckRun // commit → its check runs
	pulls      []Pull
	statuses   map[string][]Status // commit → its statuses, in order
}

// Status is a commit status created through the API.
type Status struct {
	State       string // error, failure, pending or success
	Context     string
	Description string
	TargetURL   string
}

// MaxStatusDescription is the longest description of a commit status
// GitHub takes, in characters.
const MaxStatusDescription = 140

// Pull is a pull request opened through the API.
type Pull struct {
	Number int
	Title  string
	Head   string
	Base   string
	Body   string
	Draft  bool
	NodeID string
	URL    string
	// Merged is whether the pull request was merged, into Base.
	Merged bool
	// Closed is whether the pull request was closed without a merge.
	Closed bool
	// MergeSHA is the merge commit of a merged pull request.
	MergeSHA string
}

// CheckRun is a check run of a commit; Conclusion is "" while it has none.
type CheckRun struct {
	Name       string
	Status     string // queued, in_progress or completed
	Conclusion string
}

// CheckRunPage is how many check runs a page holds: the API pages them by
// 30 whatever per_page asks, with a Link header's rel="next".
const CheckRunPage = 30

// Hub is a running fake GitHub API.
type Hub struct {
	addr string

	mu       sync.Mutex
	srv      *http.Server
	quit     chan struct{}
	token    string
	repos    map[string]*repository // by owner/name
	errors   map[string]scripted
	delays   map[string]time.Duration
	requests []Request
	pageSize int
	// graphQLError is the message every GraphQL request answers in an
	// errors array, with status 200, as GitHub does; "" for none.
	graphQLError string
}

type scripted struct {
	status  int
	message string
}

// New starts the API on a free loopback port, stopped when the test ends.
func New(t testing.TB) *Hub {
	t.Helper()
	h := &Hub{
		token:  DefaultToken,
		repos:  map[string]*repository{},
		errors: map[string]scripted{},
		delays: map[string]time.Duration{},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fakegithub: %v", err)
	}
	h.addr = ln.Addr().String()
	h.serve(ln)
	t.Cleanup(h.Stop)
	return h
}

// URL is the API's base URL, http://<Addr>, a workspace's hub_url.
func (h *Hub) URL() string { return "http://" + h.addr }

// Addr is the address the API listens on.
func (h *Hub) Addr() string { return h.addr }

// Token is the credential the API accepts.
func (h *Hub) Token() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}

// SetToken makes token the one credential the API accepts.
func (h *Hub) SetToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
}

// AddRepo adds the repository owner/name with a new git repository holding
// main with one commit, unprotected, and returns the git repository.
func (h *Hub) AddRepo(t testing.TB, fullName string) *gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.repos[fullName] = &repository{full: fullName, git: repo, protection: map[string]json.RawMessage{}}
	return repo
}

// CloneURL is the repository's clone_url, <URL>/<owner>/<name>.git.
func (h *Hub) CloneURL(fullName string) string { return h.URL() + "/" + fullName + ".git" }

// SetProtection sets the required status checks of the branch; nil leaves
// the branch unprotected, answered 404.
func (h *Hub) SetProtection(fullName, branch string, p *Protection) {
	if p == nil {
		h.SetProtectionJSON(fullName, branch, "")
		return
	}
	contexts := p.Contexts
	if contexts == nil {
		contexts = []string{}
	}
	checks := p.Checks
	if checks == nil {
		checks = []Check{}
	}
	base := h.URL() + "/repos/" + fullName + "/branches/" + branch + "/protection/required_status_checks"
	raw, _ := json.Marshal(map[string]any{
		"url": base, "strict": p.Strict, "contexts": contexts,
		"contexts_url": base + "/contexts", "checks": checks,
	})
	h.SetProtectionJSON(fullName, branch, string(raw))
}

// SetProtectionJSON makes the branch's required_status_checks answer the
// body as given; "" leaves the branch unprotected.
func (h *Hub) SetProtectionJSON(fullName, branch, body string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.repo(fullName)
	if body == "" {
		delete(r.protection, branch)
		return
	}
	r.protection[branch] = json.RawMessage(body)
}

// AddIssue gives the repository the issue, after those it has.
func (h *Hub) AddIssue(fullName string, is Issue) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if is.State == "" {
		is.State = "open"
	}
	if is.HTMLURL == "" {
		kind := "issues"
		if is.PullRequest {
			kind = "pull"
		}
		is.HTMLURL = fmt.Sprintf("https://github.example/%s/%s/%d", fullName, kind, is.Number)
	}
	r := h.repo(fullName)
	r.issues = append(r.issues, is)
}

// SetPageSize makes a page of issues hold at most n, whatever per_page
// the request asks for; 0 keeps per_page.
func (h *Hub) SetPageSize(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pageSize = n
}

// SetError makes every later request of route answer status with GitHub's
// error body {message, documentation_url}; status 0 clears it.
func (h *Hub) SetError(route string, status int, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status == 0 {
		delete(h.errors, route)
		return
	}
	h.errors[route] = scripted{status: status, message: message}
}

// FailIssueClose makes every later issue update (the close) answer 500,
// or they work again; comments are not affected.
func (h *Hub) FailIssueClose(fail bool) {
	status := 0
	if fail {
		status = http.StatusInternalServerError
	}
	h.SetError(RouteUpdateIssue, status, "issue updates are failing")
}

// FailPulls makes every later pull request's creation answer status,
// or 0 to open them again.
func (h *Hub) FailPulls(status int) {
	h.SetError(RouteCreatePull, status, "pull requests are failing")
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
		panic("fakegithub: listening again on " + h.addr + ": " + err.Error())
	}
	h.serve(ln)
}

func (h *Hub) serve(ln net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc(RouteRepo, h.route(RouteRepo, h.getRepo))
	mux.HandleFunc(RouteBranch, h.route(RouteBranch, h.getBranch))
	mux.HandleFunc(RouteRequiredChecks, h.route(RouteRequiredChecks, h.getRequiredChecks))
	mux.HandleFunc(RouteIssues, h.route(RouteIssues, h.listIssues))
	mux.HandleFunc(RouteCommit, h.route(RouteCommit, h.getCommit))
	mux.HandleFunc(RouteCheckRuns, h.route(RouteCheckRuns, h.listCheckRuns))
	mux.HandleFunc(RouteCreatePull, h.route(RouteCreatePull, h.createPull))
	mux.HandleFunc(RouteMergePull, h.route(RouteMergePull, h.mergePull))
	mux.HandleFunc(RouteGetPull, h.route(RouteGetPull, h.getPull))
	mux.HandleFunc(RouteUpdatePull, h.route(RouteUpdatePull, h.updatePull))
	mux.HandleFunc(RouteCommentIssue, h.route(RouteCommentIssue, h.commentIssue))
	mux.HandleFunc(RouteUpdateIssue, h.route(RouteUpdateIssue, h.updateIssue))
	mux.HandleFunc(RouteIssue, h.route(RouteIssue, h.getIssue))
	mux.HandleFunc(RouteGraphQL, h.route(RouteGraphQL, h.graphQL))
	mux.HandleFunc(RouteCreateStatus, h.route(RouteCreateStatus, h.createStatus))
	mux.HandleFunc(RouteEnterpriseGraphQL, h.route(RouteEnterpriseGraphQL, h.graphQL))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, ".git/") || strings.HasSuffix(r.URL.Path, ".git") {
			h.route(RouteGit, h.git)(w, r)
			return
		}
		h.record(r, "", nil, http.StatusNotFound)
		fail(w, http.StatusNotFound, "Not Found")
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
// delay, answers its scripted error, and checks the API's credential.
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
			fail(sw, failure.status, failure.message)
			return
		}
		if name != RouteGit {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+token && auth != "token "+token {
				fail(sw, http.StatusUnauthorized, "Bad credentials")
				return
			}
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

// fail answers GitHub's error body.
func fail(w http.ResponseWriter, status int, message string) {
	answer(w, status, map[string]any{"message": message, "documentation_url": DocumentationURL, "status": strconv.Itoa(status)})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// repo returns the repository, made without git when the API has none; the
// caller holds h.mu.
func (h *Hub) repo(fullName string) *repository {
	r, ok := h.repos[fullName]
	if !ok {
		r = &repository{full: fullName, protection: map[string]json.RawMessage{}, checkRuns: map[string][]CheckRun{}}
		h.repos[fullName] = r
	}
	return r
}

func (h *Hub) found(w http.ResponseWriter, r *http.Request) (*repository, bool) {
	full := r.PathValue("owner") + "/" + r.PathValue("repo")
	h.mu.Lock()
	repo, ok := h.repos[full]
	h.mu.Unlock()
	if !ok || repo.git == nil {
		fail(w, http.StatusNotFound, "Not Found")
		return nil, false
	}
	return repo, true
}

func (h *Hub) getRepo(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	owner, name, _ := strings.Cut(repo.full, "/")
	answer(w, http.StatusOK, map[string]any{
		"id": 1, "name": name, "full_name": repo.full, "private": true,
		"owner":          map[string]any{"login": owner},
		"html_url":       "https://github.example/" + repo.full,
		"clone_url":      h.CloneURL(repo.full),
		"default_branch": gitrepo.DefaultBranch,
		"permissions":    map[string]any{"admin": true, "push": true, "pull": true},
	})
}

func (h *Hub) getBranch(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	branch := r.PathValue("branch")
	sha := repo.git.Head(branch)
	if sha == "" {
		fail(w, http.StatusNotFound, "Branch not found")
		return
	}
	h.mu.Lock()
	_, protected := repo.protection[branch]
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{
		"name":      branch,
		"commit":    map[string]any{"sha": sha, "url": h.URL() + "/repos/" + repo.full + "/commits/" + sha},
		"protected": protected,
	})
}

func (h *Hub) getRequiredChecks(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	body, protected := repo.protection[r.PathValue("branch")]
	h.mu.Unlock()
	if !protected {
		fail(w, http.StatusNotFound, "Branch not protected")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body)
}

func (h *Hub) listIssues(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	perPage, page := 30, 1
	if v := q.Get("per_page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			perPage = min(n, 100)
		}
	}
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			page = n
		}
	}
	h.mu.Lock()
	if h.pageSize > 0 {
		perPage = h.pageSize
	}
	var matching []Issue
	for _, is := range repo.issues {
		if state == "all" || is.State == state {
			matching = append(matching, is)
		}
	}
	h.mu.Unlock()
	start := min((page-1)*perPage, len(matching))
	end := min(start+perPage, len(matching))
	items := []map[string]any{}
	for _, is := range matching[start:end] {
		item := map[string]any{
			"id": 1000 + is.Number, "number": is.Number, "title": is.Title, "state": is.State,
			"html_url": is.HTMLURL,
			"url":      fmt.Sprintf("%s/repos/%s/issues/%d", h.URL(), repo.full, is.Number),
			"user":     map[string]any{"login": "someone"},
			"labels":   []any{},
		}
		if is.PullRequest {
			item["pull_request"] = map[string]any{
				"url":      fmt.Sprintf("%s/repos/%s/pulls/%d", h.URL(), repo.full, is.Number),
				"html_url": is.HTMLURL,
			}
		}
		items = append(items, item)
	}
	if end < len(matching) {
		next := *r.URL
		next.Scheme, next.Host = "http", h.addr
		nq := next.Query()
		nq.Set("page", strconv.Itoa(page+1))
		next.RawQuery = nq.Encode()
		last := next
		lq := last.Query()
		lq.Set("page", strconv.Itoa((len(matching)+perPage-1)/perPage))
		last.RawQuery = lq.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <%s>; rel="last"`, (&next).String(), (&last).String()))
	}
	answer(w, http.StatusOK, items)
}

// SetCheckRuns sets the check runs of the commit sha of the repository
// fullName; nil leaves it with none.
func (h *Hub) SetCheckRuns(fullName, sha string, runs []CheckRun) {
	h.mu.Lock()
	defer h.mu.Unlock()
	repo := h.repo(fullName)
	if repo.checkRuns == nil {
		repo.checkRuns = map[string][]CheckRun{}
	}
	repo.checkRuns[sha] = append([]CheckRun(nil), runs...)
}

// fullSHA matches a commit id as the API takes it in place of a ref.
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// getCommit answers the commit a branch name or a full commit id names, as
// {sha}; anything else is 422 "No commit found for SHA: <ref>", as GitHub
// answers it.
func (h *Hub) getCommit(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	sha := repo.git.Head(ref)
	if sha == "" && fullSHA.MatchString(ref) {
		sha = ref
	}
	if sha == "" {
		fail(w, http.StatusUnprocessableEntity, "No commit found for SHA: "+ref)
		return
	}
	answer(w, http.StatusOK, map[string]any{
		"sha": sha, "url": h.URL() + "/repos/" + repo.full + "/commits/" + sha,
		"commit": map[string]any{"message": "a commit"},
	})
}

// listCheckRuns answers a page of the commit's check runs,
// {total_count, check_runs: [{name, status, conclusion}]}, CheckRunPage to
// a page whatever per_page says, with a Link header's rel="next" while
// more follow.
func (h *Hub) listCheckRuns(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	page := 1
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			page = n
		}
	}
	h.mu.Lock()
	runs := append([]CheckRun(nil), repo.checkRuns[r.PathValue("sha")]...)
	h.mu.Unlock()
	start := min((page-1)*CheckRunPage, len(runs))
	end := min(start+CheckRunPage, len(runs))
	items := []map[string]any{}
	for i, run := range runs[start:end] {
		var conclusion any
		if run.Conclusion != "" {
			conclusion = run.Conclusion
		}
		items = append(items, map[string]any{"id": start + i + 1, "name": run.Name, "status": run.Status, "conclusion": conclusion})
	}
	if end < len(runs) {
		next := *r.URL
		next.Scheme, next.Host = "http", h.addr
		q := next.Query()
		q.Set("page", strconv.Itoa(page+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, (&next).String()))
	}
	answer(w, http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": items})
}

// git serves /<owner>/<repo>.git/... with HTTP Basic: the password is the
// token, the user name x-access-token or anything else.
func (h *Hub) git(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	i := strings.Index(path, ".git")
	if i < 0 {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	full := path[:i]
	h.mu.Lock()
	repo := h.repos[full]
	token := h.token
	h.mu.Unlock()
	if _, password, _ := r.BasicAuth(); password != token {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Invalid username or token.", http.StatusUnauthorized)
		return
	}
	if repo == nil || repo.git == nil {
		http.Error(w, "Repository not found.", http.StatusNotFound)
		return
	}
	repo.git.Handler("/"+full+".git", nil).ServeHTTP(w, r)
}

// createStatus creates a status of the commit: its body holds state
// (error, failure, pending or success), and optionally target_url,
// description (at most MaxStatusDescription characters) and context. Any
// other field, another state or a longer description is 422 Validation
// Failed, as GitHub answers.
func (h *Hub) createStatus(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	var st Status
	for k, v := range body {
		s, isString := v.(string)
		switch {
		case !isString:
			fail(w, http.StatusUnprocessableEntity, "Validation Failed")
			return
		case k == "state":
			st.State = s
		case k == "context":
			st.Context = s
		case k == "description":
			st.Description = s
		case k == "target_url":
			st.TargetURL = s
		default:
			fail(w, http.StatusUnprocessableEntity, "Validation Failed")
			return
		}
	}
	if !slices.Contains([]string{"error", "failure", "pending", "success"}, st.State) ||
		utf8.RuneCountInString(st.Description) > MaxStatusDescription {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	if st.Context == "" {
		st.Context = "default"
	}
	sha := r.PathValue("sha")
	h.mu.Lock()
	if repo.statuses == nil {
		repo.statuses = map[string][]Status{}
	}
	repo.statuses[sha] = append(repo.statuses[sha], st)
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{"state": st.State, "context": st.Context, "description": st.Description,
		"target_url": st.TargetURL})
}

// Statuses are the statuses created on the commit sha of the repository,
// in order.
func (h *Hub) Statuses(fullName, sha string) []Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	if repo := h.repos[fullName]; repo != nil {
		return slices.Clone(repo.statuses[sha])
	}
	return nil
}

// SetGraphQLError makes every later GraphQL request answer 200 with an
// errors array holding message; "" clears it.
func (h *Hub) SetGraphQLError(message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.graphQLError = message
}

// markReadyMutation is the one GraphQL document the API takes: the
// mutation that marks a draft pull request, by node id, ready for review.
const markReadyMutation = "mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft}}}"

// graphQL takes markReadyMutation with the variable id, a pull request's
// node id, and marks that pull request ready. GitHub answers a request it
// cannot do with status 200 and an errors array, as it does here for
// another document, an unknown node id or a scripted error.
func (h *Hub) graphQL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	errorsOf := func(message string) map[string]any {
		return map[string]any{"data": nil, "errors": []any{map[string]any{"message": message}}}
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	if body.Query != markReadyMutation {
		answer(w, http.StatusOK, errorsOf("the fake takes only markPullRequestReadyForReview"))
		return
	}
	id, _ := body.Variables["id"].(string)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.graphQLError != "" {
		answer(w, http.StatusOK, errorsOf(h.graphQLError))
		return
	}
	for _, repo := range h.repos {
		for i := range repo.pulls {
			if repo.pulls[i].NodeID == id {
				repo.pulls[i].Draft = false
				answer(w, http.StatusOK, map[string]any{"data": map[string]any{
					"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]any{"isDraft": false}}}})
				return
			}
		}
	}
	answer(w, http.StatusOK, errorsOf("Could not resolve to a node with the global id of '"+id+"'"))
}

// Pulls are the pull requests opened on the repository, in order.
func (h *Hub) Pulls(fullName string) []Pull {
	h.mu.Lock()
	defer h.mu.Unlock()
	if repo := h.repos[fullName]; repo != nil {
		return slices.Clone(repo.pulls)
	}
	return nil
}

// createPull opens a pull request from a branch of the repository: head
// must name a branch, and base the default branch or another; its number
// follows the repository's issues and pull requests.
func (h *Hub) createPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Title == "" || body.Head == "" || body.Base == "" {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	branches := repo.git.Branches()
	if !slices.Contains(branches, body.Head) || !slices.Contains(branches, body.Base) {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	h.mu.Lock()
	number := len(repo.issues) + len(repo.pulls) + 1
	for _, is := range repo.issues {
		number = max(number, int(is.Number)+1)
	}
	for _, p := range repo.pulls {
		number = max(number, p.Number+1)
	}
	pull := Pull{Number: number, Title: body.Title, Head: body.Head, Base: body.Base, Body: body.Body, Draft: body.Draft,
		NodeID: fmt.Sprintf("PR_kw%d", number), URL: fmt.Sprintf("https://github.example/%s/pull/%d", repo.full, number)}
	repo.pulls = append(repo.pulls, pull)
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{
		"number": pull.Number, "node_id": pull.NodeID, "html_url": pull.URL, "state": "open", "draft": pull.Draft,
		"title": pull.Title, "body": pull.Body, "head": map[string]any{"ref": pull.Head}, "base": map[string]any{"ref": pull.Base},
	})
}

// getIssue answers the issue or pull request of the number, 404 for none.
func (h *Hub) getIssue(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	h.mu.Lock()
	var found *Issue
	for i := range repo.issues {
		if repo.issues[i].Number == number {
			is := repo.issues[i]
			found = &is
		}
	}
	h.mu.Unlock()
	if found == nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	var body any
	if found.Body != "" {
		body = found.Body
	}
	item := map[string]any{
		"id": 1000 + found.Number, "number": found.Number, "title": found.Title, "body": body, "state": found.State,
		"html_url": found.HTMLURL, "url": fmt.Sprintf("%s/repos/%s/issues/%d", h.URL(), repo.full, found.Number),
		"user": map[string]any{"login": "someone"}, "labels": []any{},
	}
	if found.PullRequest {
		item["pull_request"] = map[string]any{"url": fmt.Sprintf("%s/repos/%s/pulls/%d", h.URL(), repo.full, found.Number)}
	}
	answer(w, http.StatusOK, item)
}

// AddPull gives the repository fullName the pull request p, replacing one
// of its number; its URL and node id are made when empty.
func (h *Hub) AddPull(fullName string, p Pull) {
	h.mu.Lock()
	defer h.mu.Unlock()
	repo := h.repos[fullName]
	if repo == nil {
		return
	}
	if p.NodeID == "" {
		p.NodeID = fmt.Sprintf("PR_kw%d", p.Number)
	}
	if p.URL == "" {
		p.URL = fmt.Sprintf("https://github.example/%s/pull/%d", repo.full, p.Number)
	}
	for i := range repo.pulls {
		if repo.pulls[i].Number == p.Number {
			repo.pulls[i] = p
			return
		}
	}
	repo.pulls = append(repo.pulls, p)
}

// mergePull merges the pull request {sha, merge_method, commit_title,
// commit_message} into its base with a merge commit: 422 for another
// field or a merge_method other than merge, 404 for no such open pull
// request, 405 for one already merged or that does not merge cleanly,
// 409 when sha is not its head's head; it answers {sha, merged, message}.
// getPull answers a pull request, {number, state, merged,
// merge_commit_sha}; 404 for none.
func (h *Hub) getPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	var out map[string]any
	for _, p := range repo.pulls {
		if p.Number == number {
			state := "open"
			var sha any
			if p.Merged {
				state, sha = "closed", p.MergeSHA
			}
			out = map[string]any{"number": p.Number, "state": state, "merged": p.Merged, "merge_commit_sha": sha}
		}
	}
	h.mu.Unlock()
	if out == nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	answer(w, http.StatusOK, out)
}

// issueOf answers the issue of the path's number in the path's repository,
// with the lock held; nil, the lock released and a 404 written, for none.
func (h *Hub) issueOf(w http.ResponseWriter, r *http.Request) *Issue {
	repo, ok := h.found(w, r)
	if !ok {
		return nil
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.mu.Lock()
	for i := range repo.issues {
		if err == nil && repo.issues[i].Number == number {
			return &repo.issues[i]
		}
	}
	h.mu.Unlock()
	fail(w, http.StatusNotFound, "Not Found")
	return nil
}

// commentIssue takes {body}, a non-empty comment on an issue.
func (h *Hub) commentIssue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Body == "" {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	is := h.issueOf(w, r)
	if is == nil {
		return
	}
	n := is.Number
	h.mu.Unlock()
	answer(w, http.StatusCreated, map[string]any{"id": 5000 + n, "body": body.Body})
}

// updateIssue takes {state: closed}, which closes the issue.
func (h *Hub) updateIssue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.State != "closed" {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	is := h.issueOf(w, r)
	if is == nil {
		return
	}
	is.State = "closed"
	n := is.Number
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"number": n, "state": "closed"})
}

// updatePull takes {state: closed}, which closes the pull request.
func (h *Hub) updatePull(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.State != "closed" {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	var pull *Pull
	for i := range repo.pulls {
		if repo.pulls[i].Number == number {
			pull = &repo.pulls[i]
		}
	}
	if pull == nil {
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	pull.Closed = true
	out := map[string]any{"number": pull.Number, "state": "closed"}
	h.mu.Unlock()
	answer(w, http.StatusOK, out)
}

func (h *Hub) mergePull(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.found(w, r)
	if !ok {
		return
	}
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	for k := range fields {
		if !slices.Contains([]string{"sha", "merge_method", "commit_title", "commit_message"}, k) {
			fail(w, http.StatusUnprocessableEntity, "Validation Failed")
			return
		}
	}
	var sha, method string
	_ = json.Unmarshal(fields["sha"], &sha)
	_ = json.Unmarshal(fields["merge_method"], &method)
	if method != "" && method != "merge" {
		fail(w, http.StatusUnprocessableEntity, "Validation Failed")
		return
	}
	number, _ := strconv.Atoi(r.PathValue("number"))
	h.mu.Lock()
	var pull *Pull
	for i := range repo.pulls {
		if repo.pulls[i].Number == number {
			pull = &repo.pulls[i]
		}
	}
	if pull == nil {
		h.mu.Unlock()
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	p := *pull
	h.mu.Unlock()
	if p.Merged {
		fail(w, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	head := repo.git.Head(p.Head)
	if sha != "" && sha != head {
		fail(w, http.StatusConflict, "Head branch was modified. Review and try the merge again.")
		return
	}
	merged, err := repo.git.Merge(nil, p.Base, head, fmt.Sprintf("Merge pull request #%d from %s", number, p.Head))
	if err != nil {
		fail(w, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	h.mu.Lock()
	for i := range repo.pulls {
		if repo.pulls[i].Number == number {
			repo.pulls[i].Merged, repo.pulls[i].MergeSHA = true, merged
		}
	}
	h.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"sha": merged, "merged": true, "message": "Pull Request successfully merged"})
}
