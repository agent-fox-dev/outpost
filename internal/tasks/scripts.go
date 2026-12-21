package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
)

// The workspace scripts: setup prepares a new volume, resume every start.
const (
	ScriptSetup  = "setup"
	ScriptResume = "resume"
)

// ScriptTimeout ends a workspace script that runs longer; it then counts
// as exit code TimeoutExitCode.
const ScriptTimeout = 30 * time.Minute

// TimeoutExitCode is the exit code of a script ScriptTimeout ended.
const TimeoutExitCode = 124

// ScriptLines is how many of a script's last lines of output are kept.
const ScriptLines = 200

// scriptTimeout is the timeout in use; tests of the package may shorten it.
var scriptTimeout = ScriptTimeout

// maxOutput bounds how much of an exec's output is held to take its last
// lines from.
const maxOutput = 1 << 20

// scriptPath is where the repository's script name is in the container.
func scriptPath(name string) string { return agent.Workdir + "/.agents/" + name }

// runScript runs the script name of the repository in the container id
// when the repository has it, with the environment env (HOME and PATH set
// over it), and appends a script event for its run; ran is false when the
// repository lacks it. A script's failure is its exit code, not an error.
func (r *Runner) runScript(ctx context.Context, t *task, id, name string, env map[string]string) (run ScriptRun, ran bool, err error) {
	path := scriptPath(name)
	code, _, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"test", "-f", path}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, 0)
	if err != nil || code != 0 {
		return ScriptRun{}, false, err
	}
	// An executable script runs itself, any other is run by sh. A task
	// does not sleep while one runs.
	done := r.scriptStarted(t.number)
	code, out, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `if [ -x "$0" ]; then exec "$0"; else exec sh "$0"; fi`, path},
		Env: baseEnv(env), Workdir: agent.Workdir, User: agent.User,
	}, scriptTimeout)
	done()
	if err != nil {
		return ScriptRun{}, false, err
	}
	run = ScriptRun{Name: name, ExitCode: code, OutputTail: engine.LastLines(out, ScriptLines)}
	r.appendEvent(ctx, t, agent.KindScript, "", map[string]any{
		"name": run.Name, "exit_code": run.ExitCode, "output_tail": run.OutputTail,
	})
	return run, true, nil
}

// runScripts runs .agents/setup when the volume has not run it yet, then
// .agents/resume, each when the repository has it; only resume gets the
// secrets. It never stops on a script's exit code. The task's scripts
// become this start's runs.
func (r *Runner) runScripts(ctx context.Context, t *task, id string, secrets map[string]string) error {
	runs := []ScriptRun{}
	if !t.setupDone {
		run, ran, err := r.runScript(ctx, t, id, ScriptSetup, nil)
		if err != nil {
			return err
		}
		if ran {
			runs = append(runs, run)
		}
		if err := r.exec(ctx, `UPDATE outpost_tasks SET setup_done = 1 WHERE id = ?`, t.id); err != nil {
			return err
		}
		t.setupDone = true
	}
	run, ran, err := r.runScript(ctx, t, id, ScriptResume, secrets)
	if err != nil {
		return err
	}
	if ran {
		runs = append(runs, run)
	}
	data, err := json.Marshal(runs)
	if err != nil {
		return err
	}
	return r.exec(ctx, `UPDATE outpost_tasks SET scripts = ? WHERE id = ?`, string(data), t.id)
}

// RerunSetup runs .agents/setup again in task n's running container, in
// a goroutine of its own, and appends its script event; the task's state
// and its scripts are left as they are.
func (r *Runner) RerunSetup(n int64) error {
	t, err := loadTask(r.base, r.db, n)
	if err != nil {
		return err
	}
	// The script counts as running from the request on, so that the task
	// does not sleep before its goroutine reaches it.
	done := r.scriptStarted(n)
	err = r.goTask(func(ctx context.Context) {
		defer done()
		if _, _, err := r.runScript(ctx, t, t.containerID, ScriptSetup, nil); err != nil {
			r.log.Warn("running setup again", "task", n, "error", err)
		}
	})
	if err != nil {
		done()
	}
	return err
}

// runExec runs an exec to its end with its standard error merged into its
// output and no input, and returns its exit code and output. It kills the
// exec when ctx ends or, with a timeout, when the timeout passes, after
// which the exit code is TimeoutExitCode.
func (r *Runner) runExec(ctx context.Context, id string, spec engine.ExecSpec, timeout time.Duration) (int, string, error) {
	spec.MergeStderr = true
	proc, err := r.engine().Exec(ctx, id, spec)
	if err != nil {
		return 0, "", err
	}
	_ = proc.Stdin().Close()
	var timedOut atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		var expire <-chan time.Time
		if timeout > 0 {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			expire = timer.C
		}
		select {
		case <-done:
		case <-ctx.Done():
			_ = proc.Kill()
		case <-expire:
			timedOut.Store(true)
			_ = proc.Kill()
		}
	}()
	var out tail
	_, _ = io.Copy(&out, proc.Stdout())
	code, err := proc.Wait()
	if err != nil {
		return 0, "", err
	}
	if timedOut.Load() {
		code = TimeoutExitCode
	}
	return code, out.String(), nil
}

