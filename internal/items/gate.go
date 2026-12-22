package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// GateTimeout bounds the gate of a version by default.
const GateTimeout = 30 * time.Minute

// The gate's check on the hub, where its run happens in a session's
// container, and the longest summary it reports.
const (
	CheckGate       = "outpost-gate"
	gateDir         = VolumeMount + "/gate"
	gateStateDir    = VolumeMount + "/gate-state"
	maxCheckSummary = 2000
)

// The gate's summaries.
const (
	msgGatePassed  = "gate passed"
	msgGateFailed  = "gate failed"
	msgGateRunning = "gate running"
	msgGateNotRun  = "gate did not run: "
	msgGateTimeout = "timed out: "
	msgNoGateDue   = "no version of the item waits for its gate"
)

func init() {
	steps[StepGate] = stepRun{check: gateRun}
	decisions.OnAnswer("blocked", onBlockedAnswer)
}

// gateTimeout is the gate's timeout as speca takes it: whole minutes,
// rounded up.
func (h *Handlers) gateTimeout() string {
	d := h.Options.GateTimeout
	if d <= 0 {
		d = GateTimeout
	}
	return strconv.Itoa(max(1, int(math.Ceil(d.Minutes())))) + "m"
}

// gateRun gates the item's last version in the session's container, new
// for the gate: it reports the gate pending, checks the version out at
// gateDir, a fresh worktree, empties gateStateDir, where speca keeps its
// state, so that no earlier pass is reused, and runs the package's full
// gate there. The version's gate and its summary are recorded and
// reported, and its review is due.
func gateRun(ctx context.Context, h *Handlers, s *session) error {
	v, err := LatestVersion(ctx, h.DB.SqlDB, s.item.Number)
	if err != nil {
		return err
	}
	if v == nil || v.Gate != CheckPending {
		return errors.New(msgNoGateDue)
	}
	pkg := s.item.Package
	if pkg == nil {
		return errors.New(msgNoPackage)
	}
	h.reportCheck(ctx, s, v, CheckGate, hub.CheckPending, msgGateRunning)
	if err := h.must(ctx, s, "checking out the version", engine.ExecSpec{
		Cmd: []string{"sh", "-c", `rm -rf "$1" && git worktree prune && git worktree add --quiet --detach "$1" "$0" && rm -rf "$2" && mkdir -p "$2"`,
			v.SHA, gateDir, gateStateDir},
		Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}); err != nil {
		return err
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"speca", pkg.SpecID, "--gate", "full", "--timeout", h.gateTimeout()},
		Env: baseEnv(map[string]string{"XDG_STATE_HOME": gateStateDir}), Workdir: gateDir, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	status, summary := gateVerdict(code, out)
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, s.item.Number); err != nil || !ok {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_versions SET gate = ?, gate_summary = ? WHERE item_number = ? AND version = ?`,
			status, summary, s.item.Number, v.Number); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET failed_step = '' WHERE number = ?`, s.item.Number); err != nil {
			return err
		}
		if err := setDue(ctx, tx, s.item.Number, StepCodeReview); err != nil {
			return err
		}
		return addNotice(ctx, tx, s.item.Number, fmt.Sprintf("the gate of version %d %s", v.Number, status))
	})
	if err != nil {
		return err
	}
	h.reportCheck(ctx, s, v, CheckGate, status, summary)
	h.Wake()
	return nil
}

