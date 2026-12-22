package workspaces_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

const (
	weakReason     = "branch protection does not require Outpost's checks"
	acceptedReason = "an Admin accepted the weak policy"
	lacksChecks    = "check policy failed: the policy does not require outpost-gate, outpost-review, outpost-release; register with adopt_policy"
	weakAction     = "workspace.accept_weak_policy"
)

func TestGuarantee_PerHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cases := []struct {
		name  string
		body  func(t *testing.T) map[string]any
		guard string
	}{
		{"parley", func(t *testing.T) map[string]any { return parleyBody(t, f.parley, "g-parley") }, "nobody can bypass the policy"},
		{"github", func(t *testing.T) map[string]any {
			b, _ := githubBody(t, f.github, "g-github")
			return b
		}, "people with admin rights can bypass it"},
		{"git", func(t *testing.T) map[string]any {
			b, _, _ := gitBody(t, "g-git")
			return b
		}, "anyone with push rights can bypass it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if v := f.mustRegister(t, tc.body(t)); v["guarantee"] != tc.guard {
				t.Fatalf("guarantee %q, want %q", v["guarantee"], tc.guard)
			}
		})
	}
}

func TestAdoptPolicy_Parley(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := parleyBody(t, f.parley, "adopt")
	f.parley.SetPolicy("adopt", fakeparley.Policy{
		Revision: 4,
		Default:  fakeparley.Requirement{Checks: []string{"ci"}},
		Rules: []fakeparley.Rule{
			{Name: "docs", Paths: []string{"docs/**"}, Require: fakeparley.Requirement{Checks: []string{"lint"}}},
			{Name: "vendor", Paths: []string{"vendor/**"}, Require: fakeparley.Requirement{Block: true}},
		},
	})
	before := f.parley.Policy("adopt")
	b["adopt_policy"] = true
	f.mustRegister(t, b)

	puts := f.parley.PolicyPuts("adopt")
	if len(puts) != 1 || puts[0].IfMatch != "4" {
		t.Fatalf("policy PUTs %+v, want one with If-Match 4", puts)
	}
	var doc fakeparley.Policy
	if err := json.Unmarshal(puts[0].Body, &doc); err != nil {
		t.Fatal(err)
	}
	want := func(old ...string) []string { return append(old, outpostChecks...) }
	if !slices.Equal(doc.Default.Checks, want("ci")) || !doc.Default.FreshChecks {
		t.Errorf("default written as %+v, want ci and Outpost's checks with fresh_checks", doc.Default)
	}
	var docs, vendor *fakeparley.Rule
	for i := range doc.Rules {
		switch doc.Rules[i].Name {
		case "docs":
			docs = &doc.Rules[i]
		case "vendor":
			vendor = &doc.Rules[i]
		}
	}
	if docs == nil || !slices.Equal(docs.Require.Checks, want("lint")) || !docs.Require.FreshChecks {
		t.Errorf("rule docs written as %+v, want lint and Outpost's checks with fresh_checks", docs)
	}
	if vendor == nil || !reflect.DeepEqual(*vendor, before.Rules[1]) {
		t.Errorf("rule vendor written as %+v, want it unchanged: %+v", vendor, before.Rules[1])
	}
}

func TestPolicyCheck_ParleyWithoutAdopt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	three := fakeparley.Requirement{Checks: outpostChecks}
	cases := []struct {
		name   string
		policy fakeparley.Policy
		status int
	}{
		{"default requires ci", fakeparley.Policy{Revision: 3, Default: fakeparley.Requirement{Checks: []string{"ci"}}}, http.StatusBadRequest},
		{"a non-blocking rule requires lint", fakeparley.Policy{Revision: 3, Default: three, Rules: []fakeparley.Rule{
			{Name: "docs", Paths: []string{"docs/**"}, Require: fakeparley.Requirement{Checks: []string{"lint"}}},
		}}, http.StatusBadRequest},
		{"only a blocking rule lacks the checks", fakeparley.Policy{Revision: 3, Default: three, Rules: []fakeparley.Rule{
			{Name: "docs", Paths: []string{"docs/**"}, Require: three},
			{Name: "vendor", Paths: []string{"vendor/**"}, Require: fakeparley.Requirement{Block: true}},
		}}, http.StatusCreated},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "noadopt-" + string(rune('a'+i))
			b := parleyBody(t, f.parley, name)
			f.parley.SetPolicy(name, tc.policy)
			r := f.register(t, b)
			if tc.status == http.StatusCreated {
				if r.Status != http.StatusCreated {
					t.Fatalf("status %d: %s", r.Status, r.Body)
				}
				return
			}
			wantError(t, r, http.StatusBadRequest, lacksChecks)
			if puts := f.parley.PolicyPuts(name); len(puts) != 0 {
				t.Errorf("the policy was written %d times", len(puts))
			}
			if f.rows(t, name) != 0 {
				t.Errorf("the workspace was stored")
			}
		})
	}
}

