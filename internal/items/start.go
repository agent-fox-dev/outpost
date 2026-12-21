package items

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// msgWaitingFor is the notice, and the refusal, of an item whose package
// depends on the package id, which is not finished on the default branch.
func msgWaitingFor(id string) string { return "waiting for package " + id }

// msgStartedFinished is the notice of an item the loop starts once every
// package its package depends on is finished.
const msgStartedFinished = "implementation started: every package it depends on is finished"

// Where the dependency probe works on its volume: the clone of the
// default branch, the worktree of its head the dependencies are read in,
// and the file the item's tasks.json is copied to.
const (
	depsRepo  = VolumeMount + "/repo"
	depsBase  = VolumeMount + "/base"
	depsTasks = VolumeMount + "/tasks.json"
)

// lsRemoteTimeout bounds reading the default branch's head.
const lsRemoteTimeout = 10 * time.Second

// startReady starts the implementer of every ready item with no step due
// and no hold, whose workspace is not paused and not red (a repair item
// starts on a red one, and first) and whose owner has an account, once every package its package depends on is finished on the
// default branch. The dependencies are checked again only when the
// default branch's head moved since the item's last check.
func (h *Handlers) startReady(ctx context.Context) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT i.number FROM outpost_items i JOIN outpost_workspaces w ON w.id = i.workspace_id
		WHERE i.state = ? AND i.step_due = '' AND i.hold = '' AND w.paused = 0 AND (w.state <> 'red' OR i.repair_of IS NOT NULL)
		ORDER BY i.repair_of IS NULL, i.number`, StateReady)
	if err != nil {
		h.log().Warn("items: reading the ready items", "error", err)
		return
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			h.log().Warn("items: reading the ready items", "error", err)
			continue
		}
		numbers = append(numbers, n)
	}
	if err := rows.Err(); err != nil {
		h.log().Warn("items: reading the ready items", "error", err)
	}
	rows.Close()
	for _, n := range numbers {
		it, err := Load(ctx, h.DB.SqlDB, n)
		if err != nil {
			continue
		}
		has, err := h.hasAccount(ctx, it.OwnerID)
		if err != nil {
			h.log().Warn("items: reading an owner's account", "item", n, "error", err)
			continue
		}
		if !has {
			if err := h.waits(ctx, n); err != nil {
				h.log().Warn("items: noting that the item waits", "item", n, "error", err)
			}
			continue
		}
		if err := h.startIfFinished(ctx, it); err != nil {
			h.log().Warn("items: checking an item's dependencies", "item", n, "error", err)
		}
	}
}

// startIfFinished moves the ready item it to implementing with its
// implementer due when every package its package depends on is finished
// on the default branch; else it records the first that is not, with its
// notice once. The default branch's head is read on every call, the
// dependencies only when it moved since the item's last check.
func (h *Handlers) startIfFinished(ctx context.Context, it Item) error {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	head, err := defaultHead(ctx, ws, hb)
	if err != nil {
		return err
	}
	waiting := it.DepsWaiting
	if head != it.DepsCheckedAt {
		if h.probeWaits(ctx, it.Number, head) {
			return nil
		}
		if waiting, err = h.dependencies(ctx, it, ws, hb); err != nil {
			h.probeFails(ctx, it.Number, head)
			return err
		}
		h.probeFails(ctx, it.Number, "")
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		// The item may have moved while its dependencies were read, and a
		// session of it (a give-back's) may run with no step due.
		cur, err := Load(ctx, tx, it.Number)
		if err != nil || cur.State != StateReady || cur.Hold != "" || cur.StepDue != "" {
			return err
		}
		var busy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_item_sessions WHERE item_number = ? AND state = 'running')`,
			it.Number).Scan(&busy); err != nil || busy {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET deps_checked_at_sha = ?, deps_waiting = ? WHERE number = ?`,
			head, waiting, it.Number); err != nil {
			return err
		}
		if waiting != "" {
			if waiting == cur.DepsWaiting {
				return nil
			}
			return addNotice(ctx, tx, it.Number, msgWaitingFor(waiting))
		}
		if err := Move(ctx, tx, it.Number, EventImplement); err != nil {
			return err
		}
		if err := setDue(ctx, tx, it.Number, StepImplementer); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, msgStartedFinished)
	})
	if err != nil {
		return err
	}
	if waiting == "" {
		h.Wake()
	}
	return nil
}

// probeRetry is how long a dependency probe that failed waits before it
// runs again at the same head of the default branch.
const probeRetry = time.Minute

// probeFailure is a dependency probe that failed at head, at.
type probeFailure struct {
	head string
	at   time.Time
}

// probeWaits reports whether item n's dependency probe failed at head
// less than probeRetry ago, so that it is not run again yet.
func (h *Handlers) probeWaits(ctx context.Context, n int64, head string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, ok := h.probeFailed[n]
	return ok && f.head == head && clock.From(ctx)().Sub(f.at) < probeRetry
}

// probeFails records that item n's dependency probe failed at head now;
// "" forgets a failure.
func (h *Handlers) probeFails(ctx context.Context, n int64, head string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if head == "" {
		delete(h.probeFailed, n)
		return
	}
	if h.probeFailed == nil {
		h.probeFailed = map[int64]probeFailure{}
	}
	h.probeFailed[n] = probeFailure{head: head, at: clock.From(ctx)()}
}

// defaultHead reads the head of the workspace's default branch on its hub
// with git ls-remote, with the hub's credential and nothing of the
// host's.
func defaultHead(ctx context.Context, ws workspaces.Session, hb hub.Hub) (string, error) {
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, lsRemoteTimeout)
	defer cancel()
	ref := "refs/heads/" + ws.DefaultBranch
	cmd := exec.CommandContext(ctx, "git", "-c", "credential.helper=", "ls-remote", "--", url, ref)
	cmd.Env = gitEnv(hb.CloneEnv())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// git runs its transport in a child; the deadline ends both.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return "", withOutput("reading the head of "+ws.DefaultBranch+": "+err.Error(), stderr.String())
	}
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && name == ref {
			return sha, nil
		}
	}
	return "", fmt.Errorf("the hub has no branch %s", ws.DefaultBranch)
}

// gitEnv is the host's environment for a git of Outpost's own: none of
// the host's git configuration from the environment and no prompt, with
// the hub's clone variables.
func gitEnv(clone map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_CONFIG_COUNT" || strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") ||
			k == "GIT_ASKPASS" || k == "SSH_ASKPASS" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	for k, v := range clone {
		env = append(env, k+"="+v)
	}
	return env
}

// hubCloneURL is the hub's clone URL, learnt by reaching the hub when it
// is not known yet.
func hubCloneURL(ctx context.Context, hb hub.Hub) (string, error) {
	if url := hb.CloneURL(); url != "" {
		return url, nil
	}
	if err := hb.Reachable(ctx); err != nil {
		return "", err
	}
	return hb.CloneURL(), nil
}

// dependencies answers the first package the item's package depends on,
// in the order its tasks.json lists them, that is not finished on the
// default branch; "" when every one is. In a container of the
// workspace's image of its own, on a volume of its own mounted at
// VolumeMount, it clones the default branch with the hub's credential,
// reads the dependencies from tasks.json at the head of the item's
// branch (of the default branch while the item has none), and decides
// each in a worktree of the default branch's head: finished when a
// directory .specs/archive/<id>_* exists, or speca <id> reports it sealed
// or with no task pending or in progress. A package speca does not find
// is not finished. The container and the volume are removed whatever
// happens.
func (h *Handlers) dependencies(ctx context.Context, it Item, ws workspaces.Session, hb hub.Hub) (string, error) {
	if it.Package == nil || it.Package.SpecDir == "" {
		return "", errors.New("the item has no package")
	}
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return "", err
	}
	eng := h.engine()
	name := fmt.Sprintf("%si%d-%s", probePrefix, it.Number, uuid.NewString())
	if err := eng.CreateVolume(ctx, name); err != nil {
		return "", err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, name); err != nil {
			slog.Warn("items: removing the dependency probe's volume", "volume", name, "error", err)
		}
	}()
	id, err := eng.Start(ctx, engine.ContainerSpec{Name: name, Image: ws.Image, Volumes: map[string]string{name: VolumeMount},
		CPUs: h.Options.CPUs, MemoryMB: h.Options.MemoryMB, Network: h.Options.Network})
	if err != nil {
		return "", err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			slog.Warn("items: removing the dependency probe's container", "container", id, "error", err)
		}
	}()
	remote := it.ForkURL
	if remote == "" {
		remote = url
	}
	code, out, err := h.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `mkdir -p "$HOME" && rm -rf "$2" && git clone --quiet --depth 1 --branch "$0" -- "$1" "$2" && cd "$2" || exit
if git ls-remote --exit-code --heads "$3" "$4" >/dev/null; then
  git fetch --quiet --depth 1 "$3" "+refs/heads/$4:refs/remotes/item/$4" || exit; rev="refs/remotes/item/$4"
else
  rc=$?; [ "$rc" -eq 2 ] || exit "$rc"; rev="origin/$0"
fi
git show "$rev:$5/tasks.json" > "$6" && git worktree add --quiet --detach "$7" "origin/$0"`,
			ws.DefaultBranch, url, depsRepo, remote, it.Branch, it.Package.SpecDir, depsTasks, depsBase},
		Env: baseEnv(hb.CloneEnv()), Workdir: VolumeMount,
	}, nil)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", withOutput(fmt.Sprintf("reading the dependencies of %s: exit code %d", it.Package.SpecDir, code), out)
	}
	code, out, err = h.runExec(ctx, id, engine.ExecSpec{Cmd: []string{"cat", depsTasks}, Env: baseEnv(nil), Workdir: VolumeMount}, nil)
	if err != nil {
		return "", err
	}
	var tasks struct {
		Dependencies []struct {
			Spec string `json:"spec"`
		} `json:"dependencies"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &tasks) != nil {
		return "", withOutput(fmt.Sprintf("%s/tasks.json does not read", it.Package.SpecDir), out)
	}
	for _, d := range tasks.Dependencies {
		finished, err := h.finished(ctx, id, d.Spec)
		if err != nil {
			return "", err
		}
		if !finished {
			return d.Spec, nil
		}
	}
	return "", nil
}

// finished reports whether the package numbered spec is finished in the
// probe's worktree of the default branch: archived, or as speca counts
// it.
func (h *Handlers) finished(ctx context.Context, container, spec string) (bool, error) {
	code, _, err := h.runExec(ctx, container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `ls -d .specs/archive/"$0"_* >/dev/null 2>&1`, spec}, Env: baseEnv(nil), Workdir: depsBase,
	}, nil)
	if err != nil {
		return false, err
	}
	if code == 0 {
		return true, nil
	}
	code, out, err := h.runExec(ctx, container, engine.ExecSpec{Cmd: []string{"speca", spec}, Env: baseEnv(nil), Workdir: depsBase}, nil)
	if err != nil {
		return false, err
	}
	st, err := ParseSpecState([]byte(out))
	var refused *SpecError
	switch {
	case errors.As(err, &refused):
		// speca does not take the package: it is not there to build on.
		return false, nil
	case err != nil:
		return false, withOutput(fmt.Sprintf("speca %s: exit code %d", spec, code), out)
	}
	return st.Finished(), nil
}
