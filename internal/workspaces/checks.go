package workspaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/specver"
)

// The checks a workspace passes, in the order they run.
const (
	CheckReachable     = "reachable"
	CheckDefaultBranch = "default_branch"
	CheckHealth        = "health"
	CheckPolicy        = "policy"
)

// CloneTimeout bounds the clone of the health check.
const CloneTimeout = 10 * time.Minute

// Mount is where the health check's clone is mounted in its containers.
const Mount = "/workspace"

// healthLines is how many of the last lines of output a failing health
// check, or clone, reports.
const healthLines = 20

// ReasonProtectionUnreadable begins the reason work items wait on a
// GitHub repository whose branch protection the hub refused to answer.
const ReasonProtectionUnreadable = "branch protection could not be read: "

// ReasonProjectUnreadable begins the reason work items wait on a GitLab
// project the hub refused to answer for the policy check.
const ReasonProjectUnreadable = "GitLab project could not be read: "

// ReasonPolicyLacksChecks is the reason of a Parley policy check that
// fails: the policy's default or a rule that does not block lacks one of
// Outpost's checks.
var ReasonPolicyLacksChecks = "the policy does not require " + strings.Join(hub.Checks, ", ") + "; register with adopt_policy"

// CheckError is a check that failed. Its text is "check <name> failed:
// <reason>".
type CheckError struct {
	Check  string
	Reason string
	// cause is the error the reason is the text of, nil for none.
	cause error
}

func (e *CheckError) Error() string { return "check " + e.Check + " failed: " + e.Reason }

// Unwrap is the error the check failed on.
func (e *CheckError) Unwrap() error { return e.cause }

// failed is err as the failure of the check: an error of a hub or engine
// that does not answer stays as it is, any other becomes a *CheckError
// with err's text as its reason.
func failed(check string, err error) error {
	if err == nil || errors.Is(err, hub.ErrUnreachable) || errors.Is(err, engine.ErrUnreachable) {
		return err
	}
	return &CheckError{Check: check, Reason: err.Error(), cause: err}
}

// target is what the checks run on.
type target struct {
	hub           hub.Hub
	kind          string
	defaultBranch string
	image         string
	healthCommand string
	healthTimeout time.Duration
	// adoptPolicy has a Parley hub's policy adopt Outpost's checks before
	// the policy check reads it.
	adoptPolicy bool
	// acceptWeak keeps a GitHub workspace's work items allowed when its
	// branch protection lacks Outpost's checks.
	acceptWeak bool
}

// itemsPolicy is what the policy check decides about work items.
type itemsPolicy struct {
	allowed    bool
	reason     string
	weakPolicy bool
}

// runChecks runs the four checks in order and stops at the first that
// fails, with a *CheckError, or with the error of a hub or engine that
// does not answer, which wraps hub.ErrUnreachable or
// engine.ErrUnreachable. It answers the head its health check passed on.
func runChecks(ctx context.Context, eng engine.Engine, t target) (itemsPolicy, string, error) {
	if err := t.hub.Reachable(ctx); err != nil {
		return itemsPolicy{}, "", failed(CheckReachable, err)
	}
	if err := t.hub.FollowsOrigin(ctx, t.defaultBranch); err != nil {
		return itemsPolicy{}, "", failed(CheckDefaultBranch, err)
	}
	head, err := health(ctx, eng, t)
	if err != nil {
		return itemsPolicy{}, "", err
	}
	p, err := policy(ctx, t)
	return p, head, err
}

// health runs the health command on the default branch's head and
// answers that head, or the *CheckError of a failing clone or command.
func health(ctx context.Context, eng engine.Engine, t target) (string, error) {
	head, reason, err := runHealth(ctx, eng, t, "")
	switch {
	case err != nil:
		return "", failed(CheckHealth, err)
	case reason != "":
		return "", &CheckError{Check: CheckHealth, Reason: reason}
	}
	return head, nil
}

