package hub_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

func open(t *testing.T, spec hub.Spec) hub.Hub {
	t.Helper()
	h, err := hub.Open(spec)
	if err != nil {
		t.Fatalf("Open(%+v): %v", spec, err)
	}
	return h
}

func parleyHub(t *testing.T, p *fakeparley.Hub, slug string) hub.Hub {
	t.Helper()
	return open(t, hub.Spec{Kind: hub.KindParley, Repo: slug, HubURL: p.URL(), Credential: []byte(p.Token())})
}

func githubHub(t *testing.T, g *fakegithub.Hub, repo string) hub.Hub {
	t.Helper()
	return open(t, hub.Spec{Kind: hub.KindGitHub, Repo: repo, HubURL: g.URL(), Credential: []byte(g.Token()), DefaultBranch: "main"})
}

// closedPortURL is a URL on a loopback port nothing listens on.
func closedPortURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

func ctx() context.Context { return context.Background() }

func TestOpen_NamesWithoutCallingTheHub(t *testing.T) {
	silent := gitrepo.SilentListener(t, "127.0.0.1:0")
	cases := []struct {
		name string
		spec hub.Spec
		want string
	}{
		{"github without hub_url", hub.Spec{Kind: hub.KindGitHub, Repo: "acme/api", Credential: []byte("t")}, "https://api.github.com"},
		{"github with hub_url", hub.Spec{Kind: hub.KindGitHub, Repo: "acme/api", HubURL: silent.URL(), Credential: []byte("t")}, silent.URL()},
		{"parley", hub.Spec{Kind: hub.KindParley, Repo: "docs", HubURL: silent.URL(), Credential: []byte("t")}, silent.URL()},
		{"git", hub.Spec{Kind: hub.KindGit, Repo: silent.URL() + "/repo.git"}, silent.URL() + "/repo.git"},
		{"gitlab without hub_url", hub.Spec{Kind: hub.KindGitLab, Repo: "grp/app", Credential: []byte("t")}, "https://gitlab.com/api/v4"},
		{"gitlab with hub_url", hub.Spec{Kind: hub.KindGitLab, Repo: "grp/sub/app", HubURL: silent.URL() + "/api/v4", Credential: []byte("t")}, silent.URL() + "/api/v4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := open(t, tc.spec)
			if got := h.Name(); got != tc.want {
				t.Fatalf("Name() = %q, want %q", got, tc.want)
			}
			_ = h.Capabilities()
			_ = h.Guarantee()
			_ = h.CloneEnv()
		})
	}
	for _, tc := range []struct {
		spec hub.Spec
		want string
	}{
		{hub.Spec{Kind: hub.KindGitLab, Repo: "grp/app"}, "https://gitlab.com/grp/app.git"},
		{hub.Spec{Kind: hub.KindGitLab, Repo: "grp/sub/app", HubURL: silent.URL() + "/api/v4"}, silent.URL() + "/grp/sub/app.git"},
		{hub.Spec{Kind: hub.KindGitLab, Repo: "grp/app", HubURL: silent.URL() + "/gitlab/api/v4/"}, silent.URL() + "/gitlab/grp/app.git"},
	} {
		if got := open(t, tc.spec).CloneURL(); got != tc.want {
			t.Errorf("CloneURL() of %+v = %q, want %q", tc.spec, got, tc.want)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := silent.Connections(); n != 0 {
		t.Fatalf("opening the hubs made %d connections", n)
	}

	for _, bad := range []hub.Spec{
		{Kind: "svn", Repo: "acme/api"},
		{Kind: hub.KindGitLab, Repo: "app"},
		{Kind: hub.KindGitLab, Repo: "/grp/app"},
		{Kind: "", Repo: "x"},
		{Kind: hub.KindParley, Repo: "docs"},
		{Kind: hub.KindGitHub, Repo: "acme"},
		{Kind: hub.KindGit},
	} {
		if _, err := hub.Open(bad); err == nil {
			t.Errorf("Open(%+v) succeeded", bad)
		}
	}
}

func TestCapabilitiesAndGuarantee_PerHub(t *testing.T) {
	noForks := hub.Capability{Available: false, Reason: "this hub has no forks; task branches are used"}
	cases := []struct {
		spec      hub.Spec
		caps      map[string]hub.Capability
		guarantee string
	}{
		{
			hub.Spec{Kind: hub.KindParley, Repo: "docs", HubURL: "http://parley.example", Credential: []byte("t")},
			map[string]hub.Capability{"issues": {Available: true}, "ci": {Available: true}, "forks": {Available: true}},
			"nobody can bypass the policy",
		},
		{
			hub.Spec{Kind: hub.KindGitHub, Repo: "acme/api", Credential: []byte("t")},
			map[string]hub.Capability{"issues": {Available: true}, "ci": {Available: true}, "forks": noForks},
			"people with admin rights can bypass it",
		},
		{
			hub.Spec{Kind: hub.KindGit, Repo: "http://git.example/repo.git"},
			map[string]hub.Capability{
				"issues": {Available: false, Reason: "plain Git has no issues"},
				"ci":     {Available: false, Reason: "plain Git reports no CI"},
				"forks":  noForks,
			},
			"anyone with push rights can bypass it",
		},
	}
	for _, tc := range cases {
		t.Run(tc.spec.Kind, func(t *testing.T) {
			h := open(t, tc.spec)
			if got := h.Capabilities(); !reflect.DeepEqual(got, tc.caps) {
				t.Errorf("Capabilities() = %v, want %v", got, tc.caps)
			}
			if got := h.Guarantee(); got != tc.guarantee {
				t.Errorf("Guarantee() = %q, want %q", got, tc.guarantee)
			}
		})
	}
}

func TestCloneEnv_PerHub(t *testing.T) {
	header := func(user, cred string) map[string]string {
		return map[string]string{
			"GIT_CONFIG_COUNT":   "1",
			"GIT_CONFIG_KEY_0":   "http.extraHeader",
			"GIT_CONFIG_VALUE_0": "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+cred)),
		}
	}
	cases := []struct {
		name string
		spec hub.Spec
		want map[string]string
	}{
		{"parley as x", hub.Spec{Kind: hub.KindParley, Repo: "docs", HubURL: "http://p", Credential: []byte("ptok")}, header("x", "ptok")},
		{"github as x-access-token", hub.Spec{Kind: hub.KindGitHub, Repo: "o/r", Credential: []byte("gtok")}, header("x-access-token", "gtok")},
		{"git as git by default", hub.Spec{Kind: hub.KindGit, Repo: "http://g/r.git", Credential: []byte("tok")}, header("git", "tok")},
		{"git as its credential_user", hub.Spec{Kind: hub.KindGit, Repo: "http://g/r.git", Credential: []byte("tok"), CredentialUser: "deploy"}, header("deploy", "tok")},
		{"git without a credential", hub.Spec{Kind: hub.KindGit, Repo: "http://g/r.git"}, map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := open(t, tc.spec).CloneEnv(); !maps.Equal(got, tc.want) {
				t.Fatalf("CloneEnv() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParley_Reachable(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	h := parleyHub(t, p, "docs")
	if err := h.Reachable(ctx()); err != nil {
		t.Fatal(err)
	}
	reqs := p.RequestsTo(fakeparley.RouteWorkspace)
	if len(reqs) != 1 || reqs[0].Path != "/api/v1/workspaces/docs" || reqs[0].Header.Get("Authorization") != "Bearer "+p.Token() {
		t.Fatalf("requests %+v, want GET /api/v1/workspaces/docs with the bearer credential", reqs)
	}
	if got, want := h.CloneURL(), p.URL()+"/git/acme/docs.git"; got != want {
		t.Fatalf("CloneURL() = %q, want %q", got, want)
	}

	cases := []struct {
		name   string
		setup  func()
		h      hub.Hub
		status int
		want   string
	}{
		{"the hub's 401 with its message", func() { p.SetError(fakeparley.RouteWorkspace, 401, "bad token") }, h, 401, "hub answered 401: bad token"},
		{"a credential the hub does not know", func() {}, open(t, hub.Spec{Kind: hub.KindParley, Repo: "docs", HubURL: p.URL(), Credential: []byte("nope")}), 401, "hub answered 401: missing or unknown credential"},
		{"a workspace the hub does not hold", func() {}, parleyHub(t, p, "nope"), 404, "hub answered 404: workspace not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			defer p.SetError(fakeparley.RouteWorkspace, 0, "")
			err := tc.h.Reachable(ctx())
			var se *hub.StatusError
			if !errors.As(err, &se) || se.Status != tc.status || err.Error() != tc.want {
				t.Fatalf("Reachable: %v, want %q", err, tc.want)
			}
			if errors.Is(err, hub.ErrUnreachable) {
				t.Fatal("an answer of the hub counts as unreachable")
			}
		})
	}
}

func TestParley_FollowsOrigin(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	h := parleyHub(t, p, "docs")
	cases := []struct {
		result string // "" leaves main out of the sync's answer
		want   string // "" for no error
	}{
		{"created", ""},
		{"up_to_date", ""},
		{"fast_forward", ""},
		{"ahead", ""},
		{"diverged", "main diverged from origin"},
		{"name_conflict", "main has a name conflict on the hub"},
		{"", "branch main not found"},
	}
	for _, tc := range cases {
		t.Run("main "+tc.result, func(t *testing.T) {
			branches := []fakeparley.SyncBranch{{Name: "dev", Result: "diverged", LocalSHA: "a", OriginSHA: "b"}}
			if tc.result != "" {
				branches = append(branches, fakeparley.SyncBranch{Name: "main", Result: tc.result, LocalSHA: "c", OriginSHA: "c"})
			}
			p.SetSync("docs", branches...)
			err := h.FollowsOrigin(ctx(), "main")
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("FollowsOrigin: %v, want main to follow origin", err)
			case tc.want != "" && (err == nil || err.Error() != tc.want):
				t.Fatalf("FollowsOrigin: %v, want %q", err, tc.want)
			}
		})
	}
	syncs := p.RequestsTo(fakeparley.RouteSync)
	if len(syncs) != len(cases) || syncs[0].Method != http.MethodPost || syncs[0].Path != "/api/v1/workspaces/docs/sync" {
		t.Fatalf("sync requests %+v", syncs)
	}

	p.SetSync("docs")
	if err := h.FollowsOrigin(ctx(), "main"); err != nil {
		t.Fatalf("FollowsOrigin with the hub's own sync answer: %v", err)
	}
	p.SetError(fakeparley.RouteSync, 409, "workspace is busy")
	var se *hub.StatusError
	if err := h.FollowsOrigin(ctx(), "main"); !errors.As(err, &se) || err.Error() != "hub answered 409: workspace is busy" {
		t.Fatalf("FollowsOrigin of a refused sync: %v", err)
	}
}

// adoptablePolicy is a policy at revision 4 whose default and docs rule
// lack Outpost's checks, with members Outpost does not read, which a write
// must keep.
const adoptablePolicy = `{
	"default": {"approvals": 1, "approvers": ["owner", "user:dana"], "checks": ["ci"], "fresh_checks": false,
		"block": false, "agents": ["sec-review"], "fresh_agents": true, "later_member": {"kept": true}},
	"rules": [
		{"name": "docs", "paths": ["docs/**"], "exclude": ["docs/internal/**"], "targets": ["main", "release/*"],
			"require": {"approvals": 2, "approvers": ["member"], "checks": ["lint"], "fresh_checks": false, "block": false,
				"agents": [], "fresh_agents": false}},
		{"name": "vendor", "paths": ["vendor/**"], "exclude": [],
			"require": {"approvals": 0, "approvers": ["owner"], "checks": [], "fresh_checks": false, "block": true,
				"agents": [], "fresh_agents": false}}
	],
	"future_member": [1, 2, 3]
}`

// policyPut decodes the body of a PUT the hub received.
func policyPut(t *testing.T, put fakeparley.PolicyPut) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(put.Body, &doc); err != nil {
		t.Fatalf("PUT body %s: %v", put.Body, err)
	}
	return doc
}

func ruleNamed(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	rules, _ := doc["rules"].([]any)
	for _, r := range rules {
		if m, _ := r.(map[string]any); m["name"] == name {
			return m
		}
	}
	t.Fatalf("no rule %s in %v", name, doc["rules"])
	return nil
}

func TestParley_Policy(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.SetPolicyJSON("docs", 4, adoptablePolicy)
	got, err := parleyHub(t, p, "docs").Policy(ctx())
	if err != nil {
		t.Fatal(err)
	}
	want := hub.Policy{
		Revision: 4,
		Default:  hub.Requirement{Checks: []string{"ci"}},
		Rules: []hub.Rule{
			{Name: "docs", Paths: []string{"docs/**"}, Require: hub.Requirement{Checks: []string{"lint"}}},
			{Name: "vendor", Paths: []string{"vendor/**"}, Require: hub.Requirement{Checks: []string{}, Block: true}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Policy() = %+v, want %+v", got, want)
	}
	if missing := got.Missing(); !slices.Equal(missing, []string{"default", "docs"}) {
		t.Fatalf("Missing() = %v, want [default docs]", missing)
	}
	got.Default.Checks = append(got.Default.Checks, hub.Checks...)
	got.Rules[0].Require.Checks = slices.Clone(hub.Checks)
	if missing := got.Missing(); len(missing) != 0 {
		t.Fatalf("Missing() of a policy requiring the checks = %v", missing)
	}
}

func TestParley_AdoptPolicy(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.SetPolicyJSON("docs", 4, adoptablePolicy)
	before := p.Policy("docs")
	h := parleyHub(t, p, "docs")
	if err := h.AdoptPolicy(ctx()); err != nil {
		t.Fatal(err)
	}
	puts := p.PolicyPuts("docs")
	if len(puts) != 1 || puts[0].IfMatch != "4" {
		t.Fatalf("puts %+v, want one with If-Match 4", puts)
	}
	doc := policyPut(t, puts[0])
	for _, k := range []string{"revision", "updated_at", "updated_by"} {
		if _, ok := doc[k]; ok {
			t.Errorf("the PUT sends %s back", k)
		}
	}
	if !reflect.DeepEqual(doc["future_member"], []any{1.0, 2.0, 3.0}) {
		t.Errorf("the PUT dropped a member it does not know: %v", doc["future_member"])
	}
	def := doc["default"].(map[string]any)
	wantDefault := map[string]any{
		"approvals": 1.0, "approvers": []any{"owner", "user:dana"},
		"checks": []any{"ci", "outpost-gate", "outpost-review", "outpost-release"}, "fresh_checks": true,
		"block": false, "agents": []any{"sec-review"}, "fresh_agents": true, "later_member": map[string]any{"kept": true},
	}
	if !reflect.DeepEqual(def, wantDefault) {
		t.Errorf("default written as %v, want %v", def, wantDefault)
	}
	docs := ruleNamed(t, doc, "docs")
	wantDocs := map[string]any{
		"name": "docs", "paths": []any{"docs/**"}, "exclude": []any{"docs/internal/**"}, "targets": []any{"main", "release/*"},
		"require": map[string]any{
			"approvals": 2.0, "approvers": []any{"member"}, "checks": []any{"lint", "outpost-gate", "outpost-review", "outpost-release"},
			"fresh_checks": true, "block": false, "agents": []any{}, "fresh_agents": false,
		},
	}
	if !reflect.DeepEqual(docs, wantDocs) {
		t.Errorf("rule docs written as %v, want %v", docs, wantDocs)
	}
	if vendor := p.Policy("docs").Rules[1]; !reflect.DeepEqual(vendor, before.Rules[1]) {
		t.Errorf("the blocking rule changed from %+v to %+v", before.Rules[1], vendor)
	}
	after, err := h.Policy(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != 5 || len(after.Missing()) != 0 {
		t.Fatalf("after adopting, revision %d and missing %v, want 5 and none", after.Revision, after.Missing())
	}

	// A policy that requires the checks already is not written again.
	if err := h.AdoptPolicy(ctx()); err != nil {
		t.Fatal(err)
	}
	if n := len(p.PolicyPuts("docs")); n != 1 {
		t.Fatalf("adopting a policy that requires the checks wrote it again (%d puts)", n)
	}
}

func TestParley_AdoptPolicyRefusedForAnotherRevision(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.SetPolicyJSON("docs", 4, adoptablePolicy)
	p.SetError(fakeparley.RoutePutPolicy, http.StatusPreconditionFailed, "the policy was replaced since revision 4")
	err := parleyHub(t, p, "docs").AdoptPolicy(ctx())
	var se *hub.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusPreconditionFailed {
		t.Fatalf("AdoptPolicy refused with 412: %v", err)
	}
}

func TestParley_WriteRuleAndRemoveRule(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.SetPolicyJSON("docs", 7, adoptablePolicy)
	h := parleyHub(t, p, "docs")
	rule := hub.Rule{Name: "outpost-r1", Paths: []string{"secrets/**"}, Require: hub.Requirement{Checks: hub.Checks, FreshChecks: true, Block: true}}
	if err := h.WriteRule(ctx(), rule); err != nil {
		t.Fatal(err)
	}
	puts := p.PolicyPuts("docs")
	if len(puts) != 1 || puts[0].IfMatch != "7" {
		t.Fatalf("puts %+v, want one with If-Match 7", puts)
	}
	doc := policyPut(t, puts[0])
	rules := doc["rules"].([]any)
	first := rules[0].(map[string]any)
	if first["name"] != "outpost-r1" || !reflect.DeepEqual(first["paths"], []any{"secrets/**"}) {
		t.Fatalf("first rule written %v, want outpost-r1 for secrets/**", first)
	}
	req := first["require"].(map[string]any)
	if !reflect.DeepEqual(req["checks"], []any{"outpost-gate", "outpost-review", "outpost-release"}) || req["fresh_checks"] != true || req["block"] != true {
		t.Fatalf("the rule's requirement %v, want the three checks, fresh_checks and block", req)
	}
	if len(rules) != 3 || ruleNamed(t, doc, "docs")["targets"] == nil || !reflect.DeepEqual(doc["future_member"], []any{1.0, 2.0, 3.0}) {
		t.Fatalf("the other rules and members were not kept: %s", puts[0].Body)
	}
	pol, _ := h.Policy(ctx())
	if pol.Rules[0].Name != "outpost-r1" || !pol.Rules[0].Require.Block {
		t.Fatalf("policy after the write %+v", pol)
	}

	// Writing the rule again replaces it in first place.
	rule.Paths = []string{"secrets/**", "keys/**"}
	rule.Require.Block = false
	if err := h.WriteRule(ctx(), rule); err != nil {
		t.Fatal(err)
	}
	pol, _ = h.Policy(ctx())
	if len(pol.Rules) != 3 || pol.Rules[0].Name != "outpost-r1" || len(pol.Rules[0].Paths) != 2 || pol.Rules[0].Require.Block {
		t.Fatalf("policy after rewriting the rule %+v", pol)
	}

	if err := h.RemoveRule(ctx(), "outpost-r1"); err != nil {
		t.Fatal(err)
	}
	pol, _ = h.Policy(ctx())
	if len(pol.Rules) != 2 || pol.Rules[0].Name != "docs" || pol.Rules[1].Name != "vendor" {
		t.Fatalf("policy after removing the rule %+v", pol)
	}
	n := len(p.PolicyPuts("docs"))
	if err := h.RemoveRule(ctx(), "outpost-absent"); err != nil {
		t.Fatalf("removing a rule the policy does not hold: %v", err)
	}
	if len(p.PolicyPuts("docs")) != n {
		t.Fatal("removing a rule the policy does not hold wrote the policy")
	}
}

func TestParley_Issues(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.AddIssue("docs", fakeparley.Issue{Number: 3, Title: "three"})
	p.AddIssue("docs", fakeparley.Issue{Number: 1, Title: "one"})
	p.AddIssue("docs", fakeparley.Issue{Number: 2, Title: "two", State: "closed"})
	p.AddIssue("docs", fakeparley.Issue{Number: 4, Title: "a pull request", IsPR: true})
	p.SetIssuePageSize(1)
	got, err := parleyHub(t, p, "docs").Issues(ctx())
	if err != nil {
		t.Fatal(err)
	}
	want := []hub.Issue{
		{Number: 1, Title: "one", URL: "https://forge.example/acme/docs/issues/1"},
		{Number: 3, Title: "three", URL: "https://forge.example/acme/docs/issues/3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Issues() = %+v, want %+v", got, want)
	}
	reqs := p.RequestsTo(fakeparley.RouteIssues)
	if len(reqs) != 3 {
		t.Fatalf("%d pages read, want 3", len(reqs))
	}
	for _, r := range reqs {
		if !strings.Contains(r.Query, "state=open") {
			t.Errorf("issues requested with %q, not state=open", r.Query)
		}
	}
	if !strings.Contains(reqs[1].Query, "cursor=") {
		t.Errorf("the second page was requested without the cursor: %q", reqs[1].Query)
	}
}

func TestGitHub_Calls(t *testing.T) {
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	h := githubHub(t, g, "acme/api")

	if err := h.Reachable(ctx()); err != nil {
		t.Fatal(err)
	}
	if got, want := h.CloneURL(), g.CloneURL("acme/api"); got != want {
		t.Fatalf("CloneURL() = %q, want %q", got, want)
	}
	r := g.RequestsTo(fakegithub.RouteRepo)
	if len(r) != 1 || r[0].Path != "/repos/acme/api" || r[0].Header.Get("Authorization") != "Bearer "+g.Token() {
		t.Fatalf("repository requests %+v", r)
	}
	if err := h.FollowsOrigin(ctx(), "main"); err != nil {
		t.Fatalf("FollowsOrigin(main): %v", err)
	}
	if err := h.FollowsOrigin(ctx(), "develop"); err == nil || err.Error() != "branch develop not found" {
		t.Fatalf("FollowsOrigin(develop): %v, want branch develop not found", err)
	}

	g.SetError(fakegithub.RouteRepo, 401, "Bad credentials")
	err := h.Reachable(ctx())
	var se *hub.StatusError
	if !errors.As(err, &se) || err.Error() != "hub answered 401: Bad credentials" {
		t.Fatalf("Reachable of a refused credential: %v", err)
	}
	g.SetError(fakegithub.RouteRepo, 0, "")
	wrong := open(t, hub.Spec{Kind: hub.KindGitHub, Repo: "acme/api", HubURL: g.URL(), Credential: []byte("nope")})
	if err := wrong.Reachable(ctx()); err == nil || err.Error() != "hub answered 401: Bad credentials" {
		t.Fatalf("Reachable with a wrong token: %v", err)
	}
	g.SetError(fakegithub.RouteBranch, 500, "Server Error")
	if err := h.FollowsOrigin(ctx(), "main"); !errors.As(err, &se) || err.Error() != "hub answered 500: Server Error" {
		t.Fatalf("FollowsOrigin of a failing hub: %v", err)
	}
	g.SetError(fakegithub.RouteBranch, 0, "")

	// Writing a policy is not GitHub's: nothing is sent.
	n := len(g.Requests())
	if err := h.AdoptPolicy(ctx()); err != nil {
		t.Fatal(err)
	}
	if err := h.WriteRule(ctx(), hub.Rule{Name: "outpost-x", Paths: []string{"a/**"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveRule(ctx(), "outpost-x"); err != nil {
		t.Fatal(err)
	}
	if len(g.Requests()) != n {
		t.Fatalf("a policy write on GitHub sent requests: %+v", g.Requests()[n:])
	}
}

func TestGitHub_PolicyFromBranchProtection(t *testing.T) {
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	h := githubHub(t, g, "acme/api")
	app := int64(1)
	cases := []struct {
		name  string
		setup func()
		want  []string
	}{
		{"unprotected: GitHub answers 404", func() { g.SetProtection("acme/api", "main", nil) }, nil},
		{"contexts only", func() { g.SetProtection("acme/api", "main", &fakegithub.Protection{Contexts: []string{"ci"}}) }, []string{"ci"}},
		{"contexts and checks", func() {
			g.SetProtection("acme/api", "main", &fakegithub.Protection{Strict: true, Contexts: []string{"outpost-gate"},
				Checks: []fakegithub.Check{{Context: "outpost-review", AppID: &app}, {Context: "outpost-release"}}})
		}, []string{"outpost-gate", "outpost-review", "outpost-release"}},
		{"the same check in both", func() {
			g.SetProtectionJSON("acme/api", "main", `{"strict":false,"contexts":["ci"],"checks":[{"context":"ci","app_id":null}]}`)
		}, []string{"ci"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			p, err := h.Policy(ctx())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.Default.Checks, tc.want) || len(p.Rules) != 0 {
				t.Fatalf("Policy() = %+v, want default checks %v", p, tc.want)
			}
		})
	}
	reqs := g.RequestsTo(fakegithub.RouteRequiredChecks)
	if len(reqs) == 0 || reqs[0].Path != "/repos/acme/api/branches/main/protection/required_status_checks" {
		t.Fatalf("protection requests %+v", reqs)
	}
	g.SetError(fakegithub.RouteRequiredChecks, 403, "Resource not accessible by integration")
	if _, err := h.Policy(ctx()); err == nil || err.Error() != "hub answered 403: Resource not accessible by integration" {
		t.Fatalf("Policy of a refused read: %v", err)
	}
}

func TestGitHub_IssuesFollowPages(t *testing.T) {
	g := fakegithub.New(t)
	g.AddRepo(t, "o/r")
	g.AddIssue("o/r", fakegithub.Issue{Number: 3, Title: "three"})
	g.AddIssue("o/r", fakegithub.Issue{Number: 4, Title: "a pull request", PullRequest: true})
	g.AddIssue("o/r", fakegithub.Issue{Number: 1, Title: "one"})
	g.AddIssue("o/r", fakegithub.Issue{Number: 2, Title: "closed", State: "closed"})
	g.SetPageSize(2)
	got, err := githubHub(t, g, "o/r").Issues(ctx())
	if err != nil {
		t.Fatal(err)
	}
	want := []hub.Issue{
		{Number: 1, Title: "one", URL: "https://github.example/o/r/issues/1"},
		{Number: 3, Title: "three", URL: "https://github.example/o/r/issues/3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Issues() = %+v, want %+v", got, want)
	}
	reqs := g.RequestsTo(fakegithub.RouteIssues)
	if len(reqs) != 2 {
		t.Fatalf("%d pages read, want 2", len(reqs))
	}
	if q := reqs[0].Query; !strings.Contains(q, "state=open") || !strings.Contains(q, "per_page=100") {
		t.Fatalf("the first page's query %q", q)
	}
	if !strings.Contains(reqs[1].Query, "page=2") {
		t.Fatalf("the second page's query %q does not follow the Link", reqs[1].Query)
	}
}

func TestGit_Calls(t *testing.T) {
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo, gitrepo.WithCredential("deploy", "s3cret"))
	h := open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL(), Credential: []byte("s3cret"), CredentialUser: "deploy"})
	if err := h.Reachable(ctx()); err != nil {
		t.Fatal(err)
	}
	if got := h.CloneURL(); got != srv.RepoURL() {
		t.Fatalf("CloneURL() = %q, want the repository URL", got)
	}
	if err := h.FollowsOrigin(ctx(), "main"); err != nil {
		t.Fatalf("FollowsOrigin(main): %v", err)
	}
	if err := h.FollowsOrigin(ctx(), "develop"); err == nil || err.Error() != "branch develop not found" {
		t.Fatalf("FollowsOrigin(develop): %v", err)
	}
	pol, err := h.Policy(ctx())
	if err != nil || len(pol.Missing()) != 0 {
		t.Fatalf("plain Git's own policy %+v, %v, want one requiring the checks", pol, err)
	}
	for name, err := range map[string]error{
		"AdoptPolicy": h.AdoptPolicy(ctx()),
		"WriteRule":   h.WriteRule(ctx(), hub.Rule{Name: "outpost-x", Paths: []string{"a/**"}}),
		"RemoveRule":  h.RemoveRule(ctx(), "outpost-x"),
	} {
		if err != nil {
			t.Errorf("%s on plain Git: %v", name, err)
		}
	}

	refused := []struct {
		name string
		h    hub.Hub
	}{
		{"a wrong credential", open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL(), Credential: []byte("wrong"), CredentialUser: "deploy"})},
		{"no credential", open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()})},
		{"a repository the server does not have", open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.URL() + "/other.git", Credential: []byte("s3cret"), CredentialUser: "deploy"})},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.h.Reachable(ctx())
			if err == nil || !strings.HasPrefix(err.Error(), "git ls-remote exited 128: ") || errors.Is(err, hub.ErrUnreachable) {
				t.Fatalf("Reachable: %v, want git ls-remote exited 128 with its last line of stderr", err)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("the reason holds more than the last line: %q", err)
			}
		})
	}

	openSrv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	anon, _ := hub.Open(hub.Spec{Kind: hub.KindGit, Repo: openSrv.RepoURL()})
	if err := anon.Reachable(ctx()); err != nil {
		t.Fatalf("Reachable of an open repository without a credential: %v", err)
	}
}

