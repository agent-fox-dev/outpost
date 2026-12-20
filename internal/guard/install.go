package guard

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// The guard's files in the agent's home.
const (
	BinPath     = HomeDir + "/.outpost/bin/outpost"
	sumPath     = BinPath + ".sha256"
	HooksPath   = HomeDir + "/.outpost/hooks"
	SessionEnv  = HomeDir + "/.outpost/session.env"
	prePushPath = HooksPath + "/pre-push"
	// HookTimeout is the hook's timeout in seconds: a week, so that an
	// action can wait for a person.
	HookTimeout = 604800
)

// The guard's settings, in its environment and session.env.
const (
	EnvSessionURL  = "OUTPOST_SESSION_URL"
	EnvTask        = "OUTPOST_TASK"
	EnvPrevHooks   = "OUTPOST_PREV_HOOKS"
	EnvRetryWindow = "OUTPOST_GUARD_RETRY_WINDOW"
	EnvRetryEvery  = "OUTPOST_GUARD_RETRY_EVERY"
	EnvPollWait    = "OUTPOST_GUARD_POLL_WAIT"
)

// PrePushHook is the repository's pre-push hook.
const PrePushHook = "#!/bin/sh\nexec \"$HOME/.outpost/bin/outpost\" guard pre-push \"$@\"\n"

// Installer installs the guard in a claude-code session's container.
type Installer struct {
	// Binary is the outpost binary copied into the container.
	Binary string
	// RetryWindow, RetryEvery and PollWait are the guard's settings.
	RetryWindow, RetryEvery, PollWait time.Duration
	// DB holds the tasks' proxy secrets, and EgressPort is the egress
	// proxy's port: with both, every session's programs are given the
	// proxy, whatever its mode, since the mode may change between turns.
	DB         *sql.DB
	EgressPort func() string

	mu  sync.Mutex
	sum string
	// stamp is the size and time of the binary that sum is of.
	stamp string
}

// HookCommand is the PreToolUse hook's command. A hook that fails with
// any status but 2 lets the call run, so a guard that cannot run at all (a
// binary the container cannot execute, or none) blocks it with exit 2.
const HookCommand = BinPath + ` guard || { echo "` + MsgGuardFailed + `" >&2; exit 2; }`

// MsgGuardFailed is the denial of a call whose guard could not run.
const MsgGuardFailed = "outpost: the guard could not run"

// Settings is the agent's --settings: a PreToolUse hook running the guard
// for every tool.
func Settings() string {
	data, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "*",
		"hooks":   []any{map[string]any{"type": "command", "command": HookCommand, "timeout": HookTimeout}},
	}}}})
	return string(data)
}

// Install copies the binary unless the container has it already, writes
// the hooks and session.env, points the repository at the hooks, and
// answers the agent's arguments and environment.
func (in *Installer) Install(ctx context.Context, s tasks.SessionStart) (agent.Guard, error) {
	sum, err := in.binarySum()
	if err != nil {
		return agent.Guard{}, err
	}
	run := func(cmd []string, stdin io.Reader, workdir string) (string, error) {
		return execIn(ctx, s.Engine, s.ContainerID, cmd, stdin, workdir)
	}
	// The hash file says which binary was copied, and the binary's own
	// hash that nothing replaced it since: the agent can write its home.
	have, err := run([]string{"sh", "-c", "cat " + sumPath + " 2>/dev/null; echo; { sha256sum " + BinPath + " || shasum -a 256 " +
		BinPath + "; } 2>/dev/null; true"}, nil, "")
	if err != nil {
		return agent.Guard{}, err
	}
	if fields := strings.Fields(have); len(fields) < 2 || fields[0] != sum || fields[1] != sum {
		f, err := os.Open(in.Binary)
		if err != nil {
			return agent.Guard{}, err
		}
		defer f.Close()
		script := `set -e; umask 022; mkdir -p "$(dirname ` + BinPath + `)"; cat > ` + BinPath + `.new; chmod 0755 ` + BinPath +
			`.new; mv ` + BinPath + `.new ` + BinPath
		if _, err := run([]string{"sh", "-c", script}, f, ""); err != nil {
			return agent.Guard{}, fmt.Errorf("copying the binary: %w", err)
		}
		if _, err := run([]string{"sh", "-c", "cat > " + sumPath}, strings.NewReader(sum+"\n"), ""); err != nil {
			return agent.Guard{}, fmt.Errorf("writing the binary's hash: %w", err)
		}
	}
	env := map[string]string{
		EnvSessionURL: s.SessionURL, EnvTask: strconv.FormatInt(s.Number, 10),
		EnvRetryWindow: in.RetryWindow.String(), EnvRetryEvery: in.RetryEvery.String(), EnvPollWait: in.PollWait.String(),
	}
	var static strings.Builder
	for _, k := range []string{EnvSessionURL, EnvTask, EnvRetryWindow, EnvRetryEvery, EnvPollWait} {
		fmt.Fprintf(&static, "%s=%s\n", k, env[k])
	}
	if _, err := run([]string{"sh", "-c", hooksScript}, strings.NewReader(static.String()), RepoDir); err != nil {
		return agent.Guard{}, fmt.Errorf("writing the hooks: %w", err)
	}
	if _, err := run([]string{"git", "config", "core.hooksPath", HooksPath}, nil, RepoDir); err != nil {
		return agent.Guard{}, fmt.Errorf("setting core.hooksPath: %w", err)
	}
	if in.DB != nil && in.EgressPort != nil {
		secret, err := proxySecret(ctx, in.DB, s.Number)
		if err != nil {
			return agent.Guard{}, fmt.Errorf("reading the proxy secret: %w", err)
		}
		host := ""
		if u, err := url.Parse(s.SessionURL); err == nil {
			host = u.Hostname()
		}
		proxy := ProxyURL(s.Number, secret, host, in.EgressPort())
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = proxy
		}
		env["NO_PROXY"], env["no_proxy"] = NoProxy, NoProxy
	}
	env["GIT_CONFIG_COUNT"] = "1"
	env["GIT_CONFIG_KEY_0"] = "core.hooksPath"
	env["GIT_CONFIG_VALUE_0"] = HooksPath
	return agent.Guard{Args: []string{"--settings", Settings(), "--setting-sources", "user"}, Env: env}, nil
}

