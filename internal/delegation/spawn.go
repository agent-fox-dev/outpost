package delegation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/mcp"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// SpawnsPerDay is how many children a team's tasks may spawn in a UTC
// day by default.
const SpawnsPerDay = 50

// maxBrief is the most bytes of a brief.
const maxBrief = 100000

// The refusals of a spawn.
const (
	MsgBadBrief        = "brief must be 1 to 100000 bytes"
	MsgOnlySession     = "only a session may spawn"
	MsgChildSpawn      = "a spawned task cannot spawn"
	MsgPushFirst       = "push a starting commit first"
	MsgItemUnderAuto   = "a work item runs in full mode; the parent is auto"
	MsgCodexUnderAuto  = "codex runs only in full; the parent is auto"
	MsgItemsFull       = "items run in full mode"
	ActionSpawn        = "task.spawn"
	msgOtherRepository = "the starting commit is not in workspace %s"
	msgSpawnLimit      = "spawn limit reached; resets at %s"
)

// The kinds of child.
const (
	childTask = "task"
	childItem = "item"
)

// ChildMode is the mode of a spawned child of the kind (task or item),
// with the agent and the asked mode ("" for none), under a parent in
// parentMode. An auto parent's rule comes first: its child task runs auto
// and it may have no child that runs in full (409). Then the child's own:
// an item runs in full (asking auto is 400), a task in the mode asked or
// its agent's default, codex never auto (400).
func ChildMode(parentMode, agentName, kind, asked string) (string, error) {
	if parentMode == tasks.ModeAuto {
		switch {
		case kind == childItem:
			return "", refusal(http.StatusConflict, MsgItemUnderAuto)
		case agentName == accounts.AgentCodex:
			return "", refusal(http.StatusConflict, MsgCodexUnderAuto)
		}
		return tasks.ModeAuto, nil
	}
	switch {
	case kind == childItem && asked == tasks.ModeAuto:
		return "", refusal(http.StatusBadRequest, MsgItemsFull)
	case kind == childItem:
		return tasks.ModeFull, nil
	case agentName == accounts.AgentCodex && asked == tasks.ModeAuto:
		return "", refusal(http.StatusBadRequest, tasks.MsgCodexAuto)
	case asked != "":
		return asked, nil
	case agentName == accounts.AgentCodex:
		return tasks.ModeFull, nil
	}
	return tasks.ModeAuto, nil
}

// Child is a spawn's answer.
type Child struct {
	Kind    string `json:"kind"`
	Number  int64  `json:"number"`
	Parent  Ref    `json:"parent"`
	Owner   Person `json:"owner"`
	BaseSHA string `json:"base_sha"`
}

// Ref names a task or an item.
type Ref struct {
	Kind   string `json:"kind"`
	Number int64  `json:"number"`
}

// parentTask is what a spawn reads of its parent.
type parentTask struct {
	number                                      int64
	workspaceID, baseBranch, agent, model, mode string
	ownerID, parentKind                         string
}

// target is the workspace a child goes to.
type target struct {
	id, name, hub, repo, hubURL string
	specRoot, itemsAllowed      bool
	itemsReason                 string
}

// spawnRequest is a spawn's body, once read.
type spawnRequest struct {
	brief, workspace, agent, model, mode string
}

// readSpawn reads the body: brief 1 to 100000 bytes, then the optional
// strings.
func readSpawn(c echo.Context) (spawnRequest, error) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(c.Request().Body).Decode(&raw); err != nil {
		return spawnRequest{}, refusal(http.StatusBadRequest, MsgBadBrief)
	}
	var r spawnRequest
	str := func(key string, dst *string) bool {
		v, ok := raw[key]
		if !ok || string(v) == "null" {
			return true
		}
		return json.Unmarshal(v, dst) == nil
	}
	if !str("brief", &r.brief) || len(r.brief) < 1 || len(r.brief) > maxBrief {
		return r, refusal(http.StatusBadRequest, MsgBadBrief)
	}
	for key, dst := range map[string]*string{"workspace": &r.workspace, "agent": &r.agent, "model": &r.model, "mode": &r.mode} {
		if !str(key, dst) {
			return r, refusal(http.StatusBadRequest, key+" must be a string")
		}
	}
	return r, nil
}