func TestGit_IssuesAreUnavailableWithoutCallingTheHub(t *testing.T) {
	silent := gitrepo.SilentListener(t, "127.0.0.1:0")
	h := open(t, hub.Spec{Kind: hub.KindGit, Repo: silent.URL() + "/repo.git"})
	issues, err := h.Issues(ctx())
	if !errors.Is(err, hub.ErrCapability) || err.Error() != "capability issues unavailable: plain Git has no issues" || issues != nil {
		t.Fatalf("Issues() = %v, %v", issues, err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := silent.Connections(); n != 0 {
		t.Fatalf("listing issues on plain Git made %d connections", n)
	}
}

func TestUnreachable(t *testing.T) {
	restore := hub.SetTimeouts(500*time.Millisecond, 1500*time.Millisecond)
	defer restore()

	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	silent := gitrepo.SilentListener(t, "127.0.0.1:0")
	closed := closedPortURL(t)

	cases := []struct {
		name  string
		h     hub.Hub
		setup func()
		call  func(hub.Hub) error
	}{
		{"parley stopped", parleyHub(t, p, "docs"), p.Stop, func(h hub.Hub) error { return h.Reachable(ctx()) }},
		{"parley stopped, issues", parleyHub(t, p, "docs"), p.Stop, func(h hub.Hub) error { _, err := h.Issues(ctx()); return err }},
		{"parley stopped, policy write", parleyHub(t, p, "docs"), p.Stop, func(h hub.Hub) error {
			return h.WriteRule(ctx(), hub.Rule{Name: "outpost-a", Paths: []string{"a/**"}})
		}},
		{"parley past the deadline", parleyHub(t, p, "docs"), func() { p.SetDelay(fakeparley.RouteWorkspace, 2*time.Second) },
			func(h hub.Hub) error { return h.Reachable(ctx()) }},
		{"parley's sync past its own deadline", parleyHub(t, p, "docs"), func() { p.SetDelay(fakeparley.RouteSync, 3*time.Second) },
			func(h hub.Hub) error { return h.FollowsOrigin(ctx(), "main") }},
		{"github stopped", githubHub(t, g, "acme/api"), g.Stop, func(h hub.Hub) error { return h.Reachable(ctx()) }},
		{"github past the deadline", githubHub(t, g, "acme/api"), func() { g.SetDelay(fakegithub.RouteRequiredChecks, 2*time.Second) },
			func(h hub.Hub) error { _, err := h.Policy(ctx()); return err }},
		{"git refused", open(t, hub.Spec{Kind: hub.KindGit, Repo: closed + "/repo.git"}), func() {}, func(h hub.Hub) error { return h.Reachable(ctx()) }},
		{"git silent", open(t, hub.Spec{Kind: hub.KindGit, Repo: silent.URL() + "/repo.git"}), func() {}, func(h hub.Hub) error { return h.Reachable(ctx()) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p.Start()
			g.Start()
			p.SetDelay(fakeparley.RouteWorkspace, 0)
			p.SetDelay(fakeparley.RouteSync, 0)
			g.SetDelay(fakegithub.RouteRequiredChecks, 0)
			tc.setup()
			start := time.Now()
			err := tc.call(tc.h)
			took := time.Since(start)
			if !errors.Is(err, hub.ErrUnreachable) {
				t.Fatalf("error %v, want one wrapping ErrUnreachable", err)
			}
			var ue *hub.UnreachableError
			if !errors.As(err, &ue) || ue.Reason == "" {
				t.Fatalf("error %#v, want an *UnreachableError with a reason", err)
			}
			if prefix := "hub " + tc.h.Name() + " unreachable: "; !strings.HasPrefix(err.Error(), prefix) {
				t.Fatalf("error %q, want the prefix %q", err, prefix)
			}
			if took > 2500*time.Millisecond {
				t.Fatalf("the call took %v, past its deadline", took)
			}
		})
	}

	// Parley's sync waits longer than any other call, and a hub that is
	// back answers again.
	p.Start()
	p.SetDelay(fakeparley.RouteSync, 800*time.Millisecond)
	h := parleyHub(t, p, "docs")
	if err := h.FollowsOrigin(ctx(), "main"); err != nil {
		t.Fatalf("a sync answered after 800 ms, under its deadline: %v", err)
	}
	if err := h.Reachable(ctx()); err != nil {
		t.Fatalf("Reachable once the hub is back: %v", err)
	}
}

func TestCloneEnv_ClonesFromEachHub(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo, gitrepo.WithCredential("git", "tok"))

	cases := []struct {
		name string
		h    hub.Hub
	}{
		{"parley", parleyHub(t, p, "docs")},
		{"github", githubHub(t, g, "acme/api")},
		{"git", open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL(), Credential: []byte("tok")})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.h.Reachable(ctx()); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "clone")
			clone := func(env map[string]string) ([]byte, error) {
				cmd := exec.Command("git", "-c", "credential.helper=", "clone", "--depth", "1", "--branch", "main", tc.h.CloneURL(), dest)
				cmd.Env = append(gitrepo.Env(), "GIT_TERMINAL_PROMPT=0")
				for k, v := range env {
					cmd.Env = append(cmd.Env, k+"="+v)
				}
				return cmd.CombinedOutput()
			}
			if out, err := clone(nil); err == nil {
				t.Fatalf("a clone without the credential succeeded:\n%s", out)
			}
			if out, err := clone(tc.h.CloneEnv()); err != nil {
				t.Fatalf("git clone with CloneEnv: %v\n%s", err, out)
			}
			readme, err := os.ReadFile(filepath.Join(dest, "README.md"))
			if err != nil || string(readme) != gitrepo.Readme {
				t.Fatalf("the clone's README.md %q (%v)", readme, err)
			}
			if out, _ := exec.Command("git", "-C", dest, "config", "--list", "--local").Output(); strings.Contains(string(out), "Authorization") {
				t.Fatalf("the clone's configuration keeps the credential:\n%s", out)
			}
		})
	}
}