func TestWeakPolicy_GitHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	appID := int64(1)
	cases := []struct {
		name       string
		protect    func(full string)
		acceptWeak bool
		allowed    bool
		weak       bool
		reason     string
		audited    bool
	}{
		{"protection requires ci", func(full string) {
			f.github.SetProtection(full, "main", &fakegithub.Protection{Contexts: []string{"ci"}})
		}, false, false, false, weakReason, false},
		{"protection requires ci, weak policy accepted", func(full string) {
			f.github.SetProtection(full, "main", &fakegithub.Protection{Contexts: []string{"ci"}})
		}, true, true, true, acceptedReason, true},
		{"protection requires the checks", func(full string) {
			f.github.SetProtection(full, "main", &fakegithub.Protection{Contexts: outpostChecks})
		}, false, true, false, "", false},
		{"main is not protected", func(full string) {
			f.github.SetProtection(full, "main", nil)
		}, false, false, false, weakReason, false},
		{"the checks in both contexts and checks", func(full string) {
			f.github.SetProtection(full, "main", &fakegithub.Protection{
				Strict:   true,
				Contexts: []string{"outpost-gate"},
				Checks:   []fakegithub.Check{{Context: "outpost-review", AppID: &appID}, {Context: "outpost-release", AppID: nil}},
			})
		}, false, true, false, "", false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "weak-" + string(rune('a'+i))
			b, _ := githubBody(t, f.github, name)
			tc.protect("acme/" + name)
			if tc.acceptWeak {
				b["accept_weak_policy"] = true
			}
			v := f.mustRegister(t, b)
			if v["items_allowed"] != tc.allowed || v["weak_policy"] != tc.weak || v["items_reason"] != tc.reason {
				t.Errorf("items_allowed %v, weak_policy %v, items_reason %q, want %v, %v, %q",
					v["items_allowed"], v["weak_policy"], v["items_reason"], tc.allowed, tc.weak, tc.reason)
			}
			// The checks stay required while the protection lacks them.
			required := outpostChecks
			if tc.allowed && !tc.weak {
				required = []string{}
			}
			if got := strs(t, v["required_checks"]); !slices.Equal(got, required) {
				t.Errorf("required_checks %v, want %v", got, required)
			}
			id := v["id"].(string)
			err := workspaces.AllowItems(context.Background(), f.s.DB().SqlDB, id)
			if tc.allowed && err != nil {
				t.Errorf("AllowItems: %v, want nil", err)
			}
			if !tc.allowed && (err == nil || err.Error() != weakReason) {
				t.Errorf("AllowItems: %v, want %q", err, weakReason)
			}
			var audited []auditEntry
			for _, e := range f.auditOf(t, id) {
				if e.Action == weakAction {
					audited = append(audited, e)
				}
			}
			if !tc.audited {
				if len(audited) != 0 {
					t.Errorf("audited %+v, want no entry", audited)
				}
				return
			}
			if len(audited) != 1 {
				t.Fatalf("%d audit entries %s, want 1", len(audited), weakAction)
			}
			e := audited[0]
			if e.Subject.Kind != "workspace" || e.Subject.ID != id || e.Actor.Kind != "member" || e.Actor.ID != f.adminID {
				t.Errorf("audit entry %+v, want subject workspace %s and the Admin %s", e, id, f.adminID)
			}
		})
	}
}

