package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The states of a version's checks: the gate is pending, passed, failed
// or blocked, the review pending, passed, failed or skipped.
const (
	CheckPending  = "pending"
	CheckPassed   = "passed"
	CheckFailed   = "failed"
	GateBlocked   = "blocked"
	ReviewSkipped = "skipped"
)

// The reasons an implementer or a rework session ends without a version.
const (
	msgImplNoResult        = "the implementer left no result"
	msgReworkGateFails     = "the rework changed nothing and the gate still fails"
	msgReworkStillBlocked  = "the rework changed nothing and the version is still blocked"
	msgNoReworkFindings    = "no findings to rework the item with"
	outcomeNothingChanged  = "nothing_changed"
	subtypeMaxTurns        = "error_max_turns"
	countDir               = VolumeMount + "/count"
	hubVersionTicks        = 3
	msgHubVersionAskFailed = "items: asking the hub for a change's version"
)

func msgNoNewVersion(branch string) string { return "no new version on " + branch }

func msgTaskNotDone(id int) string { return fmt.Sprintf("task %d is not done", id) }

func init() {
	steps[StepImplementer] = stepRun{turn: implementerTurn, ended: countEnded}
	steps[StepRework] = stepRun{turn: reworkTurn, ended: countEnded}
	decisions.OnAnswer("session_limit", onSessionFailed)
}

// Version is a version Outpost counted of an item's branch: its number,
// its head, on Parley the change's version of it, and its gate and review
// with the summaries reported with them.
type Version struct {
	Number        int    `json:"version"`
	SHA           string `json:"sha"`
	HubVersion    *int   `json:"hub_version"`
	Gate          string `json:"gate"`
	GateSummary   string `json:"gate_summary"`
	Review        string `json:"review"`
	ReviewSummary string `json:"review_summary"`
	CreatedAt     string `json:"created_at"`
	// hubVersionAsks is how often the hub was asked again for the
	// version, -1 when none is awaited.
	hubVersionAsks int
}

const versionColumns = `version, sha, hub_version, hub_version_asks, gate, gate_summary, review, review_summary, created_at`

func scanVersion(row interface{ Scan(...any) error }) (Version, error) {
	var v Version
	var hv sql.NullInt64
	if err := row.Scan(&v.Number, &v.SHA, &hv, &v.hubVersionAsks, &v.Gate, &v.GateSummary, &v.Review, &v.ReviewSummary,
		&v.CreatedAt); err != nil {
		return Version{}, err
	}
	if hv.Valid {
		n := int(hv.Int64)
		v.HubVersion = &n
	}
	return v, nil
}