func TestParley_EachCallHasItsOwnDeadline(t *testing.T) {
	restore := hub.SetTimeouts(400*time.Millisecond, 400*time.Millisecond)
	defer restore()
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	p.AddIssue("docs", fakeparley.Issue{Number: 1, Title: "one", State: "open"})
	p.AddIssue("docs", fakeparley.Issue{Number: 2, Title: "two", State: "open"})
	p.SetIssuePageSize(1)
	// Each page answers within the deadline; the two together do not.
	p.SetDelay(fakeparley.RouteIssues, 250*time.Millisecond)
	issues, err := parleyHub(t, p, "docs").Issues(ctx())
	if err != nil {
		t.Fatalf("Issues over two pages each answered in time: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("Issues = %+v, want both issues", issues)
	}
}

func TestHub_ErrorMessageIsOneShortLine(t *testing.T) {
	long := strings.Repeat("x", 5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>\n" + long + "\n</html>"))
	}))
	t.Cleanup(srv.Close)
	for _, spec := range []hub.Spec{
		{Kind: hub.KindParley, Repo: "docs", HubURL: srv.URL, Credential: []byte("t")},
		{Kind: hub.KindGitHub, Repo: "acme/api", HubURL: srv.URL, Credential: []byte("t")},
	} {
		err := open(t, spec).Reachable(ctx())
		var se *hub.StatusError
		if !errors.As(err, &se) {
			t.Fatalf("%s: Reachable = %v, want a status error", spec.Kind, err)
		}
		if len(se.Message) > 200 || strings.Contains(se.Message, "\n") {
			t.Fatalf("%s: the error message is %d bytes over several lines, want one line of at most 200: %.80q", spec.Kind, len(se.Message), se.Message)
		}
	}
}