// agentOf is the child's agent and model: those asked, checked, else the
// parent p's; a mode asked must be auto or full.
func (r spawnRequest) agentOf(p parentTask) (string, string, error) {
	agentName, model := p.agent, p.model
	if r.agent != "" {
		if !accounts.ValidAgent(r.agent) {
			return "", "", refusal(http.StatusBadRequest, "unknown agent "+r.agent)
		}
		agentName = r.agent
	}
	if r.model != "" {
		if utf8.RuneCountInString(r.model) > 128 {
			return "", "", refusal(http.StatusBadRequest, tasks.MsgBadModel)
		}
		model = r.model
	}
	if r.mode != "" && r.mode != tasks.ModeAuto && r.mode != tasks.ModeFull {
		return "", "", refusal(http.StatusBadRequest, tasks.MsgBadPermMode)
	}
	return agentName, model, nil
}

// spawn serves POST /tasks/:n/spawn: the session of task n makes a child
// from the head it pushed. The checks run in order: the brief, the caller,
// the agent and model, the workspace and whether it takes items, the
// pushed commit, the workspace's repository, the mode, the day's limit.
func (h *Handlers) spawn(c echo.Context) error {
	req, err := readSpawn(c)
	if err != nil {
		return err
	}
	n, err := number(c)
	if err != nil {
		return err
	}
	if s, ok := sessions.TaskOf(c); !ok || s != n {
		return refusal(http.StatusForbidden, MsgOnlySession)
	}
	ctx := c.Request().Context()
	db := h.DB.SqlDB
	p, err := loadParent(ctx, db, n)
	if err != nil {
		return err
	}
	if p.parentKind != "" {
		return refusal(http.StatusForbidden, MsgChildSpawn)
	}
	agentName, model, err := req.agentOf(p)
	if err != nil {
		return err
	}
	from, err := loadTarget(ctx, db, p.workspaceID)
	if err != nil {
		return err
	}
	to := from
	if req.workspace != "" {
		if to, err = loadTarget(ctx, db, req.workspace); err != nil {
			return err
		}
	}
	kind := childTask
	if to.specRoot {
		kind = childItem
		if !to.itemsAllowed {
			return refusal(http.StatusConflict, to.itemsReason)
		}
	}
	base, err := tasks.PushedHead(ctx, n)
	if errors.Is(err, tasks.ErrNoStartingCommit) {
		return refusal(http.StatusConflict, MsgPushFirst)
	}
	if err != nil {
		return err
	}
	if to.hub != from.hub || to.repo != from.repo || to.hubURL != from.hubURL {
		return refusal(http.StatusConflict, fmt.Sprintf(msgOtherRepository, to.name))
	}
	mode, err := ChildMode(p.mode, agentName, kind, req.mode)
	if err != nil {
		return err
	}
	owner, err := loadOwner(ctx, db, n)
	if err != nil {
		return err
	}
	actor := audit.Actor{Kind: audit.ActorMember, ID: owner.ID}
	child := Child{Kind: kind, Parent: Ref{Kind: KindTask, Number: n}, Owner: owner, BaseSHA: base}
	counted := func(tx *sql.Tx, m int64) error {
		if err := h.count(ctx, tx); err != nil {
			return err
		}
		at, _ := now(ctx)
		return audit.Record(ctx, tx, audit.Entry{
			At: at, Actor: actor, Action: ActionSpawn, SubjectKind: kind, SubjectID: strconv.FormatInt(m, 10),
			Details: map[string]any{"parent": map[string]any{"kind": KindTask, "number": n}, "child": map[string]any{"kind": kind, "number": m}},
		})
	}
	if kind == childTask {
		child.Number, err = tasks.Create(ctx, tasks.CreateSpec{
			Owner: owner.ID, Workspace: to.id, Agent: agentName, Model: model, Prompt: req.brief,
			BaseBranch: p.baseBranch, Mode: mode, ParentKind: tasks.KindParentTask, Parent: n, BaseSHA: base, Also: counted,
		})
	} else {
		err = events.WithTx(ctx, db, func(tx *sql.Tx) error {
			var err error
			child.Number, err = items.Create(ctx, tx, items.CreateSpec{
				Workspace: to.id, Title: briefTitle(req.brief), Text: req.brief, Owner: owner.ID, Parent: n, BaseSHA: base,
			})
			if err != nil {
				return err
			}
			return counted(tx, child.Number)
		})
		items.WakeFrom(ctx)
	}
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, child)
}

