package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// git is a repository on a plain Git host, reached with git ls-remote. It
// keeps no policy, issues or CI: Outpost's own checks are the policy.
type git struct {
	spec Spec
}

func newGit(spec Spec) *git { return &git{spec: spec} }

// connectionFailures are the stderr texts of a git that could not reach
// the host.
var connectionFailures = []string{"Could not resolve host", "Failed to connect", "Connection refused", "timed out"}

// lsRemote runs git ls-remote --heads on the repository with CloneEnv,
// under the call deadline, and returns its standard output.
func (g *git) lsRemote(ctx context.Context, patterns ...string) (string, error) {
	ctx, cancel := withDeadline(ctx, callTimeout)
	defer cancel()
	// The host's credential helpers are not asked: the credential is the
	// workspace's, or none.
	args := append([]string{"-c", "credential.helper=", "ls-remote", "--heads", "--", g.spec.Repo}, patterns...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = g.env()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// git runs its transport in a child; the deadline ends both.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", &UnreachableError{Name: g.Name(), Reason: noAnswer(ctx)}
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return "", fmt.Errorf("running git ls-remote: %w", err)
	}
	line := lastLine(stderr.String())
	for _, f := range connectionFailures {
		if strings.Contains(line, f) {
			return "", &UnreachableError{Name: g.Name(), Reason: line}
		}
	}
	return "", fmt.Errorf("git ls-remote exited %d: %s", ee.ExitCode(), line)
}

// env is the process's environment without git configuration given
// through the environment, with no prompt for a credential, and with
// CloneEnv.
func (g *git) env() []string {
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
	for k, v := range g.CloneEnv() {
		env = append(env, k+"="+v)
	}
	return env
}

// lastLine is the last line of s that is not blank.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// Reachable lists the repository's branches.
func (g *git) Reachable(ctx context.Context) error {
	_, err := g.lsRemote(ctx)
	return err
}

// FollowsOrigin checks that the branch exists: the host is origin.
func (g *git) FollowsOrigin(ctx context.Context, branch string) error {
	ok, err := g.HasBranch(ctx, branch)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("branch %s not found", branch)
	}
	return nil
}

// HasBranch lists the branch with git ls-remote.
func (g *git) HasBranch(ctx context.Context, branch string) (bool, error) {
	out, err := g.lsRemote(ctx, "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if _, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && ref == "refs/heads/"+branch {
			return true, nil
		}
	}
	return false, nil
}

// CreateFork fails with ErrNoForks: plain Git has no forks.
func (g *git) CreateFork(context.Context, string) (string, error) { return "", ErrNoForks }

// OpenDraftChange answers a *CapabilityError: plain Git has no changes.
func (g *git) OpenDraftChange(context.Context, DraftChange) (Change, error) {
	return Change{}, &CapabilityError{Name: CapChanges, Reason: "Git has no changes"}
}

// CloneURL is the repository URL.
func (g *git) CloneURL() string { return g.spec.Repo }

// DefaultCredentialUser is the user name of a plain Git credential when
// none is given.
const DefaultCredentialUser = "git"

// CloneEnv gives git the credential as HTTP Basic with credential_user,
// DefaultCredentialUser by default; nothing without a credential.
func (g *git) CloneEnv() map[string]string {
	user := g.spec.CredentialUser
	if user == "" {
		user = DefaultCredentialUser
	}
	return basicHeaderEnv(user, g.spec.Credential)
}

// Policy is Outpost's own: its three checks, on every change.
func (g *git) Policy(context.Context) (Policy, error) {
	return Policy{Default: Requirement{Checks: slices.Clone(Checks), FreshChecks: true}}, nil
}

// Sync reads the branch's head: a plain repository follows no origin, so
// the branch is always up to date.
func (g *git) Sync(ctx context.Context, branch string) (SyncResult, error) {
	out, err := g.lsRemote(ctx, "refs/heads/"+branch)
	if err != nil {
		return SyncResult{}, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && ref == "refs/heads/"+branch {
			return SyncResult{Default: SyncUpToDate, Tip: sha}, nil
		}
	}
	return SyncResult{}, fmt.Errorf("branch %s not found", branch)
}

// Land lands nothing: Outpost merges and pushes on a plain repository.
func (g *git) Land(context.Context, Land) (Landed, error) { return Landed{}, ErrLandHere }

// ChangeLanded answers "": Git has no changes, and Outpost's own merge
// there is idempotent.
func (g *git) ChangeLanded(context.Context, int) (string, error) { return "", nil }

// AdoptPolicy writes nothing: the policy is Outpost's own.
func (g *git) AdoptPolicy(context.Context) error { return nil }

// WriteRule writes nothing: a protected path is enforced by Outpost alone.
func (g *git) WriteRule(context.Context, Rule) error { return nil }

// RemoveRule writes nothing, as WriteRule.
func (g *git) RemoveRule(context.Context, string) error { return nil }

// Issues fails: plain Git has none.
func (g *git) Issues(context.Context) ([]Issue, error) {
	return nil, &CapabilityError{Name: CapIssues, Reason: ReasonNoIssues}
}

// CommentIssue answers a *CapabilityError: plain Git has no issues.
func (g *git) CommentIssue(context.Context, int, string) error {
	return &CapabilityError{Name: CapIssues, Reason: ReasonNoIssues}
}

// CloseIssue answers a *CapabilityError: plain Git has no issues.
func (g *git) CloseIssue(context.Context, int, string) error {
	return &CapabilityError{Name: CapIssues, Reason: ReasonNoIssues}
}

// Issue answers a *CapabilityError: plain Git has no issues.
func (g *git) Issue(context.Context, int64) (Issue, error) {
	return Issue{}, &CapabilityError{Name: CapIssues, Reason: ReasonNoIssues}
}

// Capabilities: plain Git has no issues, no CI and no forks.
func (g *git) Capabilities() map[string]Capability {
	return map[string]Capability{
		CapIssues: {Available: false, Reason: ReasonNoIssues},
		CapCI:     {Available: false, Reason: ReasonNoCI},
		CapForks:  {Available: false, Reason: ReasonNoForks},
	}
}

// Guarantee is GuaranteeGit.
func (g *git) Guarantee() string { return GuaranteeGit }

// Name is the repository URL.
func (g *git) Name() string { return g.spec.Repo }

// ResolveRef answers a *CapabilityError: plain Git reports no CI, and a
// CI wait is all a ref is resolved for.
func (g *git) ResolveRef(context.Context, string, string) (string, error) {
	return "", &CapabilityError{Name: CapCI, Reason: ReasonNoCI}
}

// CIStatus answers a *CapabilityError: plain Git reports no CI.
func (g *git) CIStatus(context.Context, CIRef) (CIResult, error) {
	return CIResult{}, &CapabilityError{Name: CapCI, Reason: ReasonNoCI}
}

// ChangeVersion answers nil: Git has no changes.
func (g *git) ChangeVersion(context.Context, int, string) (*int, error) { return nil, nil }

// MarkReady does nothing: Git has no changes.
func (g *git) MarkReady(context.Context, Change) error { return nil }

// ReportCheck records nothing: Git has no checks.
func (g *git) ReportCheck(context.Context, Check) error { return nil }

// Revert answers ErrRevertHere: Outpost makes the revert commit itself.
func (g *git) Revert(context.Context, int) (Change, error) { return Change{}, ErrRevertHere }

// AbandonChange does nothing: Git has no changes.
func (*git) AbandonChange(context.Context, int) error { return nil }

// PushDefault answers PushNotNeeded: the repository is origin.
func (*git) PushDefault(context.Context, string) (string, error) { return PushNotNeeded, nil }