func TestHub_CancelledCallIsNotUnreachable(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "docs")
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, h := range map[string]hub.Hub{"parley": parleyHub(t, p, "docs"), "github": githubHub(t, g, "acme/api")} {
		err := h.Reachable(cancelled)
		if !errors.Is(err, context.Canceled) || errors.Is(err, hub.ErrUnreachable) {
			t.Fatalf("%s: Reachable with a cancelled context = %v, want context.Canceled and not unreachable", name, err)
		}
	}
}

func TestParley_WriteRuleRetriesARevisionMismatch(t *testing.T) {
	var mu sync.Mutex
	revision, puts, raced := 1, 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			_, _ = fmt.Fprintf(w, `{"revision":%d,"default":{"checks":[]},"rules":[]}`, revision)
			if !raced {
				// Another writer replaces the policy after this read.
				raced = true
				revision++
			}
		case http.MethodPut:
			puts++
			if r.Header.Get("If-Match") != strconv.Itoa(revision) {
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = io.WriteString(w, `{"error":{"code":412,"message":"revision mismatch","error_type":"revision_mismatch"}}`)
				return
			}
			revision++
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	h := open(t, hub.Spec{Kind: hub.KindParley, Repo: "docs", HubURL: srv.URL, Credential: []byte("t")})
	rule := hub.Rule{Name: "outpost-1", Paths: []string{"db/**"}, Require: hub.Requirement{Checks: hub.Checks, FreshChecks: true}}
	if err := h.WriteRule(ctx(), rule); err != nil {
		t.Fatalf("WriteRule after another writer changed the policy: %v", err)
	}
	if puts != 2 {
		t.Fatalf("the hub received %d PUTs, want the refused one and its retry", puts)
	}
}

