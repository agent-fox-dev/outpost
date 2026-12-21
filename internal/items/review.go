package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// MaxReviewRounds is how many reviews a run of reviews holds: an
// objection before the last is revised, the last one asks the owner.
const MaxReviewRounds = 3

// The messages of the review.
const (
	msgUnreadable      = "the reviewer's answer could not be read"
	msgNoFindings      = "no findings to revise the package with"
	msgNoPackage       = "the item has no package"
	msgObjectedNoWhy   = "The reviewer objected without a finding."
	msgReviseNoComment = "The owner asked for a revision without a comment."
)

// The sources of a finding.
const (
	SourceReview = "review"
	SourcePerson = "person"
)

// reviewFirstLine begins the reviewer's prompt.
const reviewFirstLine = "Review the specification package"

func init() {
	steps[StepReviewer] = stepRun{turn: reviewerTurn, after: reviewerAfter}
	steps[StepRevision] = stepRun{turn: revisionTurn, after: revisionAfter}
}

// Finding is a finding of a findings file: an id, its source, its text,
// and what it concerns. A package's findings (af-spec's
// af-spec-findings.v1) have at most one of the criterion and the task; a
// version's (af-impl's af-impl-findings.v1) may have a file with a line,
// a criterion, and the output it was read from, never a task.
type Finding struct {
	ID        string `json:"id,omitempty"`
	Source    string `json:"source,omitempty"`
	Text      string `json:"text"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
	Task      int    `json:"task,omitempty"`
	Output    string `json:"output,omitempty"`
}

// Verdict is a reviewer's answer: agree or object, with its findings.
type Verdict struct {
	Verdict  string    `json:"verdict"`
	Findings []Finding `json:"findings"`
}

// ParseVerdict reads the first JSON object of text that decodes as a
// verdict: agree or object, with its findings.
func ParseVerdict(text string) (Verdict, error) {
	for i := strings.IndexByte(text, '{'); i >= 0; {
		var v Verdict
		if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&v); err == nil {
			if v.Verdict != "agree" && v.Verdict != "object" {
				return Verdict{}, fmt.Errorf("the verdict %q is neither agree nor object", v.Verdict)
			}
			return v, nil
		}
		next := strings.IndexByte(text[i+1:], '{')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return Verdict{}, errors.New("no JSON object of a verdict")
}

// reviewerTurn asks a fresh session to review the item's package against
// the item's text, answering one JSON verdict.
func reviewerTurn(_ context.Context, _ *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil {
		return Turn{}, errors.New(msgNoPackage)
	}
	n := s.item.Number
	prompt := reviewFirstLine + "\n\n" +
		fmt.Sprintf("A planner wrote the specification package %s, in the repository at %s, for the work item whose text is in %s.\n",
			pkg.SpecDir, agent.Workdir, itemFile(n)) +
		"Read the item's text and the package's prd.md, requirements.json and tasks.json. Check that the package specifies " +
		"what the item asks, no more and no less: every behaviour the item asks for has a criterion, every criterion has a " +
		"check that would show it, and the tasks deliver the criteria in an order that builds.\n" +
		"Change nothing in the repository.\n\n" +
		"Answer with one JSON object and nothing else:\n" +
		`{"verdict": "agree"|"object", "findings": [{"text": "<what is wrong and what to change>", "criterion": "<REQ-N.C, when one criterion is concerned>", "task": <the task's number, when one task is concerned>}]}` +
		"\nAgree, with no findings, when nothing needs changing; else object, with a finding for each change."
	return Turn{
		Prompt: prompt,
		Files:  map[string]string{itemFileName(n): itemText(s.item)},
		Role:   "reviewer",
	}, nil
}

// itemFileName is the name of item n's text file under FilesDir.
func itemFileName(n int64) string { return fmt.Sprintf("item-%d.md", n) }

// itemText is the content of an item's text file.
func itemText(it Item) string { return "# " + it.Title + "\n\n" + it.Text + "\n" }

// reviewerAfter reads the reviewer's verdict, asking a fresh session once
// more when it cannot be read, and acts on it.
func reviewerAfter(ctx context.Context, h *Handlers, s *session, text string) error {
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
	return h.reviewed(ctx, s, v)
}

// reviewed acts on the verdict of the item's review round: an objection
// before the last round is revised; an agreement without plan approval is
// activated; anything else asks the owner the plan decision.
func (h *Handlers) reviewed(ctx context.Context, s *session, v Verdict) error {
	it := s.item
	// The round is counted with its outcome: a review whose outcome
	// could not be stored is run again as the same round.
	round := it.ReviewRound + 1
	switch {
	case v.Verdict == "object" && round < MaxReviewRounds:
		findings := reviewFindings(round, v.Findings)
		return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if err := setRound(ctx, tx, it.Number, round); err != nil {
				return err
			}
			if err := setFindings(ctx, tx, it.Number, findings); err != nil {
				return err
			}
			if err := setDue(ctx, tx, it.Number, StepRevision); err != nil {
				return err
			}
			return addNotice(ctx, tx, it.Number, fmt.Sprintf("the reviewer objected in round %d with %d findings; a revision is due",
				round, len(findings)))
		})
	case v.Verdict == "agree" && !it.PlanApproval:
		return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if err := setRound(ctx, tx, it.Number, round); err != nil {
				return err
			}
			if err := setDue(ctx, tx, it.Number, StepActivation); err != nil {
				return err
			}
			return addNotice(ctx, tx, it.Number, "the reviewer agreed; the package is activated without a plan decision")
		})
	}
	return h.askPlan(ctx, s, v, round)
}