// Versions are item n's versions, the first first.
func Versions(ctx context.Context, q Querier, n int64) ([]Version, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+versionColumns+` FROM outpost_item_versions WHERE item_number = ? ORDER BY version`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// LatestVersion is item n's last version, nil before the first.
func LatestVersion(ctx context.Context, q Querier, n int64) (*Version, error) {
	v, err := scanVersion(q.QueryRowContext(ctx, `SELECT `+versionColumns+` FROM outpost_item_versions
		WHERE item_number = ? ORDER BY version DESC LIMIT 1`, n))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// listVersions serves GET /items/:n/versions: the item's versions as a
// JSON array, the first first.
func (h *Handlers) listVersions(c echo.Context) error {
	n, err := number(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if _, err := Load(ctx, h.DB.SqlDB, n); err != nil {
		return answer(err)
	}
	out, err := Versions(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

// reworkTurn writes the item's findings as its next findings file and has
// the implementer answer them with af-impl's rework, unattended. A rework
// run again after it failed is given the same file: the count of files
// written moves only when a rework is counted.
func reworkTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	pkg := s.item.Package
	if pkg == nil || pkg.SpecDir == "" {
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
		return Turn{}, errors.New(msgNoReworkFindings)
	}
	s.findings = count + 1
	name := fmt.Sprintf("findings-%d.json", s.findings)
	data, err := json.MarshalIndent(findings, "", "  ")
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

// afImplResult is what af-impl's result file says, as far as Outpost
// reads it.
type afImplResult struct {
	Outcome string `json:"outcome"`
	Pushed  bool   `json:"pushed"`
	Head    string `json:"head"`
}

// limitReached is an implementer or rework session that reached the
// agent's turn limit and left no version: its owner is asked
// session_limit, with the reason.
type limitReached struct{ reason string }

func (e *limitReached) Error() string { return e.reason }

// countEnded counts what an implementer or a rework session left on the
// hub, once its agent's turn ended, whatever the turn answered. When
// af-impl's result says it pushed, Outpost pushes the head it names with
// the hub's credential; then it fetches the item's branch. A head that is
// the last version's (the base before the first) is no version: the
// implementer left no result when there is no result file, else there is
// no new version, save for a rework that changed nothing, which is
// reviewed again when the last version's gate passed. Another head is
// checked with speca in a fresh worktree, and a task pending or in
// progress, the first by id, is no version either. Without a version the
// session fails: session_limit when the agent reached its turn limit,
// else session_failed with the turn's error or the reason. A version is
// recorded, and the item reviews it.
func countEnded(ctx context.Context, h *Handlers, s *session, _ string, turnErr error) error {
	var failed *turnFailed
	maxTurns := errors.As(turnErr, &failed) && failed.subtype == subtypeMaxTurns
	res, hasResult, err := h.implResult(ctx, s)
	if err != nil {
		return err
	}
	if hasResult && res.Pushed && res.Head != "" {
		if err := h.must(ctx, s, "push", engine.ExecSpec{
			Cmd: []string{"git", "push", "--quiet", "origin", res.Head + ":refs/heads/" + s.item.Branch},
			Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
		}); err != nil {
			return err
		}
	}
	head, err := h.fetchBranch(ctx, s)
	if err != nil {
		return err
	}
	last, err := LatestVersion(ctx, h.DB.SqlDB, s.item.Number)
	if err != nil {
		return err
	}
	from := s.item.BaseSHA
	if last != nil {
		from = last.SHA
	}
	var reason string
	switch {
	case head == from && s.step == StepRework && hasResult && res.Outcome == outcomeNothingChanged && last != nil && !maxTurns:
		return h.unchangedRework(ctx, s, last)
	case head == from && !hasResult:
		reason = msgImplNoResult
	case head == from:
		reason = msgNoNewVersion(s.item.Branch)
	default:
		open, err := h.openTask(ctx, s, head)
		if err != nil {
			return err
		}
		if open > 0 {
			reason = msgTaskNotDone(open)
		}
	}
	switch {
	case reason == "":
		return h.recordVersion(ctx, s, head)
	case maxTurns:
		return &limitReached{reason: reason}
	case turnErr != nil:
		return turnErr
	}
	return errors.New(reason)
}

// implResult reads af-impl's result file, and whether there is one that
// reads.
func (h *Handlers) implResult(ctx context.Context, s *session) (afImplResult, bool, error) {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"cat", implResultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}, nil)
	if err != nil {
		return afImplResult{}, false, err
	}
	var res afImplResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil {
		return afImplResult{}, false, nil
	}
	return res, true, nil
}

// fetchBranch fetches the item's branch from the hub with its credential
// and answers its head there.
func (h *Handlers) fetchBranch(ctx context.Context, s *session) (string, error) {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `git fetch --quiet origin "+refs/heads/$0:refs/remotes/origin/$0" && git rev-parse "refs/remotes/origin/$0"`,
			s.item.Branch},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", withOutput(fmt.Sprintf("fetching %s: exit code %d", s.item.Branch, code), out)
	}
	return strings.TrimSpace(engine.LastLines(out, 1)), nil
}

// openTask checks the package with speca in a fresh worktree of the
// commit at countDir, and answers its first task by id that is pending or
// in progress, 0 for none.
func (h *Handlers) openTask(ctx context.Context, s *session, sha string) (int, error) {
	pkg := s.item.Package
	if pkg == nil {
		return 0, errors.New(msgNoPackage)
	}
	if err := h.must(ctx, s, "checking out the version", engine.ExecSpec{
		Cmd: []string{"sh", "-c", `rm -rf "$1" && git worktree prune && git worktree add --quiet --detach "$1" "$0"`, sha, countDir},
		Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}); err != nil {
		return 0, err
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"speca", pkg.SpecID}, Env: baseEnv(nil), Workdir: countDir, User: agent.User,
	}, nil)
	if err != nil {
		return 0, err
	}
	st, err := ParseSpecState([]byte(out))
	if err != nil {
		return 0, withOutput(fmt.Sprintf("speca %s: exit code %d: %v", pkg.SpecID, code, err), out)
	}
	tasks := slices.Clone(st.Tasks)
	slices.SortFunc(tasks, func(a, b TaskState) int { return a.ID - b.ID })
	for _, t := range tasks {
		if t.State == TaskPending || t.State == TaskInProgress {
			return t.ID, nil
		}
	}
	return 0, nil
}