// count takes one of the day's spawns of the team in tx, refusing with
// 429 once SpawnsPerDay were taken.
func (h *Handlers) count(ctx context.Context, tx *sql.Tx) error {
	limit := h.SpawnsPerDay
	if limit <= 0 {
		limit = SpawnsPerDay
	}
	at, _ := now(ctx)
	day := at.UTC().Format(time.DateOnly)
	var taken int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT count FROM outpost_spawn_counts WHERE team = ? AND day = ?), 0)`,
		h.TeamID, day).Scan(&taken); err != nil {
		return err
	}
	if taken >= limit {
		y, m, d := at.UTC().Date()
		reset := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
		return refusal(http.StatusTooManyRequests, fmt.Sprintf(msgSpawnLimit, reset.Format(time.RFC3339)))
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outpost_spawn_counts (team, day, count) VALUES (?, ?, 1)
		ON CONFLICT (team, day) DO UPDATE SET count = count + 1`, h.TeamID, day)
	return err
}

// briefTitle is an item's title from its brief: the first line that is
// not blank, trimmed and cut to 200 characters.
func briefTitle(brief string) string {
	for line := range strings.SplitSeq(brief, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if utf8.RuneCountInString(line) > items.MaxTitle {
				line = string([]rune(line)[:items.MaxTitle])
			}
			return line
		}
	}
	return ""
}

// loadParent reads task n as a spawn's parent.
func loadParent(ctx context.Context, q querier, n int64) (parentTask, error) {
	p := parentTask{number: n}
	err := q.QueryRowContext(ctx, `SELECT workspace_id, base_branch, agent, model, mode, owner_id, COALESCE(parent_kind, '')
		FROM outpost_tasks WHERE number = ?`, n).Scan(&p.workspaceID, &p.baseBranch, &p.agent, &p.model, &p.mode, &p.ownerID, &p.parentKind)
	if errors.Is(err, sql.ErrNoRows) {
		return p, refusal(http.StatusNotFound, tasks.MsgTaskNotFound)
	}
	return p, err
}

// loadOwner reads the owner of task n now.
func loadOwner(ctx context.Context, q querier, n int64) (Person, error) {
	var p Person
	err := q.QueryRowContext(ctx, `SELECT u.id, u.username FROM outpost_tasks t JOIN users u ON u.id = t.owner_id
		WHERE t.number = ?`, n).Scan(&p.ID, &p.Username)
	return p, err
}

// loadTarget reads the workspace ref, an id or a name.
func loadTarget(ctx context.Context, q querier, ref string) (target, error) {
	var w target
	err := q.QueryRowContext(ctx, `SELECT id, name, hub, repo, hub_url, spec_root, items_allowed, items_reason
		FROM outpost_workspaces WHERE id = ? OR name = ? ORDER BY id = ? DESC LIMIT 1`, ref, ref, ref).
		Scan(&w.id, &w.name, &w.hub, &w.repo, &w.hubURL, &w.specRoot, &w.itemsAllowed, &w.itemsReason)
	if errors.Is(err, sql.ErrNoRows) {
		return w, refusal(http.StatusNotFound, workspaces.MsgNotFound)
	}
	return w, err
}

