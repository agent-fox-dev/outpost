package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/notes"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The messages of planning.
const (
	MsgConnectAccount = "connect an account for claude-code"
	MsgPlanningWaits  = "planning waits: " + MsgConnectAccount
	msgNoResult       = "the planner left no result"
	msgUncommitted    = "no package on the pushed head: the planner left .specs uncommitted"
	msgSpecUnusable   = "the workspace's spec cannot run item sessions"
)

// Where a planner session keeps its files and checks the pushed head.
const (
	resultFile = FilesDir + "/af-spec-result.json"
	checkDir   = VolumeMount + "/check"
)

// StepGivenBack is the step of an item given back while it plans: its
// session reads the pushed head, and reviews a package that validates
// there, else plans again. It runs no agent.
const StepGivenBack Step = "given_back"

func init() {
	stepStates[StepGivenBack] = []string{StatePlanning, StateReady, StateImplementing, StateReviewing}
	steps[StepPlanner] = stepRun{turn: plannerTurn, after: plannerAfter}
	steps[StepGivenBack] = stepRun{check: givenBackCheck}
	decisions.OnAnswer("session_failed", onSessionFailed)
}

// itemFile is where item n's text is written for its planner.
func itemFile(n int64) string { return fmt.Sprintf("%s/item-%d.md", FilesDir, n) }

// plan serves POST /items/:n/plan: the owner or an Admin starts the
// planning of a new item. A workspace whose speca cannot run item sessions
// answers 409 with its problem, an owner without a claude-code account 409
// MsgConnectAccount, and an item that is not new, or is held, its
// *StateError. The planner waits for the loop.
func (h *Handlers) plan(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	it, err := h.ownerOrAdmin(c, me)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var supported bool
	var problem string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT spec_supported, spec_problem FROM outpost_workspaces WHERE id = ?`,
		it.WorkspaceID).Scan(&supported, &problem); err != nil {
		return err
	}
	if !supported {
		if problem == "" {
			problem = msgSpecUnusable
		}
		return conflict(problem)
	}
	if waits, err := offered(ctx, h.DB.SqlDB, it.Number); err != nil {
		return err
	} else if waits {
		return conflict(MsgOffered)
	}
	if _, _, err := Next(it.State, it.Hold, EventPlan); err != nil {
		return answer(err)
	}
	if ok, err := h.hasAccount(ctx, it.OwnerID); err != nil {
		return err
	} else if !ok {
		return conflict(MsgConnectAccount)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := startPlanning(ctx, tx, it.Number); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, "planning started by "+me.Username)
	})
	if err != nil {
		return answer(err)
	}
	h.Wake()
	return h.answerItem(c, http.StatusAccepted, it.Number)
}

// hasAccount reports whether the member, or the team, has a claude-code
// account an item session can run on.
func (h *Handlers) hasAccount(ctx context.Context, owner string) (bool, error) {
	_, err := accounts.Resolve(ctx, h.DB.SqlDB, owner, accounts.AgentClaudeCode)
	if errors.Is(err, accounts.ErrNoAccount) {
		return false, nil
	}
	return err == nil, err
}

// waits adds the notice that item n's planning waits for an account,
// once until a session of the item starts.
func (h *Handlers) waits(ctx context.Context, n int64) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outpost_items SET waits_noticed = 1 WHERE number = ? AND waits_noticed = 0`, n)
		if err != nil {
			return err
		}
		if changed, err := res.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		return addNotice(ctx, tx, n, MsgPlanningWaits)
	})
}

// plannerTurn reserves the item's package number, unless it holds one,
// and writes its text: the planner runs af-spec on it unattended, with the
// item's pending notes after the command, which are delivered with it.
func plannerTurn(ctx context.Context, h *Handlers, s *session) (Turn, error) {
	number, err := h.reserve(ctx, s)
	if err != nil {
		return Turn{}, err
	}
	n := s.item.Number
	if err := h.must(ctx, s, "clearing the last result", engine.ExecSpec{
		Cmd: []string{"rm", "-f", resultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}); err != nil {
		return Turn{}, err
	}
	prompt := fmt.Sprintf("/af-spec %s --unattended --number %s --no-activate --result %s", itemFile(n), number, resultFile)
	if s.item.Kind == KindDefect {
		prompt += " --defect"
	}
	notesText, err := deliverNotes(ctx, h, n)
	if err != nil {
		return Turn{}, err
	}
	if notesText != "" {
		prompt += "\n\n" + notesText
	}
	return Turn{
		Prompt: prompt,
		Files:  map[string]string{path.Base(itemFile(n)): "# " + s.item.Title + "\n\n" + s.item.Text + "\n"},
		Role:   "planner",
	}, nil
}

// deliverNotes answers item n's pending notes as the block that ends a
// prompt, and marks them delivered; "" when there are none.
func deliverNotes(ctx context.Context, h *Handlers, n int64) (string, error) {
	var text string
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		pending, err := notes.Pending(ctx, tx, notes.Subject{Kind: notes.KindItem, Ref: Ref(n)})
		if err != nil || len(pending) == 0 {
			return err
		}
		text = tasks.NotesHeader
		ids := make([]string, 0, len(pending))
		for _, note := range pending {
			author := note.Author.Username
			if author == "" {
				author = note.Author.ID
			}
			text += "\n- " + author + ": " + note.Text
			ids = append(ids, note.ID)
		}
		return notes.MarkDelivered(ctx, tx, ids, clock.From(ctx)())
	})
	return text, err
}