func TestGitHub_ProtectionUnanswerableIsUnreachable(t *testing.T) {
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/api")
	g.SetError(fakegithub.RouteRequiredChecks, http.StatusBadGateway, "Server Error")
	_, err := githubHub(t, g, "acme/api").Policy(ctx())
	if !errors.Is(err, hub.ErrUnreachable) {
		t.Fatalf("Policy when GitHub answers 502 = %v, want unreachable", err)
	}
}

func TestHub_HasBranch(t *testing.T) {
	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	p := fakeparley.New(t)
	p.AddWorkspace(t, "web")
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/web")
	hubs := map[string]hub.Hub{
		"git":    open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()}),
		"parley": parleyHub(t, p, "web"),
		"github": githubHub(t, g, "acme/web"),
	}
	for name, h := range hubs {
		t.Run(name, func(t *testing.T) {
			if ok, err := h.HasBranch(ctx(), "main"); !ok || err != nil {
				t.Fatalf("HasBranch(main) = %v, %v, want true", ok, err)
			}
			if ok, err := h.HasBranch(ctx(), "no-such"); ok || err != nil {
				t.Fatalf("HasBranch(no-such) = %v, %v, want false", ok, err)
			}
		})
	}

	p.Stop()
	_, err := hubs["parley"].HasBranch(ctx(), "main")
	var ue *hub.UnreachableError
	if !errors.As(err, &ue) || !strings.HasPrefix(err.Error(), "hub "+p.URL()+" unreachable: ") {
		t.Fatalf("HasBranch on a stopped hub: %v, want hub %s unreachable", err, p.URL())
	}
}