// taskResult sends a spawned task's first result to its parent, once.
func taskResult(ctx context.Context, n int64, text string) {
	db := tasks.DB(ctx)
	if db == nil {
		return
	}
	var parent int64
	err := events.WithTx(ctx, db, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(parent, 0) FROM outpost_tasks
			WHERE number = ? AND parent_kind = 'task' AND result_sent = 0`, n).Scan(&parent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET result_sent = 1 WHERE number = ?`, n)
		return err
	})
	if err != nil || parent == 0 {
		return
	}
	if err := tasks.SendSystem(ctx, parent, fmt.Sprintf("Result of task %d: %s", n, text), "a child's result"); err != nil {
		unsent(ctx, db, "tasks", n, err)
	}
}

// unsent logs a child's result that could not be sent to its parent and
// marks it unsent, so that the child's next result is sent instead.
func unsent(ctx context.Context, db *sql.DB, table string, n int64, err error) {
	slog.Warn("sending a child's result to its parent", "child", table+" "+strconv.FormatInt(n, 10), "error", err)
	if _, rerr := db.ExecContext(ctx, `UPDATE outpost_`+table+` SET result_sent = 0 WHERE number = ?`, n); rerr != nil {
		slog.Warn("marking a child's result unsent", "child", table+" "+strconv.FormatInt(n, 10), "error", rerr)
	}
}

// itemMoved hands a spawned item's move into ready, done or abandoned to
// a goroutine: the callback runs inside the moving transaction, and the
// goroutine's own write waits for it to commit.
func itemMoved(ctx context.Context, n int64, _, to, _ string) {
	if to != items.StateReady && to != items.StateDone && to != items.StateAbandoned {
		return
	}
	db := tasks.DB(ctx)
	if db == nil {
		return
	}
	go itemResult(context.WithoutCancel(ctx), db, n, to)
}

// itemResult sends a spawned item's first result, its state to, to its
// parent once, while the item is still in that state.
func itemResult(ctx context.Context, db *sql.DB, n int64, to string) {
	var parent int64
	err := events.WithTx(ctx, db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outpost_items SET result_sent = 1
			WHERE number = ? AND parent_kind = 'task' AND result_sent = 0 AND state = ?`, n, to)
		if err != nil {
			return err
		}
		if changed, err := res.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT parent FROM outpost_items WHERE number = ?`, n).Scan(&parent)
	})
	if err != nil || parent == 0 {
		return
	}
	if err := tasks.SendSystem(ctx, parent, fmt.Sprintf("Result of item %d: %s", n, to), "a child's result"); err != nil {
		unsent(ctx, db, "items", n, err)
	}
}

func init() {
	tasks.OnResult(taskResult)
	items.OnState(itemMoved)
	mcp.MustRegister(mcp.Tool{
		Name: "spawn_task",
		Description: "Make a child of this task from the head its branch pushed: a work item from the brief on a " +
			"workspace with a spec root, else a task on a new branch at that commit, owned by this task's owner. " +
			"Push a commit of your own first. The child's first result comes back as a message.",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"number":    {Type: mcp.Integer, Description: "This task's number.", Required: true},
			"brief":     {Type: mcp.String, Description: "What the child is to do, 1 to 100000 bytes.", Required: true},
			"workspace": {Type: mcp.String, Description: "A workspace of the same repository, by id or name; this task's by default."},
			"agent":     {Type: mcp.String, Description: "claude-code or codex; this task's by default."},
			"model":     {Type: mcp.String, Description: "The child's model; this task's by default."},
			"mode":      {Type: mcp.String, Description: "auto or full."},
		}),
		Method: http.MethodPost, Path: "/tasks/{number}/spawn",
	})
}
