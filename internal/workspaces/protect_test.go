package workspaces_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
)

// protectedPath is an entry of a workspace's protected_paths.
type protectedPath struct {
	ID         string  `json:"id"`
	Glob       string  `json:"glob"`
	ApproverID *string `json:"approver_id"`
	Block      bool    `json:"block"`
	Origin     string  `json:"origin"`
	Rule       string  `json:"rule,omitempty"`
}

// protect asks for the rule on the workspace ref with the Admin's key.
func (f *fixture) protect(t *testing.T, ref string, rule map[string]any) *protectedPathAnswer {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, "/api/v1/workspaces/"+ref+"/protected", f.adminKey, rule)
	a := &protectedPathAnswer{status: r.Status, message: r.ErrorMessage(), body: r.Body}
	if r.Status == http.StatusCreated {
		r.JSON(t, &a.fields)
		r.JSON(t, &a.path)
	}
	return a
}

// protectedPathAnswer is the answer of a protect request.
type protectedPathAnswer struct {
	status  int
	message string
	body    []byte
	fields  map[string]any
	path    protectedPath
}

// mustProtect protects the rule on the workspace ref and returns the
// stored path, failing the test on anything but 201.
func (f *fixture) mustProtect(t *testing.T, ref string, rule map[string]any) protectedPath {
	t.Helper()
	a := f.protect(t, ref, rule)
	if a.status != http.StatusCreated {
		t.Fatalf("protecting %v: status %d: %s", rule, a.status, a.body)
	}
	return a.path
}

// unprotect asks to remove the Outpost rule of glob from the workspace ref.
func (f *fixture) unprotect(t *testing.T, ref, glob string) (int, string, []byte) {
	t.Helper()
	r := f.s.Do(t, http.MethodDelete, "/api/v1/workspaces/"+ref+"/protected?glob="+url.QueryEscape(glob), f.adminKey, nil)
	return r.Status, r.ErrorMessage(), r.Body
}

// protectedPaths is the protected_paths of the workspace ref as GET
// answers it.
func (f *fixture) protectedPaths(t *testing.T, ref string) []protectedPath {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/"+ref, f.adminKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("reading workspace %s: status %d: %s", ref, r.Status, r.Body)
	}
	var v struct {
		ProtectedPaths []protectedPath `json:"protected_paths"`
	}
	r.JSON(t, &v)
	return v.ProtectedPaths
}

// outpostPaths are the paths of origin outpost among paths.
func outpostPaths(paths []protectedPath) []protectedPath {
	var out []protectedPath
	for _, p := range paths {
		if p.Origin == "outpost" {
			out = append(out, p)
		}
	}
	return out
}

// writtenRules decodes the rules of a policy PUT.
func writtenRules(t *testing.T, put fakeparley.PolicyPut) []fakeparley.Rule {
	t.Helper()
	var doc fakeparley.Policy
	if err := json.Unmarshal(put.Body, &doc); err != nil {
		t.Fatalf("decoding a policy PUT: %v: %s", err, put.Body)
	}
	return doc.Rules
}

// ruleNames names the rules of the policy, in order.
func ruleNames(p fakeparley.Policy) []string {
	var out []string
	for _, r := range p.Rules {
		out = append(out, r.Name)
	}
	return out
}

// githubWrites are the requests of the GitHub API for acme/<name>, from
// the from-th on, that are not reads: neither a GET or HEAD of the API nor
// a fetch over git.
func githubWrites(g *fakegithub.Hub, name string, from int) []fakegithub.Request {
	var out []fakegithub.Request
	for _, r := range githubRequestsFor(g, name)[from:] {
		read := r.Method == http.MethodGet || r.Method == http.MethodHead || strings.HasSuffix(r.Path, "/git-upload-pack")
		if !read {
			out = append(out, r)
		}
	}
	return out
}

