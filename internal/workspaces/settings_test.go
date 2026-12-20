package workspaces_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// change sends the settings body to the workspace ref with the credential.
func (f *fixture) change(t *testing.T, credential, ref string, body any) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPatch, "/api/v1/workspaces/"+ref, credential, body)
}

// mustChange changes the settings of the workspace ref with the Admin's key
// and returns the answered view, failing the test on anything but 200.
func (f *fixture) mustChange(t *testing.T, ref string, body any) map[string]any {
	t.Helper()
	r := f.change(t, f.adminKey, ref, body)
	if r.Status != http.StatusOK {
		t.Fatalf("changing %s with %v: status %d: %s", ref, body, r.Status, r.Body)
	}
	var v map[string]any
	r.JSON(t, &v)
	return v
}

// stored renders every stored workspace and protected path, one line per
// row and every column, so that any change to them shows.
func (f *fixture) stored(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, query := range []string{
		`SELECT * FROM outpost_workspaces ORDER BY id`,
		`SELECT * FROM outpost_protected_paths ORDER BY id`,
	} {
		rows, err := f.s.DB().SqlDB.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]sql.NullString, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			for i, v := range values {
				fmt.Fprintf(&b, "%s=%q ", cols[i], v.String)
			}
			b.WriteString("\n")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		b.WriteString("--\n")
	}
	return b.String()
}