// unchangedRework answers a rework that changed nothing: the last
// version is reviewed again when its gate passed; with its gate failed or
// blocked the rework fails, so that a failing gate cannot loop without a
// person.
func (h *Handlers) unchangedRework(ctx context.Context, s *session, last *Version) error {
	switch last.Gate {
	case CheckFailed:
		return errors.New(msgReworkGateFails)
	case GateBlocked:
		return errors.New(msgReworkStillBlocked)
	case CheckPassed:
	default:
		return errors.New(msgNoNewVersion(s.item.Branch))
	}
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, s.item.Number); err != nil || !ok {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET findings_count = ?, findings = NULL, failed_step = '' WHERE number = ?`,
			s.findings, s.item.Number); err != nil {
			return err
		}
		if err := Move(ctx, tx, s.item.Number, EventRereview); err != nil {
			return err
		}
		if err := setDue(ctx, tx, s.item.Number, StepCodeReview); err != nil {
			return err
		}
		return addNotice(ctx, tx, s.item.Number, fmt.Sprintf("the rework changed nothing; version %d is reviewed again", last.Number))
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// recordVersion records the head as the item's next version and moves
// the item to reviewing, its gate due; a version touching a path a
// protected path blocks is neither gated nor reviewed, and its owner is
// asked what to do with it. At its first version an item with
// no change has its draft change opened (a hub without changes leaves it
// none, with no notice); a draft change is then marked ready, once: a hub
// refusing that leaves it a draft, with a notice. On Parley the version
// gets the change's version of the head; when the hub gives none, it is
// asked again before the version's checks are reported.
func (h *Handlers) recordVersion(ctx context.Context, s *session, head string) error {
	it := s.item
	change := it.Change
	store := false
	if change == nil {
		title := it.Title
		if it.Package != nil && it.Package.Title != "" {
			title = it.Package.Title
		}
		change, _ = h.draftChange(ctx, s, title)
		store = change != nil
	}
	var notices []string
	if change != nil && change.Draft {
		if err := s.hub.MarkReady(ctx, hub.Change{Number: change.Number, URL: change.URL, NodeID: change.NodeID}); err != nil {
			notices = append(notices, "could not mark the change ready: "+firstLine(err.Error()))
		} else {
			change.Draft, store = false, true
		}
	}
	blocked, err := h.blockingPaths(ctx, s, head)
	if err != nil {
		return err
	}
	gate, review := CheckPending, CheckPending
	if len(blocked) > 0 {
		gate, review = GateBlocked, ReviewSkipped
	}
	var hubVersion *int
	asks := -1
	if s.ws.Hub == hub.KindParley && change != nil {
		v, err := s.hub.ChangeVersion(ctx, change.Number, head)
		if err != nil {
			h.log().Warn(msgHubVersionAskFailed, "item", it.Number, "error", err)
		}
		if hubVersion = v; v == nil {
			asks = 0
		}
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, it.Number); err != nil || !ok {
			return err
		}
		var number int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM outpost_item_versions WHERE item_number = ?`,
			it.Number).Scan(&number); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_versions (item_number, version, sha, hub_version, hub_version_asks,
			gate, review, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, it.Number, number, head, hubVersion, asks, gate, review,
			format(clock.From(ctx)())); err != nil {
			return err
		}
		if store {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET change = ? WHERE number = ?`, jsonColumn(change), it.Number); err != nil {
				return err
			}
		}
		if s.step == StepRework {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET findings_count = ?, findings = NULL WHERE number = ?`,
				s.findings, it.Number); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET failed_step = '' WHERE number = ?`, it.Number); err != nil {
			return err
		}
		if err := Move(ctx, tx, it.Number, EventCounted); err != nil {
			return err
		}
		if len(blocked) > 0 {
			if _, err := decisions.Create(ctx, tx, decisions.New{
				Kind: "blocked", ItemRef: Ref(it.Number), To: it.OwnerID,
				Title: fmt.Sprintf("Version %d of item %d touches a blocked path", number, it.Number),
				Body:  blockedBody(blocked),
			}); err != nil {
				return err
			}
			notices = append(notices, fmt.Sprintf("version %d touches a blocked path; it is neither gated nor reviewed", number))
		} else if err := setDue(ctx, tx, it.Number, StepGate); err != nil {
			return err
		}
		for _, notice := range append([]string{fmt.Sprintf("version %d counted at %s", number, short(head))}, notices...) {
			if err := addNotice(ctx, tx, it.Number, notice); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// short is a commit's sha cut to 7 characters.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// awaitHubVersion reports whether the item's due step waits a tick for
// its last version's hub version: on Parley, a version the hub gave no
// version for is asked again on each tick, up to hubVersionTicks times;
// then the item is told the change has no version for its head, and the
// step goes on without one.
func (h *Handlers) awaitHubVersion(ctx context.Context, it Item) bool {
	v, err := LatestVersion(ctx, h.DB.SqlDB, it.Number)
	if err != nil || v == nil || v.HubVersion != nil || v.hubVersionAsks < 0 || it.Change == nil {
		return false
	}
	ver, err := h.askHubVersion(ctx, it, v)
	if err != nil {
		h.log().Warn(msgHubVersionAskFailed, "item", it.Number, "error", err)
	}
	if ver != nil {
		return false
	}
	asks := v.hubVersionAsks + 1
	if asks < hubVersionTicks {
		if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_versions SET hub_version_asks = ? WHERE item_number = ? AND version = ?`,
			asks, it.Number, v.Number); err != nil {
			h.log().Warn(msgHubVersionAskFailed, "item", it.Number, "error", err)
		}
		return true
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_versions SET hub_version_asks = -1 WHERE item_number = ? AND version = ?`,
			it.Number, v.Number); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, fmt.Sprintf("change %d has no version for %s", it.Change.Number, short(v.SHA)))
	})
	if err != nil {
		h.log().Warn(msgHubVersionAskFailed, "item", it.Number, "error", err)
	}
	return false
}

// askHubVersion asks the hub once more for the change's version of the
// version's head, and stores it when the hub gives one.
func (h *Handlers) askHubVersion(ctx context.Context, it Item, v *Version) (*int, error) {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if ws.Hub != hub.KindParley {
		return nil, nil
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return nil, err
	}
	ver, err := hb.ChangeVersion(ctx, it.Change.Number, v.SHA)
	if err != nil || ver == nil {
		return nil, err
	}
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_versions SET hub_version = ?, hub_version_asks = -1
		WHERE item_number = ? AND version = ?`, *ver, it.Number, v.Number); err != nil {
		return nil, err
	}
	v.HubVersion, v.hubVersionAsks = ver, -1
	return ver, nil
}