func TestHub_CreateFork(t *testing.T) {
	p := fakeparley.New(t)
	p.AddWorkspace(t, "web")
	h := parleyHub(t, p, "web")
	url, err := h.CreateFork(ctx(), "t7")
	if err != nil || url != p.GitURL("web--t7") {
		t.Fatalf("CreateFork = %q, %v, want the fork's clone URL %s", url, err, p.GitURL("web--t7"))
	}
	forks := p.RequestsTo(fakeparley.RouteForks)
	if len(forks) != 1 || forks[0].Path != "/api/v1/workspaces/web/forks" || !strings.Contains(string(forks[0].Body), `"name":"t7"`) {
		t.Fatalf("fork requests %+v, want one POST of the name t7", forks)
	}
	fork := open(t, hub.Spec{Kind: hub.KindParley, Repo: "web--t7", HubURL: p.URL(), Credential: []byte(p.Token())})
	if ok, err := fork.HasBranch(ctx(), "main"); !ok || err != nil {
		t.Fatalf("the fork's main: %v, %v, want a clone of the parent", ok, err)
	}
	again, err := h.CreateFork(ctx(), "t7")
	if err != nil || again != url {
		t.Fatalf("CreateFork of a fork that exists = %q, %v, want its clone URL %s", again, err, url)
	}
	if got := p.RequestsTo(fakeparley.RouteForks); got[len(got)-1].Status != http.StatusConflict {
		t.Fatalf("the second fork answered %d, want 409", got[len(got)-1].Status)
	}

	repo := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	g := fakegithub.New(t)
	g.AddRepo(t, "acme/web")
	for name, h := range map[string]hub.Hub{
		"git":    open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()}),
		"github": githubHub(t, g, "acme/web"),
	} {
		if _, err := h.CreateFork(ctx(), "t7"); !errors.Is(err, hub.ErrNoForks) {
			t.Errorf("CreateFork on %s: %v, want ErrNoForks", name, err)
		}
	}
	if n := len(g.Requests()); n != 0 {
		t.Errorf("CreateFork on github sent %d requests, want none", n)
	}
}

