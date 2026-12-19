package workspaces_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// outpostChecks are the checks a landing policy must require.
var outpostChecks = []string{"outpost-gate", "outpost-review", "outpost-release"}

// fixture is a test server on the local test engine, with a Parley hub, a
// GitHub API and plain Git hosts beside it. Every repository the body
// builders make holds main with one commit adding README.md. Each subtest
// registers its own workspace names, repositories and image, so subtests
// may run in parallel on one fixture; one that scripts an error answer
// makes a hub of its own, since an error holds for every repository of a
// hub.
type fixture struct {
	s      *servertest.Server
	engine *enginetest.Local
	parley *fakeparley.Hub
	github *fakegithub.Hub

	adminID, adminKey   string
	memberID, memberKey string
}

// newFixture starts the server and the hubs and signs in the team's first
// Admin and a member.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{s: servertest.New(t), parley: fakeparley.New(t), github: fakegithub.New(t)}
	f.engine = f.s.LocalEngine()
	if f.engine == nil {
		t.Fatal("the test server runs on no local engine")
	}
	f.adminID, f.adminKey = f.s.AdminKey(t)
	f.memberID, f.memberKey = f.s.MakeMember(t, "mia")
	return f
}

// imageOf is the image a registration of the workspace name runs, one per
// name, so that the engine's runs of a subtest can be told apart.
func imageOf(name string) string { return "registry.test/outpost/" + name + ":1" }

// baseBody is a registration body for the workspace name on hub, with
// the health command test -f README.md.
func baseBody(name, hubKind, repo string) map[string]any {
	return map[string]any{
		"name":           name,
		"hub":            hubKind,
		"repo":           repo,
		"default_branch": "main",
		"health_command": "test -f README.md",
		"image":          imageOf(name),
	}
}

// parleyBody adds the workspace name to the Parley hub p, with a policy
// whose default requires Outpost's checks, and returns a registration body
// for it.
func parleyBody(t *testing.T, p *fakeparley.Hub, name string) map[string]any {
	t.Helper()
	p.AddWorkspace(t, name)
	p.SetPolicy(name, fakeparley.Policy{Revision: 1, Default: fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true}})
	b := baseBody(name, "parley", name)
	b["hub_url"] = p.URL()
	b["credential"] = p.Token()
	return b
}

// githubBody adds the repository acme/<name> to the GitHub API g, whose
// main's protection requires Outpost's checks, and returns a registration
// body for it and the repository.
func githubBody(t *testing.T, g *fakegithub.Hub, name string) (map[string]any, *gitrepo.Repo) {
	t.Helper()
	full := "acme/" + name
	repo := g.AddRepo(t, full)
	g.SetProtection(full, "main", &fakegithub.Protection{Contexts: outpostChecks})
	b := baseBody(name, "github", full)
	b["hub_url"] = g.URL()
	b["credential"] = g.Token()
	return b, repo
}

// gitBody serves a new repository over HTTP, with the options, and returns
// a registration body for it without a credential, and the repository.
func gitBody(t *testing.T, name string, opts ...gitrepo.Option) (map[string]any, *gitrepo.Repo, *gitrepo.Server) {
	t.Helper()
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo, opts...)
	return baseBody(name, "git", srv.RepoURL()), repo, srv
}

// register sends the registration body with the Admin's key.
func (f *fixture) register(t *testing.T, body any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, "/api/v1/workspaces", f.adminKey, body)
}

// mustRegister registers the body and returns the workspace's view as a
// map of its fields, failing the test on anything but 201.
func (f *fixture) mustRegister(t *testing.T, body any) map[string]any {
	t.Helper()
	r := f.register(t, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("registering: status %d: %s", r.Status, r.Body)
	}
	var v map[string]any
	r.JSON(t, &v)
	return v
}

// runs is every run of the engine with the image, in order.
func (f *fixture) runs(image string) []enginetest.Run {
	var out []enginetest.Run
	for _, r := range f.engine.Runs() {
		if r.Image == image {
			out = append(out, r)
		}
	}
	return out
}

// rows counts the stored workspaces named name.
func (f *fixture) rows(t *testing.T, name string) int {
	t.Helper()
	var n int
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_workspaces WHERE name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("counting workspaces: %v", err)
	}
	return n
}

// storedCredential is the credential column of the workspace name.
func (f *fixture) storedCredential(t *testing.T, name string) []byte {
	t.Helper()
	var sealed []byte
	err := f.s.DB().SqlDB.QueryRow(`SELECT credential FROM outpost_workspaces WHERE name = ?`, name).Scan(&sealed)
	if err != nil && err != sql.ErrNoRows {
		t.Fatalf("reading the stored credential: %v", err)
	}
	return sealed
}

// auditEntry is an entry of the audit log as GET /team/audit answers it.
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
}

// auditOf is every audit entry whose subject is the workspace id.
func (f *fixture) auditOf(t *testing.T, id string) []auditEntry {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, "/api/v1/team/audit", f.adminKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading the audit log: status %d: %s", r.Status, r.Body)
	}
	var log struct {
		Entries []auditEntry `json:"entries"`
	}
	r.JSON(t, &log)
	var out []auditEntry
	for _, e := range log.Entries {
		if e.Subject.ID == id {
			out = append(out, e)
		}
	}
	return out
}

// wantError fails the test unless r is status with the message.
func wantError(t *testing.T, r *servertest.Response, status int, message string) {
	t.Helper()
	if r.Status != status || r.ErrorMessage() != message {
		t.Fatalf("got %d %q, want %d %q (body %s)", r.Status, r.ErrorMessage(), status, message, r.Body)
	}
}

// strs reads a JSON array of strings from a decoded view.
func strs(t *testing.T, v any) []string {
	t.Helper()
	raw, _ := json.Marshal(v)
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		t.Fatalf("%s is not an array of strings", raw)
	}
	return out
}

// requestsFor is every request of the Parley hub p for the workspace slug.
func requestsFor(p *fakeparley.Hub, slug string) []fakeparley.Request {
	var out []fakeparley.Request
	for _, r := range p.Requests() {
		if strings.Contains(r.Path, "/"+slug+"/") || strings.HasSuffix(r.Path, "/"+slug) || strings.Contains(r.Path, "/"+slug+".git") {
			out = append(out, r)
		}
	}
	return out
}

// githubRequestsFor is every request of the GitHub API g for acme/<name>.
func githubRequestsFor(g *fakegithub.Hub, name string) []fakegithub.Request {
	var out []fakegithub.Request
	for _, r := range g.Requests() {
		if strings.Contains(r.Path, "/acme/"+name+"/") || strings.HasSuffix(r.Path, "/acme/"+name) || strings.Contains(r.Path, "/acme/"+name+".git") {
			out = append(out, r)
		}
	}
	return out
}

// routesOf names the routes of the requests, in order.
func routesOf(reqs []fakeparley.Request) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, r.Route)
	}
	return out
}

// hasRoute reports whether one of the requests matched route.
func hasRoute(reqs []fakeparley.Request, route string) bool {
	return slices.Contains(routesOf(reqs), route)
}
