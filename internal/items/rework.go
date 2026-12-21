package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/notes"
)

// The sources of a version's findings beside review and person.
const SourceGate = "gate"

// msgGateFinding is the text of a failed gate's finding, whose output is
// the gate's summary.
const msgGateFinding = "the gate failed"

// criterionID is a criterion's id as af-impl's findings take it.
var criterionID = regexp.MustCompile(`^REQ-[0-9]+\.[0-9]+$`)

// implFinding is a finding as af-impl's findings file, af-impl-findings.v1,
// takes it: no task, a line only with a file, a criterion only as REQ-N.C.
type implFinding struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Text      string `json:"text"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
	Output    string `json:"output,omitempty"`
}

// implFindings are the findings in af-impl's shape.
func implFindings(found []Finding) []implFinding {
	out := make([]implFinding, 0, len(found))
	for _, f := range found {
		g := implFinding{ID: f.ID, Source: f.Source, Text: f.Text, File: f.File, Output: f.Output}
		if g.Text == "" {
			g.Text = msgObjectedNoWhy
		}
		if f.File != "" && f.Line >= 1 {
			g.Line = f.Line
		}
		if criterionID.MatchString(f.Criterion) {
			g.Criterion = f.Criterion
		}
		out = append(out, g)
	}
	return out
}

// gateFindings are a version's gate findings: G<version>-1 with the gate's
// summary as its output when the gate failed, none otherwise.
func gateFindings(v *Version) []Finding {
	if v == nil || v.Gate != CheckFailed {
		return nil
	}
	return []Finding{{ID: fmt.Sprintf("G%d-1", v.Number), Source: SourceGate, Text: msgGateFinding, Output: v.GateSummary}}
}

// versionFindings are a review's findings of version n: ids R<n>-<i>,
// source review, each one's file, line and criterion kept and its task
// dropped. An objection without findings gets one.
func versionFindings(n int, found []Finding) []Finding {
	if len(found) == 0 {
		found = []Finding{{Text: msgObjectedNoWhy}}
	}
	out := make([]Finding, 0, len(found))
	for i, f := range found {
		out = append(out, Finding{ID: fmt.Sprintf("R%d-%d", n, i+1), Source: SourceReview, Text: f.Text, File: f.File, Line: f.Line,
			Criterion: f.Criterion})
	}
	return out
}

// reworkTurn writes the item's findings as its next findings file, the
// item's pending notes added as a person's findings N<k> (k the file's
// number) and marked delivered, and has the implementer answer them with
// af-impl's rework, unattended. A rework run again after it failed is
// given the same file: the notes it took stay among the item's findings,
// and the count of files written moves only when a rework is counted.
func reworkTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil || pkg.SpecDir == "" {
		return Turn{}, errors.New(msgNoPackage)
	}
	var findings []Finding
	var count int
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var raw sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT findings, findings_count FROM outpost_items WHERE number = ?`,
			s.item.Number).Scan(&raw, &count); err != nil {
			return err
		}
		if raw.Valid {
			if err := json.Unmarshal([]byte(raw.String), &findings); err != nil {
				return err
			}
		}
		pending, err := notes.Pending(ctx, tx, notes.Subject{Kind: notes.KindItem, Ref: Ref(s.item.Number)})
		if err != nil || len(pending) == 0 {
			return err
		}
		ids := make([]string, 0, len(pending))
		for i, note := range pending {
			id := fmt.Sprintf("N%d", count+1)
			if i > 0 {
				id = fmt.Sprintf("N%d-%d", count+1, i+1)
			}
			findings = append(findings, Finding{ID: id, Source: SourcePerson, Text: note.Text})
			ids = append(ids, note.ID)
		}
		if err := setFindings(ctx, tx, s.item.Number, findings); err != nil {
			return err
		}
		return notes.MarkDelivered(ctx, tx, ids, clock.From(ctx)())
	})
	if err != nil {
		return Turn{}, err
	}
	if len(findings) == 0 {
		return Turn{}, errors.New(msgNoReworkFindings)
	}
	s.findings = count + 1
	name := fmt.Sprintf("findings-%d.json", s.findings)
	data, err := json.MarshalIndent(implFindings(findings), "", "  ")
	if err != nil {
		return Turn{}, err
	}
	if err := h.must(ctx, s, "clearing the last result", engine.ExecSpec{
		Cmd: []string{"rm", "-f", implResultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}); err != nil {
		return Turn{}, err
	}
	prompt := fmt.Sprintf("/af-impl %s --unattended --rework %s/%s --result %s", pkg.SpecDir, FilesDir, name, implResultFile)
	return Turn{Prompt: prompt, Files: map[string]string{name: string(data) + "\n"}, Role: "implementer"}, nil
}

// startRework moves item n, reviewing, to its rework with the findings,
// in tx.
func startRework(ctx context.Context, tx *sql.Tx, n int64, findings []Finding, notice string) error {
	if err := setFindings(ctx, tx, n, findings); err != nil {
		return err
	}
	if err := Move(ctx, tx, n, EventRework); err != nil {
		return err
	}
	if err := setDue(ctx, tx, n, StepRework); err != nil {
		return err
	}
	return addNotice(ctx, tx, n, notice)
}