// cloneScript clones the branch $0 of $1 into $2, checks out the commit
// $3 unless it is empty, and prints the head it checked out.
const cloneScript = `git clone --quiet --branch "$0" -- "$1" "$2" && { [ -z "$3" ] || git -C "$2" checkout --quiet --detach "$3"; } && git -C "$2" rev-parse HEAD`

// runHealth clones the default branch into a new volume in a first
// container, which alone gets the hub's credential, checks out sha there
// (the branch's head when empty), then runs the health command with sh -c
// on the clone in a second container, without the credential, under the
// health timeout. The volume is removed whatever happens. It answers the
// head it ran on, and why it failed ("clone: <outcome>" or the command's
// outcome), "" when it passed; err is an engine that did not answer.
func runHealth(ctx context.Context, eng engine.Engine, t target, sha string) (head, reason string, err error) {
	volume := "outpost-health-" + uuid.NewString()
	if err := eng.CreateVolume(ctx, volume); err != nil {
		return "", "", err
	}
	defer func() {
		// The volume goes even when the request that made it has ended.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, volume); err != nil {
			slog.Warn("removing the health check's volume", "volume", volume, "error", err)
		}
	}()
	volumes := map[string]string{volume: Mount}

	res, err := eng.Run(ctx, engine.RunSpec{
		Image:   t.image,
		Cmd:     []string{"sh", "-c", cloneScript, t.defaultBranch, t.hub.CloneURL(), Mount, sha},
		Env:     t.hub.CloneEnv(),
		Volumes: volumes,
		Timeout: CloneTimeout,
	})
	if err != nil {
		return "", "", err
	}
	if reason := outcome(res, CloneTimeout); reason != "" {
		return "", "clone: " + reason, nil
	}
	head = lastLine(res.Output)

	res, err = eng.Run(ctx, engine.RunSpec{
		Image:   t.image,
		Cmd:     []string{"sh", "-c", t.healthCommand},
		Volumes: volumes,
		Workdir: Mount,
		Timeout: t.healthTimeout,
	})
	if err != nil {
		return "", "", err
	}
	return head, outcome(res, t.healthTimeout), nil
}

// lastLine is the last line of out that is not empty.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// RunHealth runs the workspace's health command on the commit sha of its
// default branch, as registration does on the branch's head, with the hub
// hb's credential for the clone alone. ok is whether it passed; reason
// is why not ("clone: <outcome>", "exit code <n>\n<last lines>" or
// "timed out after <n> s"); err is an engine or hub that did not answer,
// and nothing is known then.
func RunHealth(ctx context.Context, eng engine.Engine, hb hub.Hub, ws Session, sha string) (ok bool, reason string, err error) {
	if hb.CloneURL() == "" {
		if err := hb.Reachable(ctx); err != nil {
			return false, "", err
		}
	}
	t := target{
		hub: hb, kind: ws.Hub, defaultBranch: ws.DefaultBranch, image: ws.Image,
		healthCommand: ws.HealthCommand, healthTimeout: time.Duration(ws.HealthTimeoutS) * time.Second,
	}
	_, reason, err = runHealth(ctx, eng, t, sha)
	if err != nil {
		return false, "", err
	}
	return reason == "", reason, nil
}

// outcome is why a run failed: "timed out after <n> s", or "exit code
// <n>", a newline and its last lines of output; "" when it exited 0.
func outcome(res engine.Result, timeout time.Duration) string {
	switch {
	case res.TimedOut:
		return fmt.Sprintf("timed out after %d s", int(timeout/time.Second))
	case res.ExitCode != 0:
		return fmt.Sprintf("exit code %d\n%s", res.ExitCode, strings.TrimSuffix(engine.LastLines(res.Output, healthLines), "\n"))
	}
	return ""
}

