package workspaces_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/testutil/fakegithub"
	"github.com/agent-fox-dev/outpost/internal/testutil/fakeparley"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// viewFields are the fields of a workspace as the API answers it.
var viewFields = []string{
	"allowed_hosts", "capabilities", "default_branch", "guarantee", "health_command", "health_timeout_s", "hub", "hub_url",
	"id", "image", "items_allowed", "items_reason", "models", "name", "paused", "protected_paths", "repo",
	"required_checks", "spec", "state", "state_reason", "warnings", "weak_policy",
}

func TestRegister_StoresAWorkspacePerHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	type registration struct {
		body       map[string]any
		credential string // the credential sent, "" for none
		cloneURL   string
		hubURL     string
		guarantee  string
		required   []string
		header     string // the Authorization header git is given, "" for none
	}
	basic := func(user, credential string) string {
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+credential))
	}
	cases := []struct {
		name  string
		build func(t *testing.T) registration
	}{
		{"parley", func(t *testing.T) registration {
			b := parleyBody(t, f.parley, "web-parley")
			return registration{b, f.parley.Token(), f.parley.GitURL("web-parley"), f.parley.URL(),
				"nobody can bypass the policy", outpostChecks, basic("x", f.parley.Token())}
		}},
		{"github", func(t *testing.T) registration {
			b, _ := githubBody(t, f.github, "web-github")
			return registration{b, f.github.Token(), f.github.CloneURL("acme/web-github"), f.github.URL(),
				"people with admin rights can bypass it", []string{}, basic("x-access-token", f.github.Token())}
		}},
		{"git without a credential", func(t *testing.T) registration {
			b, _, srv := gitBody(t, "web-git")
			return registration{b, "", srv.RepoURL(), "", "anyone with push rights can bypass it", []string{}, ""}
		}},
		{"git with a credential and the default user", func(t *testing.T) registration {
			b, _, srv := gitBody(t, "web-git-cred", gitrepo.WithCredential("git", "git-pw-1"))
			b["credential"] = "git-pw-1"
			return registration{b, "git-pw-1", srv.RepoURL(), "", "anyone with push rights can bypass it", []string{}, basic("git", "git-pw-1")}
		}},
		{"git with a credential_user", func(t *testing.T) registration {
			b, _, srv := gitBody(t, "web-git-user", gitrepo.WithCredential("deploy", "git-pw-2"))
			b["credential"] = "git-pw-2"
			b["credential_user"] = "deploy"
			return registration{b, "git-pw-2", srv.RepoURL(), "", "anyone with push rights can bypass it", []string{}, basic("deploy", "git-pw-2")}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := tc.build(t)
			name := reg.body["name"].(string)
			r := f.register(t, reg.body)
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d: %s", r.Status, r.Body)
			}
			var v map[string]any
			r.JSON(t, &v)

			if got := slices.Sorted(maps.Keys(v)); !slices.Equal(got, viewFields) {
				t.Fatalf("fields %v, want %v", got, viewFields)
			}
			if id, _ := v["id"].(string); id == "" {
				t.Fatalf("no id in %s", r.Body)
			}
			want := map[string]any{
				"name": name, "hub": reg.body["hub"], "repo": reg.body["repo"], "hub_url": reg.hubURL,
				"default_branch": "main", "health_command": "test -f README.md", "health_timeout_s": 600.0,
				"image": imageOf(name), "state": "green", "state_reason": "", "guarantee": reg.guarantee,
				"items_allowed": true, "items_reason": "", "weak_policy": false, "paused": false,
			}
			for k, w := range want {
				if v[k] != w {
					t.Errorf("%s = %#v, want %#v", k, v[k], w)
				}
			}
			if got := strs(t, v["required_checks"]); !slices.Equal(got, reg.required) {
				t.Errorf("required_checks %v, want %v", got, reg.required)
			}
			caps, _ := v["capabilities"].(map[string]any)
			for _, c := range []string{"issues", "ci", "forks"} {
				if _, ok := caps[c].(map[string]any); !ok {
					t.Errorf("capabilities lack %s: %v", c, v["capabilities"])
				}
			}
			if pp, ok := v["protected_paths"].([]any); !ok || len(pp) != 0 {
				t.Errorf("protected_paths %#v, want []", v["protected_paths"])
			}
			if m, ok := v["models"].(map[string]any); !ok || len(m) != 0 {
				t.Errorf("models %#v, want {}", v["models"])
			}
			if _, ok := v["warnings"].([]any); !ok {
				t.Errorf("warnings %#v, want an array", v["warnings"])
			}

			// The credential is stored sealed and never answered.
			stored := f.storedCredential(t, name)
			if reg.credential == "" {
				if len(stored) != 0 {
					t.Errorf("a workspace without a credential stored %q", stored)
				}
			} else {
				if strings.Contains(string(r.Body), reg.credential) || strings.Contains(string(r.Body), reg.header) {
					t.Errorf("the answer holds the credential: %s", r.Body)
				}
				if bytes.Contains(stored, []byte(reg.credential)) {
					t.Errorf("the credential column holds the credential in the clear")
				}
				opened, err := f.s.Vault().Open(stored)
				if err != nil || string(opened) != reg.credential {
					t.Errorf("the stored credential opens to %q (%v), want the credential", opened, err)
				}
			}

			// The clone container alone gets the credential; the health
			// container runs on the clone without it.
			runs := f.runs(imageOf(name))
			if len(runs) != 2 {
				t.Fatalf("the engine ran %d containers of the image, want the clone and the health command: %+v", len(runs), runs)
			}
			clone, health := runs[0], runs[1]
			// The clone is a full one, of the branch's head, which it
			// prints.
			wantClone := []string{"main", reg.cloneURL, "/workspace", ""}
			if len(clone.Cmd) != 7 || clone.Cmd[0] != "sh" || clone.Cmd[1] != "-c" ||
				!strings.Contains(clone.Cmd[2], `git clone --quiet --branch "$0" -- "$1" "$2"`) ||
				!strings.Contains(clone.Cmd[2], "rev-parse HEAD") || !slices.Equal(clone.Cmd[3:], wantClone) {
				t.Errorf("clone command %q, want a script cloning %q", clone.Cmd, wantClone)
			}
			if reg.header == "" {
				for k := range clone.Env {
					if strings.HasPrefix(k, "GIT_CONFIG_") {
						t.Errorf("a clone without a credential got %s", k)
					}
				}
			} else {
				wantEnv := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": reg.header}
				for k, w := range wantEnv {
					if clone.Env[k] != w {
						t.Errorf("clone env %s = %q, want %q", k, clone.Env[k], w)
					}
				}
			}
			if !slices.Equal(health.Cmd, []string{"sh", "-c", "test -f README.md"}) || health.Workdir != "/workspace" {
				t.Errorf("health run %q in %q, want sh -c 'test -f README.md' in /workspace", health.Cmd, health.Workdir)
			}
			for k, val := range health.Env {
				if strings.HasPrefix(k, "GIT_CONFIG_") ||
					(reg.credential != "" && strings.Contains(val, reg.credential)) ||
					(reg.header != "" && strings.Contains(val, reg.header)) {
					t.Errorf("the health container's environment holds %s=%q", k, val)
				}
			}
			if !maps.Equal(clone.Volumes, health.Volumes) || len(clone.Volumes) != 1 || slices.Collect(maps.Values(clone.Volumes))[0] != "/workspace" {
				t.Errorf("volumes clone %v, health %v, want one volume at /workspace for both", clone.Volumes, health.Volumes)
			}
			for vol := range clone.Volumes {
				if slices.Contains(f.engine.Volumes(), vol) {
					t.Errorf("the volume %s was not removed", vol)
				}
			}
		})
	}
}