// reserve answers the item's package number: the one it holds, else the
// next free one of its workspace, read from the default branch fetched in
// the session's repository and the numbers the workspace's items hold,
// and stored on the item before another item of the workspace reserves.
func (h *Handlers) reserve(ctx context.Context, s *session) (string, error) {
	if s.item.PackageNumber != "" {
		return s.item.PackageNumber, nil
	}
	unlock := reserving(s.item.WorkspaceID)
	defer unlock()
	if err := h.must(ctx, s, "fetching the default branch", engine.ExecSpec{
		Cmd: []string{"git", "fetch", "--quiet", "origin", s.ws.DefaultBranch},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}); err != nil {
		return "", err
	}
	branch, err := h.lsTree(ctx, s, "origin/"+s.ws.DefaultBranch, ".specs/")
	if err != nil {
		return "", err
	}
	archive, err := h.lsTree(ctx, s, "origin/"+s.ws.DefaultBranch, ".specs/archive/")
	if err != nil {
		return "", err
	}
	held, err := HeldNumbers(ctx, h.DB.SqlDB, s.item.WorkspaceID)
	if err != nil {
		return "", err
	}
	number := NextNumber(branch, archive, held)
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_items SET package_number = ? WHERE number = ?`, number, s.item.Number); err != nil {
		return "", err
	}
	s.item.PackageNumber = number
	return number, nil
}

// lsTree answers the package numbers of the directory dir of the
// revision in the session's repository.
func (h *Handlers) lsTree(ctx context.Context, s *session, rev, dir string) ([]int, error) {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"git", "ls-tree", "--name-only", rev, dir}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, withOutput(fmt.Sprintf("listing %s: exit code %d", dir, code), out)
	}
	return ParsePrefixes(out), nil
}

// afSpecResult is what the planner's result file says.
type afSpecResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Package struct {
		Title string `json:"title"`
	} `json:"package"`
	RemainingScopes []struct {
		Name    string `json:"name"`
		Summary string `json:"summary"`
		Text    string `json:"text"`
	} `json:"remaining_scopes"`
}

// plannerAfter reads the planner's result file and checks the package on
// the pushed head: a package that validates there is recorded on the item,
// and its reviewer is due; anything else is the session's failure.
func plannerAfter(ctx context.Context, h *Handlers, s *session, _ string) error {
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"cat", resultFile}, Env: baseEnv(nil), Workdir: VolumeMount, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	var res afSpecResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil {
		return errors.New(msgNoResult)
	}
	switch res.Outcome {
	case "written", "invalid", "push_failed":
	default:
		reason := res.Reason
		if reason == "" {
			reason = res.Outcome
		}
		return errors.New("af-spec refused: " + reason)
	}
	if s.step == StepPlanner && len(res.RemainingScopes) > 0 {
		if err := h.split(ctx, s.item, res); err != nil {
			return err
		}
	}
	code, out, err = h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"git", "status", "--porcelain", "--", ".specs"}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, nil)
	if err != nil {
		return err
	}
	if code == 0 && strings.TrimSpace(out) != "" {
		return errors.New(msgUncommitted)
	}
	pkg, err := h.checkPushed(ctx, s)
	if err != nil {
		return err
	}
	if res.Package.Title != "" {
		pkg.Title = res.Package.Title
	}
	return h.recordPackage(ctx, s.item.Number, pkg)
}

// checkPushed checks out the pushed head of the item's branch in a fresh
// worktree at checkDir and validates the item's package there with
// speca, and answers the package.
func (h *Handlers) checkPushed(ctx context.Context, s *session) (*Package, error) {
	number := s.item.PackageNumber
	branch := s.item.Branch
	if err := h.must(ctx, s, "checking out the pushed head", engine.ExecSpec{
		Cmd: []string{"sh", "-c", `git fetch --quiet origin "+refs/heads/$0:refs/remotes/origin/$0" && rm -rf "$1" && git worktree prune &&
git worktree add --quiet --detach "$1" "origin/$0"`, branch, checkDir},
		Env: baseEnv(s.hub.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}); err != nil {
		return nil, err
	}
	code, out, err := h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"sh", "-c", `git rev-parse HEAD && ls -d .specs/"$0"_* 2>/dev/null`, number},
		Env: baseEnv(nil), Workdir: checkDir, User: agent.User,
	}, nil)
	if err != nil {
		return nil, err
	}
	lines := strings.Fields(out)
	if number == "" || len(lines) < 2 || code != 0 {
		return nil, fmt.Errorf("no package %s on %s", number, branch)
	}
	head, dir := lines[0], lines[1]
	code, out, err = h.runExec(ctx, s.container, engine.ExecSpec{
		Cmd: []string{"speca", number, "--validate"}, Env: baseEnv(nil), Workdir: checkDir, User: agent.User,
	}, nil)
	if err != nil {
		return nil, err
	}
	var v struct {
		Result struct {
			Valid      bool `json:"valid"`
			Validation struct {
				Errors []struct {
					Check string `json:"check"`
				} `json:"errors"`
			} `json:"validation"`
		} `json:"result"`
	}
	if jerr := json.Unmarshal([]byte(lastJSON(out)), &v); jerr != nil {
		return nil, withOutput(fmt.Sprintf("speca %s --validate: exit code %d", number, code), out)
	}
	if !v.Result.Valid {
		var rules []string
		for _, e := range v.Result.Validation.Errors {
			if !containsString(rules, e.Check) {
				rules = append(rules, e.Check)
			}
		}
		return nil, fmt.Errorf("package %s does not validate: %s", number, strings.Join(rules, ", "))
	}
	name := strings.TrimPrefix(path.Base(dir), number+"_")
	return &Package{SpecID: number, SpecName: name, SpecDir: dir, Status: "draft", Head: head}, nil
}

// lastJSON is the last line of out that begins a JSON object, or out.
func lastJSON(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			return strings.Join(lines[i:], "\n")
		}
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// recordPackage records the package on item n, clears its failed step and
// makes its reviewer due.
func (h *Handlers) recordPackage(ctx context.Context, n int64, pkg *Package) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, n); err != nil || !ok {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET package = ?, failed_step = '', updated_at = ? WHERE number = ?`,
			jsonColumn(pkg), format(clock.From(ctx)()), n); err != nil {
			return err
		}
		if err := setDue(ctx, tx, n, StepReviewer); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, fmt.Sprintf("package %s_%s is written and valid; its review is due", pkg.SpecID, pkg.SpecName))
	})
}

