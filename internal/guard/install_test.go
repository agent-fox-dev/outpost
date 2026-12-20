package guard_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

const (
	binPath   = "/outpost/home/.outpost/bin/outpost"
	hooksPath = "/outpost/home/.outpost/hooks"
)

// husky is a setup script that leaves the repository with the hooks
// directory .husky holding a pre-commit and a pre-push hook.
const husky = `#!/bin/sh
set -e
mkdir -p .husky
printf '#!/bin/sh\necho husky-pre-commit\n' > .husky/pre-commit
printf '#!/bin/sh\necho husky-pre-push\n' > .husky/pre-push
chmod +x .husky/pre-commit .husky/pre-push
git config core.hooksPath .husky
`

func sum(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// execsOf are the execs of task n's containers, in order.
func execsOf(g *guarded, n int64) []enginetest.ExecRecord {
	ids := map[string]bool{}
	for _, c := range g.Local.Containers() {
		if c.Name == tasks.ContainerName(n) {
			ids[c.ID] = true
		}
	}
	var out []enginetest.ExecRecord
	for _, e := range g.Local.Execs() {
		if ids[e.ContainerID] {
			out = append(out, e)
		}
	}
	return out
}

// index is the index of the first exec at or after from whose command
// line contains s, -1 for none.
func index(execs []enginetest.ExecRecord, from int, s string) int {
	for i := from; i < len(execs); i++ {
		if strings.Contains(strings.Join(execs[i].Cmd, " "), s) {
			return i
		}
	}
	return -1
}

// flag is the value after name in args.
func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestInstall_HookAndBinary(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	g.Repo.Commit(t, "main", map[string]string{".agents/setup": husky}, "add a setup script")
	auto, _ := g.task(t, nil)
	full, _ := g.task(t, map[string]any{"mode": "full"})
	g.WaitState(t, auto, "idle")
	g.WaitState(t, full, "idle")
	binary := servertest.OutpostBinary(t)

	home := filepath.Join(g.Local.VolumeDir(tasks.ContainerName(auto)), "home")
	info, err := os.Stat(filepath.Join(home, ".outpost", "bin", "outpost"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the guard binary: %v, mode %v", err, info)
	}
	if sum(t, filepath.Join(home, ".outpost", "bin", "outpost")) != sum(t, binary) {
		t.Fatal("the guard binary differs from the server's")
	}

	wantSettings := map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{
		map[string]any{"type": "command", "command": binPath + ` guard || { echo "outpost: the guard could not run" >&2; exit 2; }`, "timeout": float64(604800)}}}}}}
	for _, n := range []int64{auto, full} {
		execs := execsOf(g, n)
		setup := index(execs, 0, ".agents/setup")
		copyAt := index(execs, 0, "outpost/bin")
		hooksAt := index(execs, 0, "hooks/pre-push")
		configAt := slices.IndexFunc(execs, func(e enginetest.ExecRecord) bool {
			return reflect.DeepEqual(e.Cmd, []string{"git", "config", "core.hooksPath", hooksPath})
		})
		claudeAt := slices.IndexFunc(execs, func(e enginetest.ExecRecord) bool { return e.Cmd[0] == "claude" })
		if setup < 0 || claudeAt < 0 || copyAt < setup || hooksAt < setup || configAt < setup ||
			copyAt > claudeAt || hooksAt > claudeAt || configAt > claudeAt {
			t.Fatalf("task %d: setup at %d, copy at %d, hooks at %d, git config at %d, claude at %d", n, setup, copyAt, hooksAt, configAt, claudeAt)
		}
		claude := execs[claudeAt]
		var settings map[string]any
		if err := json.Unmarshal([]byte(flag(claude.Cmd, "--settings")), &settings); err != nil || !reflect.DeepEqual(settings, wantSettings) {
			t.Fatalf("task %d: --settings %q", n, flag(claude.Cmd, "--settings"))
		}
		if flag(claude.Cmd, "--setting-sources") != "user" {
			t.Fatalf("task %d: --setting-sources %q", n, flag(claude.Cmd, "--setting-sources"))
		}
		for k, v := range map[string]string{
			"OUTPOST_SESSION_URL": g.SessionURL(), "OUTPOST_TASK": itoa(n),
			"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": hooksPath,
		} {
			if claude.Env[k] != v {
				t.Fatalf("task %d: the agent's %s is %q, want %q", n, k, claude.Env[k], v)
			}
		}
	}

	hooks := filepath.Join(home, ".outpost", "hooks")
	prePush, err := os.ReadFile(filepath.Join(hooks, "pre-push"))
	if info, serr := os.Stat(filepath.Join(hooks, "pre-push")); err != nil || serr != nil || info.Mode()&0o111 == 0 ||
		!strings.Contains(string(prePush), `exec "$HOME/.outpost/bin/outpost" guard pre-push "$@"`) {
		t.Fatalf("pre-push: %v\n%s", err, prePush)
	}
	env, err := os.ReadFile(filepath.Join(home, ".outpost", "session.env"))
	if err != nil || !strings.Contains(string(env), "OUTPOST_SESSION_URL="+g.SessionURL()+"\n") ||
		!strings.Contains(string(env), "OUTPOST_TASK="+itoa(auto)+"\n") || !strings.Contains(string(env), "OUTPOST_PREV_HOOKS=") {
		t.Fatalf("session.env: %v\n%s", err, env)
	}

	// The hooks the repository had still run; pre-push is the guard's,
	// which runs the previous one itself.
	if !strings.Contains(string(env), "OUTPOST_PREV_HOOKS="+filepath.Join(g.Local.VolumeDir(tasks.ContainerName(auto)), "repo", ".husky")+"\n") {
		t.Fatalf("session.env does not keep the previous hooks directory:\n%s", env)
	}
	wrapper := exec.Command(filepath.Join(hooks, "pre-commit"))
	wrapper.Env = append(os.Environ(), "HOME="+home)
	if out, err := wrapper.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "husky-pre-commit" {
		t.Fatalf("the pre-commit wrapper: %v %q", err, out)
	}
	if strings.Contains(string(prePush), "husky") {
		t.Fatalf("pre-push is not the guard's:\n%s", prePush)
	}

	// A binary whose hash matches is not copied again.
	g.putToSleep(t, auto)
	g.SendMessage(t, g.A.Key, auto, "again", "queue")
	g.WaitState(t, auto, "idle")
	execs := execsOf(g, auto)
	first := index(execs, 0, "outpost/bin/outpost.sha256")
	if second := index(execs, first+1, "outpost/bin/outpost.sha256"); second < 0 {
		t.Fatal("the second session did not read the binary's hash")
	}
	copies := 0
	for _, e := range execs {
		if strings.Contains(strings.Join(e.Cmd, " "), "> "+binPath+".new") {
			copies++
		}
	}
	if copies != 1 {
		t.Fatalf("the binary was copied %d times, want once", copies)
	}

	// A binary replaced under its hash file is copied again: the check
	// is of the binary itself.
	bin := filepath.Join(home, ".outpost", "bin", "outpost")
	want, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho allow\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.putToSleep(t, auto)
	g.SendMessage(t, g.A.Key, auto, "once more", "queue")
	g.WaitState(t, auto, "idle")
	if got, err := os.ReadFile(bin); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the replaced binary was not copied again: %v, %d bytes", err, len(got))
	}
}

func TestInstall_CopyFails(t *testing.T) {
	t.Parallel()
	g := newGuarded(t)
	g.Local.FailExec("outpost/bin", "no space left on device")
	r := g.create(t, nil)
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	g.WaitState(t, v.Number, "failed")
	var failure string
	_ = g.DB().SqlDB.QueryRow(`SELECT failure FROM outpost_tasks WHERE number = ?`, v.Number).Scan(&failure)
	if !strings.HasPrefix(failure, "guard: ") {
		t.Fatalf("the failure is %q, want the prefix guard: ", failure)
	}
}

// putToSleep moves the clock past every limit and runs the sleep check.
func (g *guarded) putToSleep(t *testing.T, n int64) {
	t.Helper()
	g.clock.Advance(31 * time.Minute)
	if err := g.Tasks().RunSleepCheck(tasks.WithRunner(context.Background(), g.Tasks())); err != nil {
		t.Fatal(err)
	}
	g.WaitState(t, n, "asleep")
}

// create posts a claude-code task of A with the fields over the defaults.
func (g *guarded) create(t *testing.T, fields map[string]any) *servertest.Response {
	t.Helper()
	return (&modes{g.Sessions}).create(t, fields)
}