func TestRegister_RejectsBadFields(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Each case builds its body on a hub that records requests, so that no
	// call can go unseen.
	parley := func(t *testing.T, name string, change func(map[string]any)) map[string]any {
		b := parleyBody(t, f.parley, name)
		change(b)
		return b
	}
	github := func(t *testing.T, name string, change func(map[string]any)) map[string]any {
		b, _ := githubBody(t, f.github, name)
		change(b)
		return b
	}
	cases := []struct {
		name    string
		slug    string // the workspace slug on the hub
		onHub   string // parley or github
		change  func(map[string]any)
		message string
	}{
		{"name with a capital", "bad-name-1", "parley", func(b map[string]any) { b["name"] = "Web" }, "name must match ^[a-z0-9][a-z0-9-]{0,62}$"},
		{"empty name", "bad-name-2", "parley", func(b map[string]any) { b["name"] = "" }, "name must match ^[a-z0-9][a-z0-9-]{0,62}$"},
		{"name starting with a dash", "bad-name-3", "parley", func(b map[string]any) { b["name"] = "-web" }, "name must match ^[a-z0-9][a-z0-9-]{0,62}$"},
		{"name of 64 characters", "bad-name-4", "parley", func(b map[string]any) { b["name"] = strings.Repeat("a", 64) }, "name must match ^[a-z0-9][a-z0-9-]{0,62}$"},
		{"hub gitlab", "bad-hub-1", "parley", func(b map[string]any) { b["hub"] = "gitlab" }, "hub must be parley, github or git"},
		{"hub svn", "bad-hub-2", "parley", func(b map[string]any) { b["hub"] = "svn" }, "hub must be parley, github or git"},
		{"empty repo", "bad-repo", "parley", func(b map[string]any) { b["repo"] = "" }, "repo is required"},
		{"empty default_branch", "bad-branch", "parley", func(b map[string]any) { b["default_branch"] = "" }, "default_branch is required"},
		{"empty health_command", "bad-health", "parley", func(b map[string]any) { b["health_command"] = "" }, "health_command is required"},
		{"health_timeout_s 0", "bad-timeout-1", "parley", func(b map[string]any) { b["health_timeout_s"] = 0 }, "health_timeout_s must be 1 to 3600"},
		{"health_timeout_s 3601", "bad-timeout-2", "parley", func(b map[string]any) { b["health_timeout_s"] = 3601 }, "health_timeout_s must be 1 to 3600"},
		{"empty image", "bad-image", "parley", func(b map[string]any) { b["image"] = "" }, "image is required"},
		{"parley without hub_url", "bad-hub-url", "parley", func(b map[string]any) { delete(b, "hub_url") }, "hub_url is required for parley"},
		{"parley without credential", "bad-cred-1", "parley", func(b map[string]any) { delete(b, "credential") }, "credential is required for parley"},
		{"github without credential", "bad-cred-2", "github", func(b map[string]any) { delete(b, "credential") }, "credential is required for github"},
		{"an invalid protected glob", "bad-protect-1", "parley", func(b map[string]any) {
			b["protected"] = []any{map[string]any{"glob": "src/[", "block": true}}
		}, "protected[0]: glob src/[ is not a valid pattern"},
		{"a protected glob without approver or block", "bad-protect-2", "parley", func(b map[string]any) {
			b["protected"] = []any{map[string]any{"glob": "a/**"}}
		}, "protected[0]: give either approver or block"},
		{"credential_user on github", "bad-cred-user", "github", func(b map[string]any) { b["credential_user"] = "deploy" }, "credential_user applies to git"},
		{"a hub_url holding a credential", "bad-hub-url-userinfo", "parley", func(b map[string]any) {
			b["hub_url"] = strings.Replace(b["hub_url"].(string), "http://", "http://x:secret@", 1)
		}, "hub_url must not hold a credential; send it as credential"},
		{"a model for an unknown role", "bad-models-1", "parley", func(b map[string]any) {
			b["models"] = map[string]any{"tester": map[string]any{"model": "m"}, "planner": map[string]any{"model": "m"}}
		}, "unknown role tester"},
		{"an empty model", "bad-models-2", "parley", func(b map[string]any) {
			b["models"] = map[string]any{"planner": map[string]any{"model": ""}}
		}, "models.planner.model must be 1 to 128 characters"},
		{"an empty provider", "bad-models-3", "parley", func(b map[string]any) {
			b["models"] = map[string]any{"reviewer": map[string]any{"model": "m", "provider": ""}}
		}, "models.reviewer.provider must be 1 to 64 characters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var b map[string]any
			if tc.onHub == "github" {
				b = github(t, tc.slug, tc.change)
			} else {
				b = parley(t, tc.slug, tc.change)
			}
			wantError(t, f.register(t, b), http.StatusBadRequest, tc.message)
			name, _ := b["name"].(string)
			if f.rows(t, name) != 0 || f.rows(t, tc.slug) != 0 {
				t.Errorf("a refused registration stored a workspace")
			}
			// No case of this test calls a hub, so any request is one.
			if reqs := f.parley.Requests(); len(reqs) != 0 {
				t.Errorf("the Parley hub was called: %v", routesOf(reqs))
			}
			if reqs := f.github.Requests(); len(reqs) != 0 {
				t.Errorf("the GitHub API was called %d times", len(reqs))
			}
			if runs := f.runs(imageOf(tc.slug)); len(runs) != 0 {
				t.Errorf("the engine ran %d containers", len(runs))
			}
		})
	}

	t.Run("hub_url on a git workspace", func(t *testing.T) {
		t.Parallel()
		silent := gitrepo.SilentListener(t, "127.0.0.1:0")
		b := baseBody("bad-git-hub-url", "git", silent.URL()+"/repo.git")
		b["hub_url"] = "http://hub.example"
		wantError(t, f.register(t, b), http.StatusBadRequest, "hub_url applies to parley and github")
		if silent.Connections() != 0 || len(f.runs(imageOf("bad-git-hub-url"))) != 0 || f.rows(t, "bad-git-hub-url") != 0 {
			t.Errorf("a refused registration called the hub or the engine, or stored the workspace")
		}
	})

	// Not parallel: it runs before the parallel cases, so the whole
	// database, the hubs and the engine are its to observe.
	t.Run("a body that is not JSON", func(t *testing.T) {
		r := f.s.DoRaw(t, http.MethodPost, "/api/v1/workspaces", f.adminKey, []byte("not json"))
		wantError(t, r, http.StatusBadRequest, "body must be a JSON object")
		var n int
		if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_workspaces`).Scan(&n); err != nil || n != 0 {
			t.Errorf("a refused registration stored %d workspaces (%v)", n, err)
		}
		if len(f.parley.Requests()) != 0 || len(f.github.Requests()) != 0 || len(f.engine.Runs()) != 0 {
			t.Errorf("a refused registration called a hub or the engine")
		}
	})

	t.Run("a git repo URL holding a credential", func(t *testing.T) {
		t.Parallel()
		silent := gitrepo.SilentListener(t, "127.0.0.1:0")
		b := baseBody("bad-git-userinfo", "git", "http://x:secret@"+silent.Addr+"/repo.git")
		wantError(t, f.register(t, b), http.StatusBadRequest, "repo must not hold a credential; send it as credential")
		if silent.Connections() != 0 || len(f.runs(imageOf("bad-git-userinfo"))) != 0 || f.rows(t, "bad-git-userinfo") != 0 {
			t.Errorf("a refused registration called the hub or the engine, or stored the workspace")
		}
	})

	// The passing sides of the bounds.
	for i, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"a name of 63 characters", func(b map[string]any) { b["name"] = strings.Repeat("b", 63) }},
		{"health_timeout_s 1", func(b map[string]any) { b["health_timeout_s"] = 1 }},
		{"health_timeout_s 3600", func(b map[string]any) { b["health_timeout_s"] = 3600 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, _, _ := gitBody(t, "bound-"+strconv.Itoa(i))
			tc.change(b)
			v := f.mustRegister(t, b)
			if v["name"] != b["name"] {
				t.Fatalf("registered %v, want %v", v["name"], b["name"])
			}
		})
	}
}

func TestRegister_RefusesADuplicateName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first, _, _ := gitBody(t, "web")
	f.mustRegister(t, first)

	second, _, _ := gitBody(t, "web")
	second["image"] = imageOf("web-again")
	wantError(t, f.register(t, second), http.StatusConflict, "workspace web exists")
	if n := f.rows(t, "web"); n != 1 {
		t.Fatalf("%d workspaces named web, want 1", n)
	}
	if runs := f.runs(imageOf("web-again")); len(runs) != 0 {
		t.Fatalf("the refused registration ran %d containers", len(runs))
	}
}

func TestRegister_StopsAtTheFirstFailingCheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	type outcome struct {
		body map[string]any
		// parley is the Parley hub the workspace is on, nil for another.
		parley *fakeparley.Hub
	}
	const health = "check health failed: exit code 3\n11\n12\n13\n14\n15\n16\n17\n18\n19\n20\n21\n22\n23\n24\n25\n26\n27\n28\n29\n30"
	cases := []struct {
		name   string
		build  func(t *testing.T, name string) outcome
		check  string // the failing check
		want   string
		prefix bool // want is a prefix of the message
	}{
		{"github refuses the credential", func(t *testing.T, name string) outcome {
			b, _ := githubBody(t, fakegithub.New(t), name)
			b["credential"] = "ghp_wrong"
			return outcome{b, nil}
		}, "reachable", "check reachable failed: hub answered 401: Bad credentials", false},
		{"parley refuses the credential", func(t *testing.T, name string) outcome {
			p := fakeparley.New(t)
			b := parleyBody(t, p, name)
			p.SetError(fakeparley.RouteWorkspace, http.StatusUnauthorized, "bad token")
			return outcome{b, p}
		}, "reachable", "check reachable failed: hub answered 401: bad token", false},
		{"git answers 404", func(t *testing.T, name string) outcome {
			b, _, srv := gitBody(t, name)
			b["repo"] = srv.URL() + "/missing.git"
			return outcome{b, nil}
		}, "reachable", "check reachable failed: git ls-remote exited 128: ", true},
		{"main missing on parley", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			f.parley.SetSync(name, fakeparley.SyncBranch{Name: "develop", Result: "up_to_date"})
			return outcome{b, f.parley}
		}, "default_branch", "check default_branch failed: branch main not found", false},
		{"main missing on github", func(t *testing.T, name string) outcome {
			b, repo := githubBody(t, f.github, name)
			repo.Commit(t, "develop", map[string]string{"a.txt": "a"}, "develop")
			repo.DeleteBranch(t, "main")
			return outcome{b, nil}
		}, "default_branch", "check default_branch failed: branch main not found", false},
		{"main missing on git", func(t *testing.T, name string) outcome {
			b, repo, _ := gitBody(t, name)
			repo.Commit(t, "develop", map[string]string{"a.txt": "a"}, "develop")
			repo.DeleteBranch(t, "main")
			return outcome{b, nil}
		}, "default_branch", "check default_branch failed: branch main not found", false},
		{"parley main has a name conflict", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			f.parley.SetSync(name, fakeparley.SyncBranch{Name: "main", Result: "name_conflict"})
			return outcome{b, f.parley}
		}, "default_branch", "check default_branch failed: main has a name conflict on the hub", false},
		{"parley main diverged", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			f.parley.SetSync(name, fakeparley.SyncBranch{Name: "main", Result: "diverged"})
			return outcome{b, f.parley}
		}, "default_branch", "check default_branch failed: main diverged from origin", false},
		{"the health command fails", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			b["health_command"] = "seq 1 30; exit 3"
			return outcome{b, f.parley}
		}, "health", health, false},
		{"the image lacks git", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			f.engine.SetLacksGit(imageOf(name))
			return outcome{b, f.parley}
		}, "health", "check health failed: clone: exit code 127", true},
		{"the parley policy lacks the checks", func(t *testing.T, name string) outcome {
			b := parleyBody(t, f.parley, name)
			f.parley.SetPolicy(name, fakeparley.Policy{Revision: 2, Default: fakeparley.Requirement{Checks: []string{"ci"}}})
			return outcome{b, f.parley}
		}, "policy", "check policy failed: ", true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("fails-%d", i)
			o := tc.build(t, name)
			r := f.register(t, o.body)
			msg := r.ErrorMessage()
			if r.Status != http.StatusBadRequest || (tc.prefix && !strings.HasPrefix(msg, tc.want)) || (!tc.prefix && msg != tc.want) {
				t.Fatalf("got %d %q, want 400 %q (prefix %v)", r.Status, msg, tc.want, tc.prefix)
			}
			if f.rows(t, name) != 0 {
				t.Errorf("a registration that failed a check stored the workspace")
			}
			runs := f.runs(imageOf(name))
			switch tc.check {
			case "reachable", "default_branch":
				if len(runs) != 0 {
					t.Errorf("the engine ran %d containers after %s failed", len(runs), tc.check)
				}
			case "health":
				for _, run := range runs {
					for vol := range run.Volumes {
						if slices.Contains(f.engine.Volumes(), vol) {
							t.Errorf("the volume %s was not removed", vol)
						}
					}
				}
			}
			if o.parley != nil {
				reqs := requestsFor(o.parley, name)
				if tc.check == "reachable" && hasRoute(reqs, fakeparley.RouteSync) {
					t.Errorf("the hub was synced after reachable failed: %v", routesOf(reqs))
				}
				if (tc.check == "reachable" || tc.check == "default_branch" || tc.check == "health") &&
					(hasRoute(reqs, fakeparley.RoutePolicy) || hasRoute(reqs, fakeparley.RoutePutPolicy)) {
					t.Errorf("the policy was read after %s failed: %v", tc.check, routesOf(reqs))
				}
			}
		})
	}
}

// TestRegister_HealthTimeout does not run in parallel: it bounds how long a
// killed health command takes to answer, which the load of the other tests
// would stretch.
func TestRegister_HealthTimeout(t *testing.T) {
	f := newFixture(t)
	// The subtests share the engine's count of running processes, so they
	// run one after the other.
	t.Run("a command past its timeout fails", func(t *testing.T) {
		// The hub is slow, so the clone before the health command takes
		// time of its own, which the health timeout does not govern.
		b, _, _ := gitBody(t, "slow", gitrepo.WithLatency(300*time.Millisecond))
		b["health_command"] = "sleep 3"
		b["health_timeout_s"] = 1
		r := f.register(t, b)
		answered := time.Now()
		wantError(t, r, http.StatusBadRequest, "check health failed: timed out after 1 s")
		if n := f.engine.Running(); n != 0 {
			t.Errorf("%d processes still run", n)
		}
		runs := f.runs(imageOf("slow"))
		if len(runs) != 2 {
			t.Fatalf("%d runs, want the clone and the health command", len(runs))
		}
		health := runs[1]
		if took := answered.Sub(health.Started); took > 1500*time.Millisecond {
			t.Errorf("the answer came %v after the health command started, want at most 1.5 s", took)
		}
		if !health.TimedOut || !health.Killed || health.KilledAfter < time.Second || health.KilledAfter > 1500*time.Millisecond {
			t.Errorf("health run timed out %v, killed %v after %v, want killed at 1 s", health.TimedOut, health.Killed, health.KilledAfter)
		}
		if f.rows(t, "slow") != 0 {
			t.Errorf("a registration that timed out stored the workspace")
		}
	})
	t.Run("a command within its timeout passes", func(t *testing.T) {
		b, _, _ := gitBody(t, "patient")
		b["health_command"] = "sleep 1"
		b["health_timeout_s"] = 3
		if v := f.mustRegister(t, b); v["health_timeout_s"] != 3.0 {
			t.Fatalf("health_timeout_s %v, want 3", v["health_timeout_s"])
		}
	})
	if vols := f.engine.Volumes(); len(vols) != 0 {
		t.Fatalf("volumes left behind: %v", vols)
	}
}

func TestListWorkspaces(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const credential = "list-secret-pw"
	ids := map[string]string{}
	for _, name := range []string{"zeta", "alpha"} {
		b, _, _ := gitBody(t, name, gitrepo.WithCredential("git", credential))
		b["credential"] = credential
		ids[name] = f.mustRegister(t, b)["id"].(string)
	}

	r := f.s.Do(t, http.MethodGet, "/api/v1/workspaces", f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("listing: status %d: %s", r.Status, r.Body)
	}
	var list struct {
		Workspaces []map[string]any `json:"workspaces"`
	}
	r.JSON(t, &list)
	var names []string
	for _, w := range list.Workspaces {
		names = append(names, w["name"].(string))
		if got := slices.Sorted(maps.Keys(w)); !slices.Equal(got, viewFields) {
			t.Errorf("listed fields %v, want %v", got, viewFields)
		}
	}
	if !slices.Equal(names, []string{"alpha", "zeta"}) {
		t.Fatalf("listed %v, want [alpha zeta]", names)
	}
	bodies := [][]byte{r.Body}

	byID := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/"+ids["zeta"], f.memberKey, nil)
	if byID.Status != http.StatusOK {
		t.Fatalf("GET by id: status %d: %s", byID.Status, byID.Body)
	}
	var one map[string]any
	byID.JSON(t, &one)
	if one["name"] != "zeta" || one["id"] != ids["zeta"] {
		t.Fatalf("GET by id answered %s", byID.Body)
	}
	byName := f.s.Do(t, http.MethodGet, "/api/v1/workspaces/zeta", f.memberKey, nil)
	if byName.Status != http.StatusOK || !bytes.Equal(byName.Body, byID.Body) {
		t.Fatalf("GET by name answered %d %s, want the body by id %s", byName.Status, byName.Body, byID.Body)
	}
	bodies = append(bodies, byID.Body, byName.Body)

	wantError(t, f.s.Do(t, http.MethodGet, "/api/v1/workspaces/no-such-workspace", f.memberKey, nil),
		http.StatusNotFound, "workspace not found")

	for _, b := range bodies {
		if strings.Contains(string(b), credential) || strings.Contains(string(b), base64.StdEncoding.EncodeToString([]byte("git:"+credential))) {
			t.Fatalf("an answer holds the credential: %s", b)
		}
	}
}