func TestProtect_StoresAndWritesTheRule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cases := []struct {
		name     string
		hub      string
		glob     string
		approver bool
	}{
		{"github, an approver", "github", "db/**", true},
		{"parley, an approver", "parley", "db/**", true},
		{"parley, blocked", "parley", "secrets/**", false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "protect-" + string(rune('a'+i))
			var body map[string]any
			if tc.hub == "github" {
				body, _ = githubBody(t, f.github, name)
			} else {
				body = parleyBody(t, f.parley, name)
			}
			id := f.mustRegister(t, body)["id"].(string)
			registered := len(githubRequestsFor(f.github, name))

			rule := map[string]any{"glob": tc.glob}
			if tc.approver {
				rule["approver"] = f.memberID
			} else {
				rule["block"] = true
			}
			a := f.protect(t, id, rule)
			if a.status != http.StatusCreated {
				t.Fatalf("status %d: %s", a.status, a.body)
			}
			keys := slices.Sorted(func(yield func(string) bool) {
				for k := range a.fields {
					if !yield(k) {
						return
					}
				}
			})
			if want := []string{"approver_id", "block", "glob", "id", "origin"}; !slices.Equal(keys, want) {
				t.Errorf("answered the fields %v, want %v", keys, want)
			}
			got := a.path
			if got.ID == "" || got.Glob != tc.glob || got.Block == tc.approver || got.Origin != "outpost" {
				t.Errorf("answered %+v, want glob %s, block %v, origin outpost", got, tc.glob, !tc.approver)
			}
			if tc.approver && (got.ApproverID == nil || *got.ApproverID != f.memberID) {
				t.Errorf("approver_id %v, want %s", got.ApproverID, f.memberID)
			}
			if !tc.approver && got.ApproverID != nil {
				t.Errorf("approver_id %q, want null", *got.ApproverID)
			}
			if listed := outpostPaths(f.protectedPaths(t, id)); !reflect.DeepEqual(listed, []protectedPath{got}) {
				t.Errorf("the workspace lists %+v, want %+v", listed, []protectedPath{got})
			}

			if tc.hub == "github" {
				if w := githubWrites(f.github, name, registered); len(w) != 0 {
					t.Errorf("the hub recorded writes %+v, want none", w)
				}
				return
			}
			puts := f.parley.PolicyPuts(name)
			if len(puts) != 1 {
				t.Fatalf("%d policy PUTs, want 1", len(puts))
			}
			rules := writtenRules(t, puts[0])
			if len(rules) == 0 {
				t.Fatalf("the PUT holds no rule: %s", puts[0].Body)
			}
			first := rules[0]
			if first.Name != "outpost-"+got.ID || !slices.Equal(first.Paths, []string{tc.glob}) {
				t.Errorf("the first rule written is %s %v, want outpost-%s [%s]", first.Name, first.Paths, got.ID, tc.glob)
			}
			if !slices.Equal(first.Require.Checks, outpostChecks) || !first.Require.FreshChecks || first.Require.Block != !tc.approver {
				t.Errorf("the rule requires %+v, want the three checks, fresh_checks and block %v", first.Require, !tc.approver)
			}
		})
	}
}

func TestProtect_RejectsBadRules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cases := []struct {
		name    string
		rule    map[string]any
		message string
	}{
		{"approver and block", map[string]any{"glob": "db/**", "approver": f.memberID, "block": true}, "give either approver or block"},
		{"neither approver nor block", map[string]any{"glob": "db/**"}, "give either approver or block"},
		{"approver who is not a member", map[string]any{"glob": "db/**", "approver": "00000000-0000-4000-8000-000000000000"}, "approver must be a member"},
		{"glob not a valid pattern", map[string]any{"glob": "src/[", "block": true}, "glob src/[ is not a valid pattern"},
		{"empty glob", map[string]any{"glob": "", "block": true}, "glob is required"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "reject-" + string(rune('a'+i))
			id := f.mustRegister(t, parleyBody(t, f.parley, name))["id"].(string)
			a := f.protect(t, id, tc.rule)
			if a.status != http.StatusBadRequest || a.message != tc.message {
				t.Fatalf("got %d %q, want 400 %q (body %s)", a.status, a.message, tc.message, a.body)
			}
			if stored := outpostPaths(f.protectedPaths(t, id)); len(stored) != 0 {
				t.Errorf("stored %+v, want no rule", stored)
			}
			if puts := f.parley.PolicyPuts(name); len(puts) != 0 {
				t.Errorf("the policy was written %d times", len(puts))
			}
		})
	}

	t.Run("a glob already protected", func(t *testing.T) {
		t.Parallel()
		id := f.mustRegister(t, parleyBody(t, f.parley, "reject-twice"))["id"].(string)
		first := f.mustProtect(t, id, map[string]any{"glob": "db/**", "block": true})
		a := f.protect(t, id, map[string]any{"glob": "db/**", "approver": f.memberID})
		if a.status != http.StatusConflict || a.message != "glob db/** is already protected" {
			t.Fatalf("got %d %q, want 409 %q (body %s)", a.status, a.message, "glob db/** is already protected", a.body)
		}
		if puts := f.parley.PolicyPuts("reject-twice"); len(puts) != 1 {
			t.Errorf("the policy was written %d times, want once", len(puts))
		}
		if stored := outpostPaths(f.protectedPaths(t, id)); !reflect.DeepEqual(stored, []protectedPath{first}) {
			t.Errorf("stored %+v, want only %+v", stored, first)
		}
	})
}