func TestParley_ChangeVersionAndMarkReady(t *testing.T) {
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	first := repo.Commit(t, "feature", map[string]string{"a.txt": "a\n"}, "first")
	h := parleyHub(t, p, "web")
	c, err := h.OpenDraftChange(ctx(), hub.DraftChange{Branch: "feature", Base: "main", Title: "Feature"})
	if err != nil {
		t.Fatal(err)
	}

	// Each head of the change's source branch is a version of its own.
	wantVersion := func(sha string, want int) {
		t.Helper()
		v, err := h.ChangeVersion(ctx(), c.Number, sha)
		if err != nil || v == nil || *v != want {
			t.Fatalf("ChangeVersion(%d, %s) = %v, %v; want %d", c.Number, sha, v, err, want)
		}
	}
	wantVersion(first, 1)
	second := repo.Commit(t, "feature", map[string]string{"a.txt": "b\n"}, "second")
	wantVersion(second, 2)
	wantVersion(first, 1)
	r := p.RequestsTo(fakeparley.RouteChangeByCommit)
	if len(r) == 0 || r[0].Path != "/api/v1/workspaces/web/changes/by-commit/"+first {
		t.Fatalf("by-commit requests %+v", r)
	}
	// A commit no version has: no version, and no error.
	if v, err := h.ChangeVersion(ctx(), c.Number, strings.Repeat("0", 40)); err != nil || v != nil {
		t.Fatalf("ChangeVersion of an unknown commit = %v, %v; want nil, nil", v, err)
	}

	if err := h.MarkReady(ctx(), c); err != nil {
		t.Fatal(err)
	}
	if got := p.Changes("web")[0].State; got != "open" {
		t.Fatalf("the change is %s after MarkReady, want open", got)
	}
	patches := p.RequestsTo(fakeparley.RouteUpdateChange)
	if len(patches) != 1 || patches[0].Path != fmt.Sprintf("/api/v1/workspaces/web/changes/%d", c.Number) ||
		strings.TrimSpace(string(patches[0].Body)) != `{"state":"open"}` {
		t.Fatalf("PATCH requests %+v", patches)
	}
	var se *hub.StatusError
	if err := h.MarkReady(ctx(), hub.Change{Number: 99}); !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("MarkReady of an unknown change: %v, want a 404", err)
	}
}

func TestGitHub_MarkReady(t *testing.T) {
	g := fakegithub.New(t)
	repo := g.AddRepo(t, "acme/api")
	repo.Commit(t, "feature", map[string]string{"a.txt": "a\n"}, "first")
	h := githubHub(t, g, "acme/api")
	c, err := h.OpenDraftChange(ctx(), hub.DraftChange{Branch: "feature", Base: "main", Title: "Feature"})
	if err != nil {
		t.Fatal(err)
	}
	if !g.Pulls("acme/api")[0].Draft {
		t.Fatal("the pull request was not opened as a draft")
	}

	// A mutation GitHub answers with errors is a failure carrying the
	// first error's message, and the pull request stays a draft.
	g.SetGraphQLError("the pull request is locked")
	err = h.MarkReady(ctx(), c)
	if err == nil || !strings.Contains(err.Error(), "the pull request is locked") || !g.Pulls("acme/api")[0].Draft {
		t.Fatalf("MarkReady answered with errors: %v, draft %v", err, g.Pulls("acme/api")[0].Draft)
	}
	g.SetGraphQLError("")

	if err := h.MarkReady(ctx(), c); err != nil {
		t.Fatal(err)
	}
	if g.Pulls("acme/api")[0].Draft {
		t.Fatal("the pull request is still a draft after MarkReady")
	}
	r := g.RequestsTo(fakegithub.RouteGraphQL)
	var body struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	if len(r) != 2 || json.Unmarshal(r[1].Body, &body) != nil || body.Variables["id"] != c.NodeID ||
		!strings.Contains(body.Query, "markPullRequestReadyForReview(input:{pullRequestId:$id})") ||
		r[1].Header.Get("Authorization") != "Bearer "+g.Token() {
		t.Fatalf("GraphQL requests %+v", r)
	}

	// On GitHub Enterprise, whose REST API is under /api/v3, GraphQL is at
	// /api/graphql.
	enterprise := open(t, hub.Spec{Kind: hub.KindGitHub, Repo: "acme/api", HubURL: g.URL() + "/api/v3", Credential: []byte(g.Token())})
	if err := enterprise.MarkReady(ctx(), c); err != nil {
		t.Fatal(err)
	}
	if n := len(g.RequestsTo(fakegithub.RouteEnterpriseGraphQL)); n != 1 {
		t.Fatalf("%d requests to /api/graphql, want 1", n)
	}

	// GitHub's changes have no versions: nothing is asked.
	before := len(g.Requests())
	if v, err := h.ChangeVersion(ctx(), c.Number, repo.Head("feature")); v != nil || err != nil {
		t.Fatalf("ChangeVersion on GitHub = %v, %v; want nil, nil", v, err)
	}
	if len(g.Requests()) != before {
		t.Fatalf("ChangeVersion on GitHub sent %+v", g.Requests()[before:])
	}
}

func TestGit_NoChangeVersionOrReady(t *testing.T) {
	h := open(t, hub.Spec{Kind: hub.KindGit, Repo: closedPortURL(t) + "/repo.git"})
	if v, err := h.ChangeVersion(ctx(), 1, strings.Repeat("a", 40)); v != nil || err != nil {
		t.Fatalf("ChangeVersion on Git = %v, %v; want nil, nil", v, err)
	}
	if err := h.MarkReady(ctx(), hub.Change{Number: 1}); err != nil {
		t.Fatalf("MarkReady on Git: %v", err)
	}
}

func TestHub_Sync(t *testing.T) {
	t.Parallel()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	tip := repo.Commit(t, "main", map[string]string{"a.txt": "a\n"}, "a")
	ph := parleyHub(t, p, "web")
	if got, err := ph.Sync(ctx(), "main"); err != nil || got != (hub.SyncResult{Default: hub.SyncUpToDate, Tip: tip}) {
		t.Fatalf("parley Sync(main) = %+v, %v; want up_to_date at %s", got, err, tip)
	}
	p.SetSync("web", fakeparley.SyncBranch{Name: "main", Result: "fast_forward", LocalSHA: "abc123", OriginSHA: "abc123"})
	if got, err := ph.Sync(ctx(), "main"); err != nil || got != (hub.SyncResult{Default: hub.SyncFastForward, Tip: "abc123"}) {
		t.Fatalf("parley Sync(main) = %+v, %v; want the branch's result and local head", got, err)
	}
	if _, err := ph.Sync(ctx(), "develop"); err == nil || err.Error() != "branch develop not found" {
		t.Fatalf("parley Sync(develop): %v", err)
	}

	g := fakegithub.New(t)
	grepo := g.AddRepo(t, "acme/web")
	if got, err := githubHub(t, g, "acme/web").Sync(ctx(), "main"); err != nil || got != (hub.SyncResult{Default: hub.SyncUpToDate, Tip: grepo.Head("main")}) {
		t.Fatalf("github Sync(main) = %+v, %v; want up_to_date at the branch's head", got, err)
	}

	r := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", r)
	gh := open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()})
	if got, err := gh.Sync(ctx(), "main"); err != nil || got != (hub.SyncResult{Default: hub.SyncUpToDate, Tip: r.Head("main")}) {
		t.Fatalf("git Sync(main) = %+v, %v; want up_to_date at the branch's head", got, err)
	}
	if _, err := gh.Land(ctx(), hub.Land{SHA: r.Head("main")}); !errors.Is(err, hub.ErrLandHere) {
		t.Fatalf("git Land: %v, want ErrLandHere", err)
	}
}

