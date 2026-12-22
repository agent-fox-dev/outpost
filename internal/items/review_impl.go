package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The review's check on the hub, and how many objections in a row ask
// the item's owner.
const (
	CheckReview      = "outpost-review"
	MaxObjections    = 3
	kindDisagreement = "review_disagreement"
)

// The review's messages.
const (
	msgReviewRunning = "review running"
	msgReviewAgreed  = "the reviewer agreed"
	msgNoReviewDue   = "no version of the item waits for its review"
)

// versionReviewFirstLine begins a version reviewer's prompt.
const versionReviewFirstLine = "Review the implementation of the specification package"

func init() {
	steps[StepCodeReview] = stepRun{turn: codeReviewTurn, ended: codeReviewEnded}
	decisions.OnAnswer(kindDisagreement, onDisagreementAnswer)
}

// codeReviewTurn reports the item's last version's review pending and
// asks a fresh session to review the version's diff from where it left
// the default branch against the package, with the replies of a rework
// that changed nothing, answering one JSON verdict.
func codeReviewTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil {
		return Turn{}, errors.New(msgNoPackage)
	}
	v, err := LatestVersion(ctx, h.DB.SqlDB, s.item.Number)
	if err != nil {
		return Turn{}, err
	}
	if v == nil {
		return Turn{}, errors.New(msgNoReviewDue)
	}
	upstream, err := hubCloneURL(ctx, s.hub)
	if err != nil {
		return Turn{}, err
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", fetchDefault + ` && git merge-base "` + defaultRef + `" "$0"`, v.SHA, s.ws.DefaultBranch, upstream},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return Turn{}, err
	}
	if code != 0 {
		return Turn{}, withOutput(fmt.Sprintf("finding the version's merge base: exit code %d", code), out)
	}
	base := strings.TrimSpace(engine.LastLines(out, 1))
	var raw sql.NullString
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT review_replies FROM outpost_items WHERE number = ?`, s.item.Number).Scan(&raw); err != nil {
		return Turn{}, err
	}
	var replies []Reply
	if raw.Valid {
		_ = json.Unmarshal([]byte(raw.String), &replies)
	}
	h.reportCheck(ctx, s, v, CheckReview, hub.CheckPending, msgReviewRunning)
	prompt := versionReviewFirstLine + "\n\n" +
		fmt.Sprintf("An implementer implemented the specification package %s in the repository at %s. Review its version %s: "+
			"the diff `git diff %s %s`, from %s, where the work left the default branch %s.\n", pkg.SpecDir, agent.Workdir, v.SHA, base,
			v.SHA, base, s.ws.DefaultBranch) +
		"Read the package's prd.md, requirements.json and tasks.json, and the diff. Check that the version does what the package " +
		"asks, no more and no less: every criterion is met, its checks exist as tests, and nothing outside the package's tasks changed.\n" +
		"Change nothing in the repository.\n"
	if len(replies) > 0 {
		prompt += "\nThe implementer answered the last review's findings without changing the version:\n"
		for _, r := range replies {
			prompt += fmt.Sprintf("- %s (%s): %s\n", r.ID, r.Action, r.Text)
		}
	}
	prompt += "\nAnswer with one JSON object and nothing else:\n" +
		`{"verdict": "agree"|"object", "findings": [{"text": "<what is wrong and what to change>", "file": "<the file, when one file is concerned>", "line": <the line of file, when one line is>, "criterion": "<REQ-N.C, when one criterion is concerned>"}]}` +
		"\nAgree, with no findings, when nothing needs changing; else object, with a finding for each change."
	return Turn{Prompt: prompt, Role: "reviewer"}, nil
}

// codeReviewEnded reads the reviewer's verdict, asking a fresh session
// once more when it cannot be read, and acts on it.
func codeReviewEnded(ctx context.Context, h *Handlers, s *session, text string, turnErr error) error {
	if turnErr != nil {
		return turnErr
	}
	v, err := ParseVerdict(text)
	if err != nil {
		again, terr := h.agentTurn(ctx, s, s.turn)
		if terr != nil {
			return terr
		}
		if v, err = ParseVerdict(again); err != nil {
			return errors.New(msgUnreadable)
		}
	}
	return h.reviewedVersion(ctx, s, v)
}

// reviewSummary is a review's summary: its findings' texts, one a line,
// cut to their first maxCheckSummary characters.
func reviewSummary(findings []Finding) string {
	texts := make([]string, 0, len(findings))
	for _, f := range findings {
		texts = append(texts, f.Text)
	}
	r := []rune(strings.Join(texts, "\n"))
	if len(r) > maxCheckSummary {
		r = r[:maxCheckSummary]
	}
	return string(r)
}

// reviewedVersion records the review of the item's last version and acts
// on both its checks: an agreement on a version whose gate passed lands
// the item; the third objection in a row asks the owner; anything else
// reworks the item with the failed gate's and the review's findings.
func (h *Handlers) reviewedVersion(ctx context.Context, s *session, verdict Verdict) error {
	n := s.item.Number
	v, err := LatestVersion(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	if v == nil {
		return errors.New(msgNoReviewDue)
	}
	status, summary := CheckPassed, msgReviewAgreed
	var found []Finding
	if verdict.Verdict == "object" {
		found = versionFindings(v.Number, verdict.Findings)
		status, summary = CheckFailed, reviewSummary(found)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, n); err != nil || !ok {
			return err
		}
		var objections int
		if err := tx.QueryRowContext(ctx, `SELECT review_objections FROM outpost_items WHERE number = ?`, n).Scan(&objections); err != nil {
			return err
		}
		objections++
		if status == CheckPassed {
			objections = 0
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_versions SET review = ?, review_summary = ? WHERE item_number = ? AND version = ?`,
			status, summary, n, v.Number); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET review_objections = ?, review_replies = NULL, failed_step = ''
			WHERE number = ?`, objections, n); err != nil {
			return err
		}
		findings := append(gateFindings(v), found...)
		switch {
		case status == CheckPassed && v.Gate == CheckPassed:
			if err := Move(ctx, tx, n, EventPassed); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("both checks of version %d passed; the item lands", v.Number))
		case objections >= MaxObjections:
			if err := setFindings(ctx, tx, n, findings); err != nil {
				return err
			}
			if _, err := decisions.Create(ctx, tx, decisions.New{
				Kind: kindDisagreement, ItemRef: Ref(n), To: s.item.OwnerID,
				Title: fmt.Sprintf("The reviewer objected to item %d %d times in a row", n, objections),
				Body:  disagreementBody(v.Number, found),
			}); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("the reviewer objected to version %d, %d times in a row; the owner decides",
				v.Number, objections))
		}
		what := "the gate failed"
		switch {
		case status == CheckFailed && v.Gate == CheckFailed:
			what = "the gate failed and the reviewer objected"
		case status == CheckFailed:
			what = "the reviewer objected"
		}
		return startRework(ctx, tx, n, findings, fmt.Sprintf("%s on version %d with %d findings; a rework is due", what, v.Number, len(findings)))
	})
	if err != nil {
		return err
	}
	h.reportCheck(ctx, s, v, CheckReview, status, summary)
	h.Wake()
	return nil
}

// disagreementBody is the body of a review_disagreement: the last
// review's findings.
func disagreementBody(version int, found []Finding) string {
	body := fmt.Sprintf("The reviewer objected to version %d with:", version)
	for _, f := range found {
		where := ""
		if f.File != "" {
			where = " (" + f.File
			if f.Line > 0 {
				where += ":" + strconv.Itoa(f.Line)
			}
			where += ")"
		}
		body += "\n- " + f.ID + where + ": " + f.Text
	}
	return body
}

// onDisagreementAnswer acts on the owner's answer to a
// review_disagreement, which restarts the count of objections:
// side_with_reviewer reworks the item with the findings; side_with_implementer
// accepts the review, landing the item when the version's gate passed and
// else reworking it with the gate's findings alone; abandon abandons;
// take_over hands the item over.
func onDisagreementAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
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
	case "abandon":
		return h.abandon(ctx, n, a.By)
	case "take_over":
		return h.takeOver(ctx, n, by)
	case "side_with_reviewer", "side_with_implementer":
	default:
		return nil
	}
	v, err := LatestVersion(ctx, h.DB.SqlDB, n)
	if err != nil || v == nil {
		return err
	}
	accepted := "accepted by " + by
	acted := false
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		it, err := Load(ctx, tx, n)
		if err != nil || it.State != StateReviewing {
			return err
		}
		acted = true
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET review_objections = 0 WHERE number = ?`, n); err != nil {
			return err
		}
		if a.Option == "side_with_reviewer" {
			var raw sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT findings FROM outpost_items WHERE number = ?`, n).Scan(&raw); err != nil {
				return err
			}
			var findings []Finding
			if raw.Valid {
				_ = json.Unmarshal([]byte(raw.String), &findings)
			}
			return startRework(ctx, tx, n, findings, "the owner sided with the reviewer, "+by+"; a rework is due")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_versions SET review = ?, review_summary = ? WHERE item_number = ? AND version = ?`,
			CheckPassed, accepted, n, v.Number); err != nil {
			return err
		}
		if v.Gate == CheckPassed {
			if err := Move(ctx, tx, n, EventAccepted); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("version %d's review was %s; the item lands", v.Number, accepted))
		}
		return startRework(ctx, tx, n, gateFindings(v), fmt.Sprintf("version %d's review was %s; a rework of the gate's findings is due",
			v.Number, accepted))
	})
	if err != nil {
		return err
	}
	if acted && a.Option == "side_with_implementer" {
		h.reportOutside(ctx, n, v, CheckReview, CheckPassed, accepted)
	}
	h.Wake()
	return nil
}

// reportOutside reports a check's state on item n's version outside a
// session, with the workspace's hub, as reportCheck does in one.
func (h *Handlers) reportOutside(ctx context.Context, n int64, v *Version, name, status, summary string) {
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		h.log().Warn("items: reporting a check", "item", n, "error", err)
		return
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		h.log().Warn("items: reporting a check", "item", n, "error", err)
		return
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		h.log().Warn("items: reporting a check", "item", n, "error", err)
		return
	}
	h.reportCheck(ctx, &session{item: it, ws: ws, hub: hb}, v, name, status, summary)
}