func TestUnprotect_RemovesOutpostsRule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.mustRegister(t, parleyBody(t, f.parley, "unprotect"))["id"].(string)
	db := f.mustProtect(t, id, map[string]any{"glob": "db/**", "approver": f.memberID})
	secrets := f.mustProtect(t, id, map[string]any{"glob": "secrets/**", "block": true})

	status, message, body := f.unprotect(t, id, "db/**")
	if status != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("got %d %q, want 204 with an empty body (body %s)", status, message, body)
	}
	if listed := outpostPaths(f.protectedPaths(t, id)); !reflect.DeepEqual(listed, []protectedPath{secrets}) {
		t.Errorf("the workspace lists %+v, want only %+v", listed, secrets)
	}
	names := ruleNames(f.parley.Policy("unprotect"))
	if slices.Contains(names, "outpost-"+db.ID) {
		t.Errorf("the hub's policy still holds outpost-%s: %v", db.ID, names)
	}
	if !slices.Contains(names, "outpost-"+secrets.ID) {
		t.Errorf("the hub's policy lost outpost-%s: %v", secrets.ID, names)
	}
}

func TestUnprotect_OnlyOutpostsRules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := parleyBody(t, f.parley, "hubrules")
	f.parley.SetPolicy("hubrules", fakeparley.Policy{
		Revision: 2,
		Default:  fakeparley.Requirement{Checks: outpostChecks, FreshChecks: true},
		Rules: []fakeparley.Rule{
			{Name: "legal", Paths: []string{"legal/**", "contracts/*.md"}, Require: fakeparley.Requirement{Block: true}},
		},
	})
	id := f.mustRegister(t, b)["id"].(string)

	status, message, body := f.unprotect(t, id, "legal/**")
	if status != http.StatusNotFound || message != "no Outpost rule protects legal/**" {
		t.Fatalf("got %d %q, want 404 %q (body %s)", status, message, "no Outpost rule protects legal/**", body)
	}
	if names := ruleNames(f.parley.Policy("hubrules")); !slices.Contains(names, "legal") {
		t.Errorf("the hub's policy lost legal: %v", names)
	}
	if puts := f.parley.PolicyPuts("hubrules"); len(puts) != 0 {
		t.Errorf("the policy was written %d times", len(puts))
	}

	before := len(requestsFor(f.parley, "hubrules"))
	want := []protectedPath{
		{ID: "hub:legal", Glob: "legal/**", Block: true, Origin: "hub", Rule: "legal"},
		{ID: "hub:legal", Glob: "contracts/*.md", Block: true, Origin: "hub", Rule: "legal"},
	}
	if listed := f.protectedPaths(t, id); !reflect.DeepEqual(listed, want) {
		t.Errorf("the workspace lists %+v, want %+v", listed, want)
	}
	if after := len(requestsFor(f.parley, "hubrules")); after != before {
		t.Errorf("reading the workspace called the hub %d times", after-before)
	}
}

