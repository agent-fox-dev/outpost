package items

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// MsgImplementerRunning refuses to start an item's implementer while one
// runs or is due.
const MsgImplementerRunning = "an implementer session is already running"

// msgWorkspacePaused refuses to start an item of the paused workspace.
func msgWorkspacePaused(name string) string { return "workspace " + name + " is paused" }

// The steps of implementing and reviewing an item: the implementer
// builds its package, the gate and the code review check each version it
// pushes, and a rework answers their findings.
const (
	StepImplementer Step = "implementer"
	StepGate        Step = "gate"
	StepCodeReview  Step = "code_review"
	StepRework      Step = "rework"
)

// implResultFile is where the implementer's af-impl writes its result.
const implResultFile = FilesDir + "/af-impl-result.json"

func init() {
	stepStates[StepImplementer] = []string{StateReady, StateImplementing}
	stepStates[StepGate] = []string{StateReviewing}
	stepStates[StepCodeReview] = []string{StateReviewing}
	stepStates[StepRework] = []string{StateImplementing, StateReviewing}
	steps[StepImplementer] = stepRun{turn: implementerTurn}
}

// implement serves POST /items/:n/implement: the owner or an Admin starts
// the implementer of a ready item whose dependencies are finished on the
// default branch. It refuses, changing nothing, in this order: a held
// item with its *StateError, an item of a paused workspace 409
// "workspace <name> is paused", an item whose implementer runs or is due
// 409 MsgImplementerRunning, an item that is not ready its *StateError,
// and an item whose dependencies are not finished 409 "waiting for
// package <id>", read at once in a probe container. The item is then
// implementing, its implementer due, and the loop starts it.
func (h *Handlers) implement(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	it, err := h.ownerOrAdmin(c, me)
	if err != nil {
		return err
	}
	if it.Hold != "" {
		return answer(&StateError{Is: it.Hold})
	}
	ctx := c.Request().Context()
	var paused bool
	var name string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT paused, name FROM outpost_workspaces WHERE id = ?`, it.WorkspaceID).
		Scan(&paused, &name); err != nil {
		return err
	}
	if paused {
		return conflict(msgWorkspacePaused(name))
	}
	running, err := h.implementerRunning(ctx, it)
	if err != nil {
		return err
	}
	if running {
		return conflict(MsgImplementerRunning)
	}
	if _, _, err := Next(it.State, it.Hold, EventImplement); err != nil {
		return answer(err)
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	waiting, err := h.dependencies(ctx, it, ws, hb)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadGateway, firstLine(err.Error()))
	}
	if waiting != "" {
		return conflict(msgWaitingFor(waiting))
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := Move(ctx, tx, it.Number, EventImplement); err != nil {
			return err
		}
		if err := setDue(ctx, tx, it.Number, StepImplementer); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, "implementation started by "+me.Username)
	})
	if err != nil {
		return answer(err)
	}
	h.Wake()
	return h.answerItem(c, http.StatusAccepted, it.Number)
}

// implementerRunning reports whether an implementer or a rework of the
// item is due or runs: at most one runs at a time.
func (h *Handlers) implementerRunning(ctx context.Context, it Item) (bool, error) {
	if it.StepDue == StepImplementer || it.StepDue == StepRework {
		return true, nil
	}
	var running bool
	err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_item_sessions
		WHERE item_number = ? AND state = 'running' AND step IN (?, ?))`, it.Number, string(StepImplementer), string(StepRework)).Scan(&running)
	return running, err
}

// firstLine is the first line of s.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// implementerTurn records the item's base, unless it has one, and has the
// implementer run af-impl on the item's package unattended, without
// merging, with the item's pending notes after the command, which are
// delivered with it.
func implementerTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil || pkg.SpecDir == "" {
		return Turn{}, errors.New("the item has no package")
	}
	if err := h.recordBase(ctx, s); err != nil {
		return Turn{}, err
	}
	if err := h.must(ctx, s, "clearing the last result", engine.ExecSpec{
		Cmd: []string{"rm", "-f", implResultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}); err != nil {
		return Turn{}, err
	}
	prompt := fmt.Sprintf("/af-impl %s --unattended --no-merge --result %s", pkg.SpecDir, implResultFile)
	notesText, err := deliverNotes(ctx, h, s.item.Number)
	if err != nil {
		return Turn{}, err
	}
	if notesText != "" {
		prompt += "\n\n" + notesText
	}
	return Turn{Prompt: prompt, Role: "implementer"}, nil
}

// recordBase stores, when the item has none, the head of the item's
// branch as checked out for its first implementer as the commit its work
// is counted from: where the branch was made, or where planning left it.
func (h *Handlers) recordBase(ctx context.Context, s *session) error {
	if s.item.BaseSHA != "" {
		return nil
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"git", "rev-parse", "HEAD"}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return withOutput(fmt.Sprintf("reading the branch's head: exit code %d", code), out)
	}
	sha := strings.TrimSpace(out)
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_items SET base_sha = ? WHERE number = ? AND base_sha = ''`,
		sha, s.item.Number); err != nil {
		return err
	}
	s.item.BaseSHA = sha
	return nil
}