// TestHub_Land runs serially: it shortens the package's land timeouts.
func TestHub_Land(t *testing.T) {
	defer hub.SetLandTimeouts(5*time.Second, 10*time.Millisecond)()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	head := repo.Commit(t, "item-1", map[string]string{"a.txt": "a\n"}, "a")
	p.AddChange("web", fakeparley.Change{Number: 5, State: "open", SourceWorkspace: "web", SourceBranch: "item-1", Version: 1, HeadSHA: head})
	ph := parleyHub(t, p, "web")
	p.QueueLand("web", fakeparley.LandAnswer{Kind: fakeparley.LandConflict, Message: "main moved"},
		fakeparley.LandAnswer{Kind: fakeparley.LandBlocked, Message: "a rule blocks it"},
		fakeparley.LandAnswer{Kind: fakeparley.LandFailed},
		fakeparley.LandAnswer{Kind: fakeparley.LandRunningConflict, Message: "main moved meanwhile"},
		fakeparley.LandAnswer{Kind: fakeparley.LandRunningBlocked, Message: "a rule blocks it now"},
		fakeparley.LandAnswer{Kind: fakeparley.LandRunning})
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); !errors.Is(err, hub.ErrConflict) || !strings.Contains(err.Error(), "main moved") {
		t.Fatalf("land_conflict: %v, want ErrConflict with the hub's message", err)
	}
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); !errors.Is(err, hub.ErrPolicyBlocked) || !strings.Contains(err.Error(), "a rule blocks it") {
		t.Fatalf("policy_blocked: %v, want ErrPolicyBlocked with the hub's message", err)
	}
	var se *hub.StatusError
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); !errors.As(err, &se) || se.Status != 503 || se.Type != "land_failed" ||
		errors.Is(err, hub.ErrConflict) {
		t.Fatalf("land_failed: %v, want a 503 StatusError of type land_failed", err)
	}
	// A running landing that ends in a conflict or a block is one.
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); !errors.Is(err, hub.ErrConflict) ||
		!strings.Contains(err.Error(), "main moved meanwhile") {
		t.Fatalf("a running landing that conflicts: %v, want ErrConflict with the landing's reason", err)
	}
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); !errors.Is(err, hub.ErrPolicyBlocked) ||
		!strings.Contains(err.Error(), "a rule blocks it now") {
		t.Fatalf("a running landing that is blocked: %v, want ErrPolicyBlocked with the landing's reason", err)
	}
	landed, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1})
	if err != nil || landed.SHA != repo.Head("main") {
		t.Fatalf("a running landing: %+v, %v; want main's head %s", landed, err, repo.Head("main"))
	}

	g := fakegithub.New(t)
	grepo := g.AddRepo(t, "acme/web")
	sha := grepo.Commit(t, "item-1", map[string]string{"a.txt": "a\n"}, "a")
	g.AddPull("acme/web", fakegithub.Pull{Number: 3, Head: "item-1", Base: "main"})
	gh := githubHub(t, g, "acme/web")
	if _, err := gh.Land(ctx(), hub.Land{Change: 3, SHA: "0000000"}); !errors.Is(err, hub.ErrConflict) {
		t.Fatalf("a head that moved: %v, want ErrConflict", err)
	}
	landed, err = gh.Land(ctx(), hub.Land{Change: 3, SHA: sha})
	if err != nil || landed.SHA != grepo.Head("main") {
		t.Fatalf("github land: %+v, %v; want main's head", landed, err)
	}
	if _, err := gh.Land(ctx(), hub.Land{Change: 3, SHA: sha}); !errors.Is(err, hub.ErrConflict) {
		t.Fatalf("a merged pull request: %v, want ErrConflict (405)", err)
	}
}

func TestHub_ChangeLanded(t *testing.T) {
	t.Parallel()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	head := repo.Commit(t, "item-1", map[string]string{"a.txt": "a\n"}, "a")
	p.AddChange("web", fakeparley.Change{Number: 5, State: "open", SourceWorkspace: "web", SourceBranch: "item-1", Version: 1, HeadSHA: head})
	ph := parleyHub(t, p, "web")
	if sha, err := ph.ChangeLanded(ctx(), 5); err != nil || sha != "" {
		t.Fatalf("parley ChangeLanded of an open change = %q, %v; want none", sha, err)
	}
	// The answer to the landing is lost; the change has landed.
	p.QueueLand("web", fakeparley.LandAnswer{Kind: fakeparley.LandLost})
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); err == nil {
		t.Fatal("a landing whose answer is lost: no error")
	}
	if sha, err := ph.ChangeLanded(ctx(), 5); err != nil || sha != repo.Head("main") {
		t.Fatalf("parley ChangeLanded of a landed change = %q, %v; want main's head %s", sha, err, repo.Head("main"))
	}

	g := fakegithub.New(t)
	grepo := g.AddRepo(t, "acme/web")
	sha := grepo.Commit(t, "item-1", map[string]string{"a.txt": "a\n"}, "a")
	g.AddPull("acme/web", fakegithub.Pull{Number: 3, Head: "item-1", Base: "main"})
	gh := githubHub(t, g, "acme/web")
	if got, err := gh.ChangeLanded(ctx(), 3); err != nil || got != "" {
		t.Fatalf("github ChangeLanded of an open pull request = %q, %v; want none", got, err)
	}
	if _, err := gh.Land(ctx(), hub.Land{Change: 3, SHA: sha}); err != nil {
		t.Fatal(err)
	}
	if got, err := gh.ChangeLanded(ctx(), 3); err != nil || got != grepo.Head("main") {
		t.Fatalf("github ChangeLanded of a merged pull request = %q, %v; want main's head %s", got, err, grepo.Head("main"))
	}

	r := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", r)
	if got, err := open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()}).ChangeLanded(ctx(), 0); err != nil || got != "" {
		t.Fatalf("git ChangeLanded = %q, %v; want none: Outpost merges there itself", got, err)
	}
}

func TestHub_Revert(t *testing.T) {
	t.Parallel()
	p := fakeparley.New(t)
	repo := p.AddWorkspace(t, "web")
	head := repo.Commit(t, "item-1", map[string]string{"a.txt": "a\n"}, "a")
	p.AddChange("web", fakeparley.Change{Number: 5, State: "open", SourceWorkspace: "web", SourceBranch: "item-1", Version: 1, HeadSHA: head})
	ph := parleyHub(t, p, "web")
	if _, err := ph.Revert(ctx(), 5); err == nil {
		t.Fatal("parley Revert of a change that has not landed: no error")
	}
	if _, err := ph.Land(ctx(), hub.Land{Change: 5, HubVersion: 1}); err != nil {
		t.Fatal(err)
	}
	c, err := ph.Revert(ctx(), 5)
	if err != nil || c.Number != 6 || c.HubVersion != 1 || c.SHA != repo.Head("revert-5") {
		t.Fatalf("parley Revert(5) = %+v, %v; want change 6 at version 1, its head %s", c, err, repo.Head("revert-5"))
	}
	reqs := p.RequestsTo(fakeparley.RouteRevert)
	if last := reqs[len(reqs)-1]; !strings.HasSuffix(last.Path, "/workspaces/web/changes/5/revert") {
		t.Fatalf("revert request %s", last.Path)
	}

	g := fakegithub.New(t)
	g.AddRepo(t, "acme/web")
	if _, err := githubHub(t, g, "acme/web").Revert(ctx(), 3); !errors.Is(err, hub.ErrRevertHere) {
		t.Fatalf("github Revert: %v, want ErrRevertHere", err)
	}
	r := gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", r)
	if _, err := open(t, hub.Spec{Kind: hub.KindGit, Repo: srv.RepoURL()}).Revert(ctx(), 0); !errors.Is(err, hub.ErrRevertHere) {
		t.Fatalf("git Revert: %v, want ErrRevertHere", err)
	}
}