func TestRegister_WarnsWithoutProtectedPaths(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const warning = "every change lands without a person: no path is protected"
	cases := []struct {
		name      string
		protected []any
		warnings  []string
	}{
		{"no protected field", nil, []string{warning}},
		{"a blocked path", []any{map[string]any{"glob": "db/**", "block": true}}, []string{}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "warn-" + string(rune('a'+i))
			b := parleyBody(t, f.parley, name)
			if tc.protected != nil {
				b["protected"] = tc.protected
			}
			r := f.register(t, b)
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d: %s", r.Status, r.Body)
			}
			var v struct {
				ID             string          `json:"id"`
				Warnings       []string        `json:"warnings"`
				ProtectedPaths []protectedPath `json:"protected_paths"`
			}
			r.JSON(t, &v)
			if v.Warnings == nil || !slices.Equal(v.Warnings, tc.warnings) {
				t.Errorf("warnings %q, want %q", v.Warnings, tc.warnings)
			}
			listed := outpostPaths(v.ProtectedPaths)
			if tc.protected == nil {
				if len(listed) != 0 {
					t.Errorf("protected_paths %+v, want none", listed)
				}
				return
			}
			if len(listed) != 1 || listed[0].Glob != "db/**" || !listed[0].Block || listed[0].ApproverID != nil || listed[0].ID == "" {
				t.Fatalf("protected_paths %+v, want the blocked rule for db/**", v.ProtectedPaths)
			}
			if got := outpostPaths(f.protectedPaths(t, v.ID)); !reflect.DeepEqual(got, listed) {
				t.Errorf("GET lists %+v, want %+v", got, listed)
			}
			rules := f.parley.Policy(name).Rules
			if len(rules) == 0 || rules[0].Name != "outpost-"+listed[0].ID {
				t.Errorf("the hub's rules are %v, want outpost-%s first", ruleNames(f.parley.Policy(name)), listed[0].ID)
			}
		})
	}
}

func TestRegister_RefusedRuleWriteStoresNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := fakeparley.New(t)
	b := parleyBody(t, p, "refused-rule")
	b["protected"] = []any{map[string]any{"glob": "db/**", "block": true}}
	p.SetError(fakeparley.RoutePutPolicy, http.StatusForbidden, "policy is read-only")

	r := f.register(t, b)
	wantError(t, r, http.StatusBadGateway, "hub answered 403: policy is read-only")
	if f.rows(t, "refused-rule") != 0 {
		t.Errorf("the workspace was stored")
	}
	if names := ruleNames(p.Policy("refused-rule")); len(names) != 0 {
		t.Errorf("the hub's policy holds the rules %v, want none", names)
	}
}

func TestUnprotect_RefusedStoreRestoresTheHubRule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.mustRegister(t, parleyBody(t, f.parley, "restore"))["id"].(string)
	db := f.mustProtect(t, id, map[string]any{"glob": "db/**", "block": true})

	// The Admin is demoted while the hub removes the rule, so the store
	// that follows is refused.
	f.parley.SetDelay(fakeparley.RoutePutPolicy, 400*time.Millisecond)
	go func() {
		time.Sleep(150 * time.Millisecond)
		if _, err := f.s.DB().SqlDB.Exec(`UPDATE users SET role = 'member' WHERE id = ?`, f.adminID); err != nil {
			t.Error(err)
		}
	}()
	status, message, _ := f.unprotect(t, id, "db/**")
	if status != http.StatusForbidden {
		t.Fatalf("got %d %q, want 403 once the caller is no longer an Admin", status, message)
	}
	if _, err := f.s.DB().SqlDB.Exec(`UPDATE users SET role = 'admin' WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if listed := outpostPaths(f.protectedPaths(t, id)); len(listed) != 1 || listed[0].ID != db.ID {
		t.Fatalf("the workspace lists %+v, want the rule kept", listed)
	}
	if names := ruleNames(f.parley.Policy("restore")); !slices.Contains(names, "outpost-"+db.ID) {
		t.Fatalf("the hub's policy lost outpost-%s although the rule is kept: %v", db.ID, names)
	}
}