// givenBackCheck reads the pushed head of an item given back: while it
// plans, a package of the item that validates there is recorded and
// reviewed, else the item plans again; later its work is counted.
func givenBackCheck(ctx context.Context, h *Handlers, s *session) error {
	if s.item.State != StatePlanning {
		return givenBackWork(ctx, h, s)
	}
	if s.item.PackageNumber != "" {
		pkg, err := h.checkPushed(ctx, s)
		if err == nil {
			if s.item.Package != nil && s.item.Package.Title != "" {
				pkg.Title = s.item.Package.Title
			}
			return h.recordPackage(ctx, s.item.Number, pkg)
		}
		if err := AddNotice(ctx, h.DB.SqlDB, s.item.Number, "the pushed head holds no package that validates ("+err.Error()+"); planning again"); err != nil {
			return err
		}
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error { return setDue(ctx, tx, s.item.Number, StepPlanner) })
}

// onSessionFailed acts on the owner's answer to an item's session_failed
// decision: retry makes the step that failed due again, abandon abandons
// the item, take_over holds it for the owner with a notice naming its
// branch and where to push it.
func onSessionFailed(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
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
	case "retry":
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			it, err := Load(ctx, tx, n)
			if err != nil || final(it.State) || it.FailedStep == "" {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET step_due = ?, failed_step = '' WHERE number = ?`,
				string(it.FailedStep), n); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("the %s runs again, retried by %s", it.FailedStep, by))
		})
		h.Wake()
	case "abandon":
		err = h.abandon(ctx, n, a.By)
	case "take_over":
		err = h.takeOver(ctx, n, by)
	}
	return err
}

// abandon abandons item n for the user byID, cancelling its requests and
// decisions and stopping its session.
func (h *Handlers) abandon(ctx context.Context, n int64, byID string) error {
	by := usernameOf(ctx, h.DB.SqlDB, byID)
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := Abandon(ctx, tx, n, byID); err != nil {
			return err
		}
		if err := asks.CancelForItem(ctx, tx, Ref(n)); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, "abandoned by "+by)
	})
	if err != nil {
		return err
	}
	h.stopSession(n)
	return nil
}

// takeOver holds item n for its owner, with the notice of where to push
// its branch: the clone URL of its repository, without credentials.
func (h *Handlers) takeOver(ctx context.Context, n int64, by string) error {
	_, _, err := h.handOver(ctx, n, by)
	return err
}

// handOver holds item n taken over by the member by, with a notice
// naming its branch and where to push it, and stops its running session;
// it answers the branch and the remote.
func (h *Handlers) handOver(ctx context.Context, n int64, by string) (string, string, error) {
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return "", "", err
	}
	remote, err := h.remoteOf(ctx, it)
	if err != nil {
		return "", "", err
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := Move(ctx, tx, n, EventTakeOver); err != nil {
			return err
		}
		var byID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE username = ?`, by).Scan(&byID); err != nil {
			return err
		}
		if err := recordOn(ctx, tx, n, audit.Actor{Kind: audit.ActorMember, ID: byID}, ActionTakeover); err != nil {
			return err
		}
		// What the item asked is answered again, if at all, from what the
		// person gives back; an open offer of the item stays open.
		if err := asks.CancelForHold(ctx, tx, Ref(n)); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, fmt.Sprintf("taken over by %s: push to %s on %s", by, it.Branch, remote))
	})
	if err != nil {
		return "", "", err
	}
	h.stopSession(n)
	return it.Branch, remote, nil
}

