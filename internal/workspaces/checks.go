package workspaces

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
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

// ReasonPolicyLacksChecks is the reason of a Parley policy check that
// fails: the policy's default or a rule that does not block lacks one of
// Outpost's checks.
var ReasonPolicyLacksChecks = "the policy does not require " + strings.Join(hub.Checks, ", ") + "; register with adopt_policy"

// CheckError is a check that failed. Its text is "check <name> failed:
// <reason>".
type CheckError struct {
	Check  string
	Reason string
}

func (e *CheckError) Error() string { return "check " + e.Check + " failed: " + e.Reason }

// failed is err as the failure of the check: an error of a hub or engine
// that does not answer stays as it is, any other becomes a *CheckError
// with err's text as its reason.
func failed(check string, err error) error {
	if err == nil || errors.Is(err, hub.ErrUnreachable) || errors.Is(err, engine.ErrUnreachable) {
		return err
	}
	return &CheckError{Check: check, Reason: err.Error()}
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
// engine.ErrUnreachable.
func runChecks(ctx context.Context, eng engine.Engine, t target) (itemsPolicy, error) {
	if err := t.hub.Reachable(ctx); err != nil {
		return itemsPolicy{}, failed(CheckReachable, err)
	}
	if err := t.hub.FollowsOrigin(ctx, t.defaultBranch); err != nil {
		return itemsPolicy{}, failed(CheckDefaultBranch, err)
	}
	if err := health(ctx, eng, t); err != nil {
		return itemsPolicy{}, err
	}
	return policy(ctx, t)
}

// health clones the default branch's head into a new volume in a first
// container, which alone gets the hub's credential, then runs the health
// command with sh -c on the clone in a second container, without the
// credential, under the health timeout. The volume is removed whatever
// happens.
func health(ctx context.Context, eng engine.Engine, t target) error {
	volume := "outpost-health-" + uuid.NewString()
	if err := eng.CreateVolume(ctx, volume); err != nil {
		return failed(CheckHealth, err)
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
		Cmd:     []string{"git", "clone", "--depth", "1", "--branch", t.defaultBranch, t.hub.CloneURL(), Mount},
		Env:     t.hub.CloneEnv(),
		Volumes: volumes,
		Timeout: CloneTimeout,
	})
	if err != nil {
		return failed(CheckHealth, err)
	}
	if reason := outcome(res, CloneTimeout); reason != "" {
		return &CheckError{Check: CheckHealth, Reason: "clone: " + reason}
	}

	res, err = eng.Run(ctx, engine.RunSpec{
		Image:   t.image,
		Cmd:     []string{"sh", "-c", t.healthCommand},
		Volumes: volumes,
		Workdir: Mount,
		Timeout: t.healthTimeout,
	})
	if err != nil {
		return failed(CheckHealth, err)
	}
	if reason := outcome(res, t.healthTimeout); reason != "" {
		return &CheckError{Check: CheckHealth, Reason: reason}
	}
	return nil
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
// weak policy is accepted. On plain Git the policy is Outpost's own.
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
	}
	return allowed, nil
}