func TestPolicy_PlainGit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	t.Run("a git workspace accepts work items", func(t *testing.T) {
		t.Parallel()
		b, _, _ := gitBody(t, "plain")
		v := f.mustRegister(t, b)
		if v["items_allowed"] != true || v["weak_policy"] != false {
			t.Errorf("items_allowed %v, weak_policy %v, want true, false", v["items_allowed"], v["weak_policy"])
		}
		if got := strs(t, v["required_checks"]); len(got) != 0 {
			t.Errorf("required_checks %v, want []", got)
		}
	})

	refusals := []struct {
		name    string
		body    func(t *testing.T, name string) map[string]any
		flag    string
		message string
	}{
		{"adopt_policy on git", func(t *testing.T, name string) map[string]any {
			b, _, _ := gitBody(t, name)
			return b
		}, "adopt_policy", "adopt_policy applies to parley"},
		{"adopt_policy on github", func(t *testing.T, name string) map[string]any {
			b, _ := githubBody(t, f.github, name)
			return b
		}, "adopt_policy", "adopt_policy applies to parley"},
		{"accept_weak_policy on git", func(t *testing.T, name string) map[string]any {
			b, _, _ := gitBody(t, name)
			return b
		}, "accept_weak_policy", "accept_weak_policy applies to github and gitlab"},
		{"accept_weak_policy on parley", func(t *testing.T, name string) map[string]any {
			return parleyBody(t, f.parley, name)
		}, "accept_weak_policy", "accept_weak_policy applies to github and gitlab"},
	}
	for i, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "flag-" + string(rune('a'+i))
			b := tc.body(t, name)
			b[tc.flag] = true
			wantError(t, f.register(t, b), http.StatusBadRequest, tc.message)
			if f.rows(t, name) != 0 || len(f.runs(imageOf(name))) != 0 {
				t.Errorf("a refused registration stored the workspace or ran a container")
			}
		})
	}

	t.Run("accept_weak_policy on github that requires the checks", func(t *testing.T) {
		t.Parallel()
		b, _ := githubBody(t, f.github, "strong")
		b["accept_weak_policy"] = true
		v := f.mustRegister(t, b)
		if v["weak_policy"] != false || v["items_allowed"] != true || v["items_reason"] != "" {
			t.Errorf("weak_policy %v, items_allowed %v, items_reason %q, want false, true, \"\"", v["weak_policy"], v["items_allowed"], v["items_reason"])
		}
		for _, e := range f.auditOf(t, v["id"].(string)) {
			if e.Action == weakAction {
				t.Errorf("audited %+v for a policy that requires the checks", e)
			}
		}
	})
}

func TestWeakPolicy_GitHubProtectionUnreadable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	t.Run("a refusal is the reason work items wait", func(t *testing.T) {
		b, _ := githubBody(t, f.github, "forbidden")
		g := fakegithub.New(t)
		g.AddRepo(t, "acme/forbidden")
		g.SetError(fakegithub.RouteRequiredChecks, http.StatusForbidden, "Resource not accessible by integration")
		b["hub_url"], b["credential"] = g.URL(), g.Token()
		v := f.mustRegister(t, b)
		want := "branch protection could not be read: hub answered 403: Resource not accessible by integration"
		if v["items_allowed"] != false || v["items_reason"] != want {
			t.Fatalf("items_allowed %v, items_reason %q, want false with %q", v["items_allowed"], v["items_reason"], want)
		}
	})
	t.Run("a hub that cannot answer stores nothing", func(t *testing.T) {
		b, _ := githubBody(t, f.github, "broken")
		g := fakegithub.New(t)
		g.AddRepo(t, "acme/broken")
		g.SetError(fakegithub.RouteRequiredChecks, http.StatusBadGateway, "Server Error")
		b["hub_url"], b["credential"] = g.URL(), g.Token()
		r := f.register(t, b)
		if r.Status != http.StatusServiceUnavailable || !strings.HasPrefix(r.ErrorMessage(), "hub "+g.URL()+" unreachable: ") {
			t.Fatalf("got %d %q, want 503 naming the hub", r.Status, r.ErrorMessage())
		}
		if f.rows(t, "broken") != 0 {
			t.Fatal("a registration whose protection could not be read stored the workspace")
		}
	})
}