// tail keeps the last maxOutput bytes written to it.
type tail struct{ buf []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > maxOutput {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-maxOutput:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.buf) }

// baseEnv is the environment of every exec after the root one: env, with
// HOME and PATH set over it.
func baseEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+2)
	for k, v := range env {
		out[k] = v
	}
	out["HOME"] = agent.Home
	out["PATH"] = agent.Path
	return out
}

// The files of the CA every session trusts, in the agent's home: the CA
// alone, and the image's CA bundle followed by the CA.
const (
	CAFile       = agent.Home + "/.outpost/ca.pem"
	CABundleFile = agent.Home + "/.outpost/ca-bundle.pem"
)

// noProxy is what the sessions' programs reach without the egress proxy,
// as the guard gives it.
const noProxy = "localhost,127.0.0.1"

// MsgNoCABundle is the notice of a start whose image has no CA bundle.
const MsgNoCABundle = "the image has no CA bundle; only Outpost's CA is trusted"

// outpostVars are the variables of the egress proxy and its CA that every
// session's resume, services, terminal and agent get, and no secret
// replaces.
var outpostVars = map[string]struct{}{
	"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "http_proxy": {}, "https_proxy": {}, "NO_PROXY": {}, "no_proxy": {},
	"NODE_EXTRA_CA_CERTS": {}, "SSL_CERT_FILE": {}, "REQUESTS_CA_BUNDLE": {}, "CURL_CA_BUNDLE": {}, "GIT_SSL_CAINFO": {},
}

// CAScript writes the CA, read on its standard input, to CAFile, and the
// first of the bundle paths it is given that exists followed by the CA to
// CABundleFile, both 0644; it prints "no bundle" when none exists.
const CAScript = `set -e; umask 022; d="$HOME/.outpost"; mkdir -p "$d"
cat > "$d/ca.pem.new"
bundle=""
for p in "$@"; do if [ -f "$p" ]; then bundle="$p"; break; fi; done
if [ -n "$bundle" ]; then cat "$bundle" "$d/ca.pem.new" > "$d/ca-bundle.pem.new"; else cp "$d/ca.pem.new" "$d/ca-bundle.pem.new"; echo "no bundle"; fi
chmod 0644 "$d/ca.pem.new" "$d/ca-bundle.pem.new"
mv "$d/ca.pem.new" "$d/ca.pem"; mv "$d/ca-bundle.pem.new" "$d/ca-bundle.pem"`

// installCA writes the CA files in the container id, at every start before
// any script runs, and tells the member when the image has no CA bundle.
func (r *Runner) installCA(ctx context.Context, t *task, id string) error {
	proc, err := r.engine().Exec(ctx, id, engine.ExecSpec{
		Cmd: append([]string{"sh", "-c", CAScript, "sh"}, r.opts.CABundlePaths...), Env: baseEnv(nil),
		Workdir: agent.Home, User: agent.User, MergeStderr: true,
	})
	if err != nil {
		return failed("writing the CA files: %s", err.Error())
	}
	go func() {
		_, _ = proc.Stdin().Write(r.opts.ProxyCA)
		_ = proc.Stdin().Close()
	}()
	out, _ := io.ReadAll(io.LimitReader(proc.Stdout(), maxOutput))
	code, err := proc.Wait()
	if err != nil {
		return failed("writing the CA files: %s", err.Error())
	}
	if code != 0 {
		return failed("%s", withOutput(fmt.Sprintf("writing the CA files: exit code %d", code), string(out)))
	}
	if strings.TrimSpace(string(out)) == "no bundle" {
		r.notice(ctx, t, MsgNoCABundle)
	}
	return nil
}

// withOutpostEnv answers the environment given with the proxy and CA
// variables of task t's session: the egress proxy's URL with the task's own
// credentials, on the session URL's host and the egress proxy's port, and
// the CA files.
func (r *Runner) withOutpostEnv(ctx context.Context, t *task, given map[string]string) (map[string]string, error) {
	env := maps.Clone(given)
	if env == nil {
		env = map[string]string{}
	}
	if r.egressPort != nil {
		var secret string
		if err := r.db.QueryRowContext(ctx, `SELECT proxy_secret FROM outpost_tasks WHERE id = ?`, t.id).Scan(&secret); err != nil {
			return nil, err
		}
		host := ""
		if r.sessionURL != nil {
			if u, err := url.Parse(r.sessionURL()); err == nil {
				host = u.Hostname()
			}
		}
		proxy := fmt.Sprintf("http://t%d:%s@%s", t.number, secret, net.JoinHostPort(host, r.egressPort()))
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = proxy
		}
		env["NO_PROXY"], env["no_proxy"] = noProxy, noProxy
	}
	env["NODE_EXTRA_CA_CERTS"] = CAFile
	for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		env[k] = CABundleFile
	}
	return env, nil
}