// policy runs the policy check. On Parley the policy's default and every
// rule that does not block must require Outpost's checks, which
// adoptPolicy writes there first. On GitHub the check never fails: branch
// protection that lacks the checks only refuses work items, unless the
// weak policy is accepted. GitLab's policy is always weak: work items are
// allowed only with the weak policy accepted, and never on a project that
// does not merge with merge commits. On plain Git the policy is Outpost's
// own.
func policy(ctx context.Context, t target) (itemsPolicy, error) {
	allowed := itemsPolicy{allowed: true}
	switch t.kind {
	case hub.KindParley:
		if t.adoptPolicy {
			if err := t.hub.AdoptPolicy(ctx); err != nil {
				return itemsPolicy{}, failed(CheckPolicy, err)
			}
		}
		p, err := t.hub.Policy(ctx)
		if err != nil {
			return itemsPolicy{}, failed(CheckPolicy, err)
		}
		if len(p.Missing()) > 0 {
			return itemsPolicy{}, &CheckError{Check: CheckPolicy, Reason: ReasonPolicyLacksChecks}
		}
		return allowed, nil
	case hub.KindGitHub:
		p, err := t.hub.Policy(ctx)
		if errors.Is(err, hub.ErrUnreachable) {
			return itemsPolicy{}, err
		}
		switch {
		case err == nil && len(p.Missing()) == 0:
			return allowed, nil
		case t.acceptWeak:
			return itemsPolicy{allowed: true, reason: ReasonWeakPolicyAccepted, weakPolicy: true}, nil
		case err != nil:
			// What the protection requires cannot be read, so it is not
			// known to require the checks; the hub's answer says why.
			return itemsPolicy{allowed: false, reason: ReasonProtectionUnreadable + err.Error()}, nil
		}
		return itemsPolicy{allowed: false, reason: ReasonWeakPolicy}, nil
	case hub.KindGitLab:
		p, err := t.hub.Policy(ctx)
		switch {
		case errors.Is(err, hub.ErrUnreachable):
			return itemsPolicy{}, err
		case err != nil:
			return itemsPolicy{allowed: false, reason: ReasonProjectUnreadable + err.Error(), weakPolicy: t.acceptWeak}, nil
		case p.ItemsReason != "":
			return itemsPolicy{allowed: false, reason: p.ItemsReason, weakPolicy: t.acceptWeak}, nil
		case t.acceptWeak:
			return itemsPolicy{allowed: true, reason: ReasonWeakPolicyAccepted, weakPolicy: true}, nil
		}
		return itemsPolicy{allowed: false, reason: ReasonWeakPolicy}, nil
	}
	return allowed, nil
}

// probeVolumePrefix begins the names of the spec probe's volumes and
// containers.
const probeVolumePrefix = "outpost-spec-"

// notFoundExitCode is a shell's exit code for a command it cannot find.
const notFoundExitCode = 127

// probeSpec finds whether the default branch holds .specs/ and which
// speca the image holds: in a container of the image of its own, on a
// volume of its own, it clones the default branch's head with the hub's
// credential and nothing else, runs test -d .specs in the clone and
// speca --version. The container and the volume are removed whatever
// happens. An engine that does not answer is the error; any other failure
// is the spec's problem.
func probeSpec(ctx context.Context, eng engine.Engine, t target) (Spec, error) {
	name := probeVolumePrefix + uuid.NewString()
	if err := eng.CreateVolume(ctx, name); err != nil {
		return probeFailed(err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, name); err != nil {
			slog.Warn("removing the spec probe's volume", "volume", name, "error", err)
		}
	}()
	id, err := eng.Start(ctx, engine.ContainerSpec{Name: name, Image: t.image, Volumes: map[string]string{name: Mount}})
	if err != nil {
		return probeFailed(err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			slog.Warn("removing the spec probe's container", "container", id, "error", err)
		}
	}()
	repo := Mount + "/repo"
	code, out, err := runExec(ctx, eng, id, engine.ExecSpec{
		Cmd: []string{"git", "clone", "--quiet", "--depth", "1", "--branch", t.defaultBranch, t.hub.CloneURL(), repo},
		Env: t.hub.CloneEnv(), Workdir: Mount,
	})
	if err != nil {
		return probeFailed(err)
	}
	if code != 0 {
		return Spec{Problem: fmt.Sprintf("the spec probe's clone failed: exit code %d\n%s", code,
			strings.TrimSuffix(engine.LastLines(out, healthLines), "\n"))}, nil
	}
	var spec Spec
	if code, _, err = runExec(ctx, eng, id, engine.ExecSpec{Cmd: []string{"test", "-d", ".specs"}, Workdir: repo}); err != nil {
		return probeFailed(err)
	}
	spec.Root = code == 0
	version, problem, err := SpecaVersion(ctx, eng, id, engine.ExecSpec{Workdir: repo})
	if err != nil {
		return probeFailed(err)
	}
	spec.Version, spec.Problem = version, problem
	spec.Supported = version != "" && problem == ""
	return spec, nil
}