// without is the view v without the keys.
func without(v map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for k, x := range v {
		out[k] = x
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

func TestSettings_Change(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b, _, _ := gitBody(t, "settings")
	id := f.mustRegister(t, b)["id"].(string)
	before := f.workspace(t, id)

	all := map[string]any{
		"models": map[string]any{
			"planner":     map[string]any{"model": "opus"},
			"implementer": map[string]any{"model": "sonnet", "provider": "anthropic"},
			"reviewer":    map[string]any{"model": "o3", "provider": "openai"},
		},
		"health_timeout_s": 120,
		"paused":           true,
	}
	answered := f.mustChange(t, id, all)
	got := f.workspace(t, id)
	if !reflect.DeepEqual(answered, got) {
		t.Fatalf("the PATCH answered\n%v\nbut GET shows\n%v", answered, got)
	}
	wantModels := map[string]any{
		"planner":     map[string]any{"model": "opus"},
		"implementer": map[string]any{"model": "sonnet", "provider": "anthropic"},
		"reviewer":    map[string]any{"model": "o3", "provider": "openai"},
	}
	if !reflect.DeepEqual(got["models"], wantModels) {
		t.Fatalf("models %v, want %v", got["models"], wantModels)
	}
	if got["health_timeout_s"] != float64(120) || got["paused"] != true {
		t.Fatalf("health_timeout_s %v and paused %v, want 120 and true", got["health_timeout_s"], got["paused"])
	}
	if a, b := without(got, "models", "health_timeout_s", "paused"), without(before, "models", "health_timeout_s", "paused"); !reflect.DeepEqual(a, b) {
		t.Fatalf("other fields changed:\nbefore %v\nafter  %v", b, a)
	}

	t.Run("bad bodies change nothing", func(t *testing.T) {
		long := func(n int) string { return strings.Repeat("m", n) }
		for _, tc := range []struct {
			name    string
			body    map[string]any
			message string
		}{
			{"role tester", map[string]any{"models": map[string]any{"tester": map[string]any{"model": "x"}}}, "unknown role tester"},
			{"empty model", map[string]any{"models": map[string]any{"planner": map[string]any{"model": ""}}}, "models.planner.model must be 1 to 128 characters"},
			{"model of 129 characters", map[string]any{"models": map[string]any{"implementer": map[string]any{"model": long(129)}}}, "models.implementer.model must be 1 to 128 characters"},
			{"empty provider", map[string]any{"models": map[string]any{"reviewer": map[string]any{"model": "x", "provider": ""}}}, "models.reviewer.provider must be 1 to 64 characters"},
			{"provider of 65 characters", map[string]any{"models": map[string]any{"planner": map[string]any{"model": "x", "provider": long(65)}}}, "models.planner.provider must be 1 to 64 characters"},
			{"health_timeout_s 0", map[string]any{"health_timeout_s": 0}, "health_timeout_s must be 1 to 3600"},
			{"health_timeout_s 3601", map[string]any{"health_timeout_s": 3601}, "health_timeout_s must be 1 to 3600"},
			{"empty image", map[string]any{"image": ""}, "image is required"},
			{"empty health_command", map[string]any{"health_command": ""}, "health_command is required"},
			{"paused not a boolean", map[string]any{"paused": "yes"}, "paused must be true or false"},
			{"a good field beside a bad one", map[string]any{"health_timeout_s": 60, "paused": false, "image": ""}, "image is required"},
			{"a good role beside a bad one", map[string]any{"models": map[string]any{"planner": map[string]any{"model": "y"}, "reviewer": map[string]any{"model": ""}}}, "models.reviewer.model must be 1 to 128 characters"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rows := f.stored(t)
				wantError(t, f.change(t, f.adminKey, id, tc.body), http.StatusBadRequest, tc.message)
				if after := f.stored(t); after != rows {
					t.Fatalf("the refused change changed the store:\nbefore %s\nafter  %s", rows, after)
				}
			})
		}
	})

	t.Run("the passing sides of the bounds", func(t *testing.T) {
		v := f.mustChange(t, id, map[string]any{
			"models":           map[string]any{"planner": map[string]any{"model": strings.Repeat("p", 128), "provider": strings.Repeat("q", 64)}},
			"health_timeout_s": 3600,
		})
		planner, _ := v["models"].(map[string]any)["planner"].(map[string]any)
		if planner["model"] != strings.Repeat("p", 128) || planner["provider"] != strings.Repeat("q", 64) || v["health_timeout_s"] != float64(3600) {
			t.Fatalf("planner %v and health_timeout_s %v after the change", planner, v["health_timeout_s"])
		}
	})

	t.Run("models merge role by role", func(t *testing.T) {
		start := f.workspace(t, id)["models"].(map[string]any)
		v := f.mustChange(t, id, map[string]any{"models": map[string]any{"reviewer": map[string]any{"model": "x"}}})
		want := map[string]any{"planner": start["planner"], "implementer": start["implementer"], "reviewer": map[string]any{"model": "x"}}
		if !reflect.DeepEqual(v["models"], want) {
			t.Fatalf("models %v after changing the reviewer, want %v", v["models"], want)
		}
		v = f.mustChange(t, id, map[string]any{"models": map[string]any{"planner": nil}})
		delete(want, "planner")
		if !reflect.DeepEqual(v["models"], want) {
			t.Fatalf("models %v after removing the planner, want %v", v["models"], want)
		}
		if got := f.workspace(t, id)["models"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("GET shows models %v, want %v", got, want)
		}
	})

	t.Run("health command and image, by name", func(t *testing.T) {
		v := f.mustChange(t, "settings", map[string]any{"health_command": "make test", "image": "registry.test/other:2", "paused": false})
		if v["id"] != id || v["health_command"] != "make test" || v["image"] != "registry.test/other:2" || v["paused"] != false {
			t.Fatalf("after the change: id %v, health_command %v, image %v, paused %v", v["id"], v["health_command"], v["image"], v["paused"])
		}
	})

	t.Run("an unknown workspace", func(t *testing.T) {
		wantError(t, f.change(t, f.adminKey, "nope", map[string]any{"paused": true}), http.StatusNotFound, "workspace not found")
	})
}

func TestAdminEndpoints_RefuseOthers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustRegister(t, parleyBody(t, f.parley, "guarded"))
	f.mustProtect(t, "guarded", map[string]any{"glob": "secrets/**", "block": true})
	newcomer := parleyBody(t, f.parley, "newcomer")

	_, memberKey := f.s.MakeMember(t, "max")
	_, outsiderKey := f.s.SignIn(t, "olga", "olga@example.com")
	callers := []struct {
		name       string
		credential string
		message    string
	}{
		{"a Member's key", memberKey, "forbidden"},
		{"a Member's PAT with workspaces:admin", f.s.CreatePAT(t, memberKey, "workspaces:admin"), "forbidden"},
		{"an Admin's PAT without workspaces:admin", f.s.CreatePAT(t, f.adminKey, servertest.ScopesBut("workspaces:admin")...), "insufficient permissions"},
		{"a non-member", outsiderKey, "not a member of the team"},
	}
	routes := []struct {
		name   string
		method string
		path   string
		body   any
		status int // the answer to an Admin
	}{
		{"register", http.MethodPost, "/api/v1/workspaces", newcomer, http.StatusCreated},
		{"change", http.MethodPatch, "/api/v1/workspaces/guarded", map[string]any{"paused": true, "health_timeout_s": 30}, http.StatusOK},
		{"recheck", http.MethodPost, "/api/v1/workspaces/guarded/recheck", nil, http.StatusOK},
		{"protect", http.MethodPost, "/api/v1/workspaces/guarded/protected", map[string]any{"glob": "docs/**", "block": true}, http.StatusCreated},
		{"unprotect", http.MethodDelete, "/api/v1/workspaces/guarded/protected?glob=" + url.QueryEscape("secrets/**"), nil, http.StatusNoContent},
	}

	for _, route := range routes {
		for _, caller := range callers {
			t.Run(route.name+" by "+caller.name, func(t *testing.T) {
				rows, calls, runs := f.stored(t), len(f.parley.Requests()), len(f.engine.Runs())
				r := f.s.Do(t, route.method, route.path, caller.credential, route.body)
				wantError(t, r, http.StatusForbidden, caller.message)
				if after := f.stored(t); after != rows {
					t.Errorf("the refused call changed the store:\nbefore %s\nafter  %s", rows, after)
				}
				if reqs := f.parley.Requests()[calls:]; len(reqs) != 0 {
					t.Errorf("the refused call called the hub: %v", routesOf(reqs))
				}
				if n := len(f.engine.Runs()) - runs; n != 0 {
					t.Errorf("the refused call ran %d containers", n)
				}
			})
		}
	}

	// An Admin's PAT needs workspaces:admin, not team:admin.
	adminPAT := f.s.CreatePAT(t, f.adminKey, servertest.ScopesBut("team:admin")...)
	for _, route := range routes {
		t.Run(route.name+" by an Admin's PAT without team:admin", func(t *testing.T) {
			r := f.s.Do(t, route.method, route.path, adminPAT, route.body)
			if r.Status != route.status {
				t.Fatalf("status %d, want %d: %s", r.Status, route.status, r.Body)
			}
		})
	}
	v := f.workspace(t, "guarded")
	if v["paused"] != true || v["health_timeout_s"] != float64(30) {
		t.Fatalf("after the Admin's change: paused %v, health_timeout_s %v, want true and 30", v["paused"], v["health_timeout_s"])
	}
	if f.rows(t, "newcomer") != 1 {
		t.Fatalf("the Admin's registration stored no workspace newcomer")
	}
}