// setRound records in tx that item n's review round round has its
// outcome.
func setRound(ctx context.Context, tx *sql.Tx, n int64, round int) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_items SET review_round = ?, failed_step = '' WHERE number = ?`, round, n)
	return err
}

// reviewFindings are a review's findings as a package's findings file
// holds them: ids R<round>-<i>, source review, a finding's criterion kept
// and its task dropped when it names both, no file, line or output. An
// objection without findings gets one.
func reviewFindings(round int, found []Finding) []Finding {
	if len(found) == 0 {
		found = []Finding{{Text: msgObjectedNoWhy}}
	}
	out := make([]Finding, 0, len(found))
	for i, f := range found {
		f.ID, f.Source = fmt.Sprintf("R%d-%d", round, i+1), SourceReview
		if f.Criterion != "" {
			f.Task = 0
		}
		f.File, f.Line, f.Output = "", 0, ""
		out = append(out, f)
	}
	return out
}

// setFindings stores the findings the item's next revision is given.
func setFindings(ctx context.Context, tx *sql.Tx, n int64, findings []Finding) error {
	raw, err := json.Marshal(findings)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE outpost_items SET findings = ? WHERE number = ?`, string(raw), n)
	return err
}

// revisionTurn writes the item's findings as its next findings file and
// has the planner revise the package with them.
func revisionTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil {
		return Turn{}, errors.New(msgNoPackage)
	}
	var raw sql.NullString
	var count int
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT findings, findings_count FROM outpost_items WHERE number = ?`,
		s.item.Number).Scan(&raw, &count); err != nil {
		return Turn{}, err
	}
	var findings []Finding
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &findings) != nil || len(findings) == 0 {
		return Turn{}, errors.New(msgNoFindings)
	}
	s.findings = count + 1
	name := fmt.Sprintf("findings-%d.json", s.findings)
	data, err := json.MarshalIndent(findings, "", "  ")
	if err != nil {
		return Turn{}, err
	}
	if err := h.must(ctx, s, "clearing the last result", engine.ExecSpec{
		Cmd: []string{"rm", "-f", resultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}); err != nil {
		return Turn{}, err
	}
	prompt := fmt.Sprintf("/af-spec %s --unattended --findings %s/%s --no-activate --result %s", pkg.SpecDir, FilesDir, name, resultFile)
	notesText, err := deliverNotes(ctx, h, s.item.Number)
	if err != nil {
		return Turn{}, err
	}
	if notesText != "" {
		prompt += "\n\n" + notesText
	}
	return Turn{Prompt: prompt, Files: map[string]string{name: string(data) + "\n"}, Role: "planner"}, nil
}

// revisionAfter checks the revised package as a planner's, and then
// counts the findings file written and clears the findings given.
func revisionAfter(ctx context.Context, h *Handlers, s *session, text string) error {
	if err := plannerAfter(ctx, h, s, text); err != nil {
		return err
	}
	_, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_items SET findings_count = ?, findings = NULL, updated_at = ? WHERE number = ?`,
		s.findings, format(clock.From(ctx)()), s.item.Number)
	return err
}