// hooksScript writes session.env from its standard input and the
// repository's previous hooks directory, the hooks directory with a
// wrapper for each of the previous executable hooks, and the pre-push
// hook. A previous directory that is Outpost's own was kept in
// session.env by an earlier session.
const hooksScript = `set -e
H=` + HooksPath + `
E=` + SessionEnv + `
prev=$(git config --get core.hooksPath || true)
if [ "$prev" = "$H" ]; then prev=$(sed -n 's/^` + EnvPrevHooks + `=//p' "$E" 2>/dev/null || true); fi
[ -n "$prev" ] || prev=` + RepoDir + `/.git/hooks
case "$prev" in /*) ;; *) prev=` + RepoDir + `/$prev ;; esac
mkdir -p "$H"
umask 077
cat > "$E.new"
printf '` + EnvPrevHooks + `=%s\n' "$prev" >> "$E.new"
mv "$E.new" "$E"
umask 022
rm -f "$H"/*
for f in "$prev"/*; do
	[ -f "$f" ] && [ -x "$f" ] || continue
	name=$(basename "$f")
	case "$name" in pre-push|*.sample) continue ;; esac
	printf '#!/bin/sh\nexec "$(sed -n '"'"'s/^` + EnvPrevHooks + `=//p'"'"' "$HOME/.outpost/session.env")/%s" "$@"\n' "$name" > "$H/$name"
	chmod 0755 "$H/$name"
done
printf '%s' '` + PrePushHook + `' > ` + prePushPath + `
chmod 0755 ` + prePushPath + `
`

// binarySum is the SHA-256 of the binary, computed again when its size
// or time changed.
func (in *Installer) binarySum() (string, error) {
	info, err := os.Stat(in.Binary)
	if err != nil {
		return "", err
	}
	stamp := fmt.Sprint(info.Size(), info.ModTime().UnixNano())
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.stamp == stamp {
		return in.sum, nil
	}
	f, err := os.Open(in.Binary)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	in.sum, in.stamp = hex.EncodeToString(h.Sum(nil)), stamp
	return in.sum, nil
}

// execIn runs cmd in the container as the agent's user, with stdin on its
// standard input, and answers its output; an exit code other than 0 is an
// error holding the output.
func execIn(ctx context.Context, eng engine.Engine, id string, cmd []string, stdin io.Reader, workdir string) (string, error) {
	proc, err := eng.Exec(ctx, id, engine.ExecSpec{
		Cmd: cmd, Env: map[string]string{"HOME": HomeDir}, User: agent.User, Workdir: workdir, MergeStderr: true,
	})
	if err != nil {
		return "", err
	}
	go func() {
		if stdin != nil {
			_, _ = io.Copy(proc.Stdin(), stdin)
		}
		_ = proc.Stdin().Close()
	}()
	out, _ := io.ReadAll(proc.Stdout())
	code, err := proc.Wait()
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("exit code %d: %s", code, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