// remoteOf is where item it's branch is pushed: its fork on Parley, else
// its workspace's clone URL, without credentials.
func (h *Handlers) remoteOf(ctx context.Context, it Item) (string, error) {
	remote := it.ForkURL
	if remote == "" {
		ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
		if err != nil {
			return "", err
		}
		hb, err := h.OpenHub(ws.Spec)
		if err != nil {
			return "", err
		}
		if remote = hb.CloneURL(); remote == "" && ws.Hub != hub.KindParley {
			remote = ws.Repo
		}
	}
	if u, err := url.Parse(remote); err == nil && u.User != nil {
		u.User = nil
		remote = u.String()
	}
	return remote, nil
}

// handlersKey is the context key of the item handlers.
type handlersKey struct{}

// Middleware puts the item handlers in every request's context, where
// the answers of item decisions find them.
func (h *Handlers) Middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		req := c.Request()
		c.SetRequest(req.WithContext(context.WithValue(req.Context(), handlersKey{}, h)))
		return next(c)
	}
}

// handlersOf is the item handlers ctx carries, nil for none.
func handlersOf(ctx context.Context) *Handlers {
	h, _ := ctx.Value(handlersKey{}).(*Handlers)
	return h
}

// split makes one new item of each remaining scope of the planner's
// result, owned by the item's owner, of its kind and workspace, the
// scope's summary its title and its text its text, not planned; once, the
// first time a result lists them.
func (h *Handlers) split(ctx context.Context, it Item, res afSpecResult) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, it.Number); err != nil || !ok {
			return err
		}
		var done bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_items WHERE parent = ? AND parent_kind = 'item')`, it.Number).Scan(&done); err != nil || done {
			return err
		}
		var made []string
		for _, scope := range res.RemainingScopes {
			title := cut(strings.TrimSpace(scope.Summary), MaxTitle)
			if title == "" {
				title = cut(scope.Name, MaxTitle)
			}
			text := strings.TrimSpace(scope.Text)
			if text == "" {
				text = title
			}
			n, err := insert(ctx, tx, newItem{
				workspace: it.WorkspaceID, kind: it.Kind, title: title, text: cut(text, MaxText), state: StateNew,
				planApproval: it.PlanApproval, parent: it.Number,
			}, it.OwnerID, "split from item "+strconv.FormatInt(it.Number, 10))
			if err != nil {
				return err
			}
			made = append(made, strconv.FormatInt(n, 10))
		}
		if len(made) == 0 {
			return nil
		}
		return addNotice(ctx, tx, it.Number, "split into items "+strings.Join(made, ", "))
	})
}
