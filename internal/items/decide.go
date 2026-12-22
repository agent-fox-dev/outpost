package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// maxDecisionTitle is the longest title of a decision, in characters.
const maxDecisionTitle = 200

// The committer of Outpost's own commits on an item's branch.
const (
	committerName  = "Outpost"
	committerEmail = "outpost@outpost.invalid"
)

func init() {
	steps[StepActivation] = stepRun{check: activationCheck}
	decisions.OnAnswer("plan", onPlanAnswer)
}

// cut is s cut to max characters, the last one '…' when it was longer.
func cut(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// askPlan asks the item's owner the decision plan: the package, its draft
// change, opened at the first plan decision and kept for the later ones,
// the files its tasks touch with the protected paths they select, and
// the reviewer's verdict.
func (h *Handlers) askPlan(ctx context.Context, s *session, v Verdict, round int) error {
	it := s.item
	pkg := it.Package
	if pkg == nil {
		return errors.New(msgNoPackage)
	}
	title := pkg.Title
	if title == "" {
		title = it.Title
	}
	change, changeLine := h.draftChange(ctx, s, title)
	touches, err := h.touches(ctx, s, pkg.SpecDir)
	if err != nil {
		return err
	}
	protected, err := h.selected(ctx, it.WorkspaceID, touches)
	if err != nil {
		return err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Package: %s, %q (%s)", pkg.SpecDir, title, pkg.Status)
	if pkg.Head != "" {
		fmt.Fprintf(&b, " at %s", pkg.Head)
	}
	fmt.Fprintf(&b, "\nBranch: %s\nDraft change: %s\n", it.Branch, changeLine)
	b.WriteString("\nFiles its tasks touch:\n")
	writeList(&b, touches)
	b.WriteString("\nProtected paths these files select:\n")
	writeList(&b, protected)
	fmt.Fprintf(&b, "\nreviewer: %s (round %d of %d)\n", v.Verdict, round, MaxReviewRounds)
	if v.Verdict == "object" {
		b.WriteString("Findings left:\n")
		var left []string
		for _, f := range v.Findings {
			left = append(left, f.Text)
		}
		writeList(&b, left)
	}

	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := setRound(ctx, tx, it.Number, round); err != nil {
			return err
		}
		if change != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET change = ? WHERE number = ?`, jsonColumn(change), it.Number); err != nil {
				return err
			}
		}
		if err := Move(ctx, tx, it.Number, EventPlanned); err != nil {
			return err
		}
		if _, err := decisions.Create(ctx, tx, decisions.New{
			Kind: "plan", ItemRef: Ref(it.Number), To: it.OwnerID,
			Title: cut(fmt.Sprintf("Plan for item %d: %s", it.Number, title), maxDecisionTitle),
			Body:  b.String(),
		}); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, "the plan is ready for its owner's decision")
	})
}

// writeList writes the lines as a list, or "- none".
func writeList(b *strings.Builder, lines []string) {
	if len(lines) == 0 {
		b.WriteString("- none\n")
	}
	for _, l := range lines {
		b.WriteString("- " + l + "\n")
	}
}

// draftChange answers the item's draft change, opening it unless it has
// one, and the decision's line about it: the change only when it was
// opened now, to be stored.
func (h *Handlers) draftChange(ctx context.Context, s *session, title string) (*Change, string) {
	if c := s.item.Change; c != nil {
		return nil, changeLine(c)
	}
	source := ""
	if s.ws.Hub == hub.KindParley {
		source = s.ws.Repo + "--i" + strconv.FormatInt(s.item.Number, 10)
	}
	opened, err := s.hub.OpenDraftChange(ctx, hub.DraftChange{
		SourceWorkspace: source, Branch: s.item.Branch, Base: s.ws.DefaultBranch,
		Title: fmt.Sprintf("Item %d: %s", s.item.Number, title), Body: s.item.Text,
	})
	var ce *hub.CapabilityError
	switch {
	case errors.As(err, &ce):
		return nil, "none; " + ce.Reason + ", so the plan is on the branch " + s.item.Branch
	case err != nil:
		if nerr := AddNotice(ctx, h.DB.SqlDB, s.item.Number, "the draft change could not be opened: "+err.Error()); nerr != nil {
			h.log().Warn("items: adding a notice", "item", s.item.Number, "error", nerr)
		}
		return nil, "not opened: " + err.Error()
	}
	c := &Change{Number: opened.Number, URL: opened.URL, NodeID: opened.NodeID, Draft: true}
	return c, changeLine(c)
}

func changeLine(c *Change) string {
	line := "#" + strconv.Itoa(c.Number)
	if c.URL != "" {
		line += " " + c.URL
	}
	return line
}

// touches are the files the package's tasks touch, in the order its tasks
// name them, each once, read from the checked-out branch.
func (h *Handlers) touches(ctx context.Context, s *session, specDir string) ([]string, error) {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"cat", specDir + "/tasks.json"}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, withOutput(fmt.Sprintf("reading %s/tasks.json: exit code %d", specDir, code), out)
	}
	var plan struct {
		Tasks []struct {
			Touches []string `json:"touches"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		return nil, fmt.Errorf("reading %s/tasks.json: %w", specDir, err)
	}
	var files []string
	seen := map[string]bool{}
	for _, t := range plan.Tasks {
		for _, f := range t.Touches {
			if !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
	}
	return files, nil
}

// selected are the workspace's protected paths whose glob matches a file
// of files, each with its approver, or blocked.
func (h *Handlers) selected(ctx context.Context, workspaceID string, files []string) ([]string, error) {
	paths, err := workspaces.ProtectedPaths(ctx, h.DB.SqlDB, workspaceID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range paths {
		if !matchesAny(p.Glob, files) {
			continue
		}
		line := p.Glob
		switch {
		case p.Block:
			line += " (blocked)"
		case p.ApproverID != nil:
			line += " (approver: " + usernameOf(ctx, h.DB.SqlDB, *p.ApproverID) + ")"
		}
		if p.Origin == workspaces.OriginHub {
			line += ", the hub's rule"
		}
		out = append(out, line)
	}
	return out, nil
}

// matchesAny reports whether glob, a pattern of path.Match extended by
// **, matches a file of files.
func matchesAny(glob string, files []string) bool {
	for _, f := range files {
		if ok, err := doublestar.Match(glob, f); err == nil && ok {
			return true
		}
	}
	return false
}

// onPlanAnswer acts on the owner's answer to an item's plan decision:
// approve makes the activation due, revise a revision with the comment as
// a person's finding, starting a new run of reviews, abandon abandons.
func onPlanAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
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
	case "approve":
		// A reverted item's plan is approved by re-applying its change.
		if it, err := Load(ctx, h.DB.SqlDB, n); err == nil && it.State == StatePlanning && it.RevertedAt != "" {
			return h.reapply(ctx, it, by)
		}
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if it, err := Load(ctx, tx, n); err != nil || it.State != StatePlanning {
				return err
			}
			if err := setDue(ctx, tx, n, StepActivation); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, "the plan was approved by "+by+"; its activation is due")
		})
	case "revise":
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			it, err := Load(ctx, tx, n)
			if err != nil || it.State != StatePlanning {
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
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET review_round = 0 WHERE number = ?`, n); err != nil {
				return err
			}
			if err := Move(ctx, tx, n, EventRevised); err != nil {
				return err
			}
			if err := setDue(ctx, tx, n, StepRevision); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, "a revision was asked by "+by)
		})
	case "abandon":
		return h.abandon(ctx, n, a.By)
	}
	if err == nil {
		h.Wake()
	}
	return err
}

// activationCheck activates the item's package on its branch, in a
// session of its own that checked the spec version: speca's activation,
// committed as Outpost and pushed; the item is then ready.
func activationCheck(ctx context.Context, h *Handlers, s *session) error {
	if err := h.activate(ctx, s); err != nil {
		return errors.New("activation failed: " + err.Error())
	}
	return nil
}

// packageStatus is the status speca reads of package id on the session's
// working copy.
func (h *Handlers) packageStatus(ctx context.Context, s *session, id string) (string, error) {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"speca", id}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return "", err
	}
	var answer struct {
		OK     bool `json:"ok"`
		Result struct {
			Status string `json:"status"`
		} `json:"result"`
	}
	if code != 0 || json.Unmarshal([]byte(lastJSON(out)), &answer) != nil || !answer.OK {
		return "", withOutput(fmt.Sprintf("speca %s: exit code %d", id, code), out)
	}
	return answer.Result.Status, nil
}

func (h *Handlers) activate(ctx context.Context, s *session) error {
	pkg := s.item.Package
	if pkg == nil {
		return errors.New(msgNoPackage)
	}
	name := pkg.SpecID + "_" + pkg.SpecName
	status, err := h.packageStatus(ctx, s, pkg.SpecID)
	if err != nil {
		return err
	}
	// An activation run again after its push finds the package active on
	// the branch, and only records it.
	if status != "active" {
		if err := h.must(ctx, s, "speca", engine.ExecSpec{
			Cmd: []string{"speca", pkg.SpecID, "--status", "active"}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
		}); err != nil {
			return err
		}
		if err := h.must(ctx, s, "commit", engine.ExecSpec{
			Cmd: []string{"sh", "-c", `git add -A -- "$0" && git -c user.name="$1" -c user.email="$2" commit --quiet -m "$3"`,
				pkg.SpecDir, committerName, committerEmail, "chore: activate package " + name},
			Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
		}); err != nil {
			return err
		}
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `git push --quiet origin "HEAD:refs/heads/$0" && git fetch --quiet origin "+refs/heads/$0:refs/remotes/origin/$0"`,
			s.item.Branch},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		reason := strings.TrimSpace(engine.LastLines(out, failureLines))
		if reason == "" {
			reason = fmt.Sprintf("exit code %d", code)
		}
		return errors.New("push failed: " + reason)
	}
	code, out, err = h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"git", "rev-parse", "HEAD"}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return withOutput("reading the head", out)
	}
	active := *pkg
	active.Status, active.Head = "active", strings.TrimSpace(out)
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET package = ?, failed_step = '', updated_at = ? WHERE number = ?`,
			jsonColumn(&active), format(clock.From(ctx)()), s.item.Number); err != nil {
			return err
		}
		if err := Move(ctx, tx, s.item.Number, EventApproved); err != nil {
			return err
		}
		return addNotice(ctx, tx, s.item.Number, "package "+name+" is active on "+s.item.Branch+"; the item is ready")
	})
}