// SpecaVersion runs speca --version in the container id with the spec's
// environment, user and directory, and answers the version it printed and
// the problem Outpost has with it: "" for a supported one, the version
// and specver.Problem for one outside the range, no version and
// specver.ProblemNotFound for an image without speca.
func SpecaVersion(ctx context.Context, eng engine.Engine, id string, spec engine.ExecSpec) (version, problem string, err error) {
	spec.Cmd = []string{"sh", "-c", "speca --version"}
	code, out, err := runExec(ctx, eng, id, spec)
	switch {
	case err != nil:
		return "", "", err
	case code == notFoundExitCode:
		return "", specver.ProblemNotFound, nil
	case code != 0:
		return "", fmt.Sprintf("speca --version: exit code %d", code), nil
	}
	v, err := specver.Parse(out)
	if err != nil {
		return "", err.Error(), nil
	}
	if !specver.Supported(v) {
		return v.String(), specver.Problem(v), nil
	}
	return v.String(), "", nil
}

// probeFailed is a probe that could not run: the error of an engine that
// does not answer, else the problem.
func probeFailed(err error) (Spec, error) {
	if errors.Is(err, engine.ErrUnreachable) {
		return Spec{}, err
	}
	return Spec{Problem: "the spec probe failed: " + err.Error()}, nil
}

// probeOutput bounds what an exec of the probe keeps of its output.
const probeOutput = 64 << 10

// runExec runs an exec to its end, its standard error merged into its
// output, and answers its exit code and the end of its output.
func runExec(ctx context.Context, eng engine.Engine, id string, spec engine.ExecSpec) (int, string, error) {
	spec.MergeStderr = true
	proc, err := eng.Exec(ctx, id, spec)
	if err != nil {
		return 0, "", err
	}
	_ = proc.Stdin().Close()
	data, _ := io.ReadAll(proc.Stdout())
	if len(data) > probeOutput {
		data = data[len(data)-probeOutput:]
	}
	code, err := proc.Wait()
	return code, string(data), err
}

// storeSpec writes the probe's findings on workspace id.
func storeSpec(ctx context.Context, q execer, id string, s Spec) error {
	_, err := q.ExecContext(ctx, `UPDATE outpost_workspaces SET spec_root = ?, spec_version = ?, spec_supported = ?, spec_problem = ?
		WHERE id = ?`, s.Root, s.Version, s.Supported, s.Problem, id)
	return err
}

// RecordSpecProblem records on workspace id what an item session found of
// its speca: the version, "" for none, and the problem; the spec root is
// kept.
func RecordSpecProblem(ctx context.Context, q execer, id, version, problem string) error {
	_, err := q.ExecContext(ctx, `UPDATE outpost_workspaces SET spec_version = ?, spec_supported = 0, spec_problem = ? WHERE id = ?`,
		version, problem, id)
	return err
}

// RecordSpecVersion records on workspace id the supported version of
// speca an item session found, clearing the problem one found before.
func RecordSpecVersion(ctx context.Context, q execer, id, version string) error {
	_, err := q.ExecContext(ctx, `UPDATE outpost_workspaces SET spec_version = ?, spec_supported = 1, spec_problem = ''
		WHERE id = ? AND (spec_version <> ? OR spec_supported = 0 OR spec_problem <> '')`, version, id, version)
	return err
}