// gateAnswer is what speca --gate answers, as far as Outpost reads it.
type gateAnswer struct {
	Result *struct {
		Gate *struct {
			Verdict  string `json:"verdict"`
			Reason   string `json:"reason"`
			Commands []struct {
				ExitCode *int   `json:"exit_code"`
				Tail     string `json:"tail"`
			} `json:"commands"`
		} `json:"gate"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// gateVerdict is the gate's state and summary from speca's exit code and
// output: passed "gate passed" for the verdict pass; else failed, with
// the tail of the first command that failed (one the timeout ended has no
// exit code and is "timed out: " and its tail), the reason the gate did
// not run, or speca's own error when it gave no result. The summary keeps
// its last maxCheckSummary characters.
func gateVerdict(code int, out string) (string, string) {
	var a gateAnswer
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &a); err != nil {
		a = gateAnswer{}
		_ = json.Unmarshal([]byte(lastJSON(out)), &a)
	}
	if a.Result == nil || a.Result.Gate == nil {
		msg := ""
		if a.Error != nil {
			msg = firstLine(strings.TrimSpace(a.Error.Message))
		}
		if msg == "" {
			for _, line := range strings.Split(out, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					msg = line
					break
				}
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("exit code %d", code)
		}
		return CheckFailed, lastChars(msgGateNotRun+"speca: "+msg, maxCheckSummary)
	}
	g := a.Result.Gate
	switch g.Verdict {
	case "pass":
		return CheckPassed, msgGatePassed
	case "not_run":
		return CheckFailed, lastChars(msgGateNotRun+g.Reason, maxCheckSummary)
	}
	for _, c := range g.Commands {
		switch {
		case c.ExitCode == nil && c.Tail != "":
			return CheckFailed, lastChars(msgGateTimeout+c.Tail, maxCheckSummary)
		case c.ExitCode != nil && *c.ExitCode != 0:
			if c.Tail == "" {
				return CheckFailed, msgGateFailed
			}
			return CheckFailed, lastChars(c.Tail, maxCheckSummary)
		}
	}
	return CheckFailed, msgGateFailed
}

// lastChars is the last n characters of s, cut on a character boundary.
func lastChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// reportCheck reports the check's state on the version to the hub: on
// Parley on the change's version of it, which a version the hub gave
// none lacks, so that nothing is reported; on GitHub on its head. A hub
// that refuses the report leaves a notice.
func (h *Handlers) reportCheck(ctx context.Context, s *session, v *Version, name, status, summary string) {
	c := s.item.Change
	if s.hub != nil && s.ws.Hub == hub.KindParley && c != nil && v.HubVersion == nil {
		if _, err := h.askHubVersion(ctx, s.item, v); err != nil {
			h.log().Warn(msgHubVersionAskFailed, "item", s.item.Number, "error", err)
		}
	}
	if s.hub == nil || (s.ws.Hub == hub.KindParley && (c == nil || v.HubVersion == nil)) {
		return
	}
	check := hub.Check{SHA: v.SHA, Name: name, Status: status, Summary: summary}
	if c != nil {
		check.Change = c.Number
	}
	if v.HubVersion != nil {
		check.HubVersion = *v.HubVersion
	}
	if err := s.hub.ReportCheck(ctx, check); err != nil {
		if err := AddNotice(ctx, h.DB.SqlDB, s.item.Number, fmt.Sprintf("could not report %s: %s", name, firstLine(err.Error()))); err != nil {
			h.log().Warn("items: noting a check report that failed", "item", s.item.Number, "error", err)
		}
	}
}

// fetchDefault is a shell command fetching the default branch $1 of the
// workspace's own repository at $2 into defaultRef: on Parley the item's
// origin is its fork, whose default branch is not kept up to date.
const fetchDefault = `git fetch --quiet "$2" "+refs/heads/$1:refs/remotes/outpost-default/$1"`

// defaultRef is where fetchDefault leaves the default branch $1.
const defaultRef = `refs/remotes/outpost-default/$1`

// blockingPaths are the files the version at sha changes since it left
// the default branch that a protected path of the workspace blocks, each
// as "<file>: <glob>", the first matching rule's.
func (h *Handlers) blockingPaths(ctx context.Context, s *session, sha string) ([]string, error) {
	paths, err := workspaces.ProtectedPaths(ctx, h.DB.SqlDB, s.item.WorkspaceID)
	if err != nil {
		return nil, err
	}
	var rules []workspaces.ProtectedPath
	for _, p := range paths {
		if p.Block {
			rules = append(rules, p)
		}
	}
	if len(rules) == 0 {
		return nil, nil
	}
	upstream, err := hubCloneURL(ctx, s.hub)
	if err != nil {
		return nil, err
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", fetchDefault + ` && git diff --name-only "$(git merge-base "` + defaultRef + `" "$0")" "$0"`,
			sha, s.ws.DefaultBranch, upstream},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, withOutput(fmt.Sprintf("listing the version's files: exit code %d", code), out)
	}
	var lines []string
	for _, file := range strings.Split(strings.TrimSpace(out), "\n") {
		if file = strings.TrimSpace(file); file == "" {
			continue
		}
		for _, p := range rules {
			if matchesAny(p.Glob, []string{file}) {
				line := file + ": " + p.Glob
				if p.Origin == workspaces.OriginHub {
					line += ", the hub's rule"
				}
				lines = append(lines, line)
				break
			}
		}
	}
	return lines, nil
}

// blockedBody is the body of a blocked decision: each path the version
// touches that a protected path blocks, with the rule it matched.
func blockedBody(lines []string) string {
	return "The version touches paths that a protected path blocks:\n- " + strings.Join(lines, "\n- ")
}

// onBlockedAnswer acts on the owner's answer to a blocked decision:
// revise reworks the item with the comment as a person's finding, abandon
// abandons it, take_over hands it to its owner.
func onBlockedAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	if d.ItemRef == "" {
		return nil
	}
	h := handlersOf(ctx)
	if h == nil {
		return errors.New("no item handlers in the context")
	}
	n, err := strconv.ParseInt(d.ItemRef, 10, 64)
	if err != nil {
		return err
	}
	by := usernameOf(ctx, h.DB.SqlDB, a.By)
	switch a.Option {
	case "revise":
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			it, err := Load(ctx, tx, n)
			if err != nil || it.State != StateReviewing {
				return err
			}
			text := strings.TrimSpace(a.Comment)
			if text == "" {
				text = msgReviseNoComment
			}
			finding := Finding{ID: fmt.Sprintf("P%d", it.FindingsCount+1), Source: SourcePerson, Text: text}
			if err := setFindings(ctx, tx, n, []Finding{finding}); err != nil {
				return err
			}
			if err := Move(ctx, tx, n, EventRework); err != nil {
				return err
			}
			if err := setDue(ctx, tx, n, StepRework); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, "a revision was asked by "+by)
		})
		if err == nil {
			h.Wake()
		}
		return err
	case "abandon":
		return h.abandon(ctx, n, a.By)
	case "take_over":
		return h.takeOver(ctx, n, by)
	}
	return nil
}
