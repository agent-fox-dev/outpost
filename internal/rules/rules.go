// Package rules writes an answer a person marks for the record as a rule
// in the workspace's repository: an ADR, a line of .specs/steering.md or
// a file under docs/decisions/, on a branch rule-<id> and through a change
// that lands once its author approves the text.
package rules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The states of a rule.
const (
	StateProposed  = "proposed"
	StateApproved  = "approved"
	StateLanded    = "landed"
	StateDiscarded = "discarded"
)

// The steps of writing a rule, as its failure notice names them.
const (
	stepClone  = "clone"
	stepFork   = "fork"
	stepWrite  = "write"
	stepPush   = "push"
	stepChange = "change opening"
)

// The committer of a rule's commits, Outpost's own as an item's.
const (
	committerName  = "Outpost"
	committerEmail = "outpost@outpost.invalid"
)

// The paths a rule of each form is written at.
const (
	steeringPath = ".specs/steering.md"
	adrDir       = "docs/adr"
	decisionDir  = "docs/decisions"
)

// MsgNotFound answers a rule that does not exist.
const MsgNotFound = "rule not found"

// maxTitleRunes is the longest title of a rule decision.
const maxTitleRunes = 200

// gitLines is how many of a git command's last lines a failure keeps.
const gitLines = 5

// Options configure the rule writer's containers.
type Options struct {
	// CPUs, MemoryMB and Network are those of a rule's container, as a
	// task's.
	CPUs     float64
	MemoryMB int
	Network  string
	// Logger is the server's logger; nil means slog.Default().
	Logger *slog.Logger
}

// Handlers serves the rule routes and writes the rules answers are
// recorded as.
type Handlers struct {
	DB      *apikit.DB
	Vault   *vault.Vault
	Engine  engine.Engine
	OpenHub func(hub.Spec) (hub.Hub, error)
	TeamID  string
	Options Options

	mu sync.Mutex
	// locks are the workspaces' locks: one rule of a workspace is written
	// or landed at a time.
	locks map[string]*sync.Mutex

	// issueMu runs one RunIssueUpdates at a time; issueStop and issueDone
	// stop the issue loop and tell it stopped, under mu.
	issueMu              sync.Mutex
	issueStop, issueDone chan struct{}
}

// Change is a rule's change as the API gives it.
type Change struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	NodeID string `json:"node_id,omitempty"`
}

// View is a rule as the API answers it.
type View struct {
	ID         int64       `json:"id"`
	Form       string      `json:"form"`
	Path       string      `json:"path"`
	Branch     string      `json:"branch"`
	Change     *Change     `json:"change"`
	State      string      `json:"state"`
	Reason     string      `json:"reason"`
	Commit     string      `json:"commit"`
	Text       string      `json:"text"`
	TaskNumber *int64      `json:"task_number"`
	ItemRef    string      `json:"item_ref,omitempty"`
	Author     asks.Person `json:"author"`
	CreatedAt  string      `json:"created_at"`
}

// rule is a stored rule.
type rule struct {
	View
	workspaceID string
	headSHA     string
	hubVersion  *int
	decisionID  string
}

type ctxKey struct{}

// Middleware puts the handlers in every request's context, which the
// answers that record a rule, and the rule decisions' answers, act
// through.
func (h *Handlers) Middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		req := c.Request()
		c.SetRequest(req.WithContext(context.WithValue(req.Context(), ctxKey{}, h)))
		return next(c)
	}
}

// handlersOf is the handlers ctx carries, nil for none.
func handlersOf(ctx context.Context) *Handlers {
	h, _ := ctx.Value(ctxKey{}).(*Handlers)
	return h
}

func init() {
	asks.OnRecord(func(ctx context.Context, r asks.Recorded) any {
		h := handlersOf(ctx)
		if h == nil {
			slog.Warn("rules: no rule writer in the context", "ask", r.Ask.ID)
			return nil
		}
		if v := h.write(ctx, r); v != nil {
			return v
		}
		return nil
	})
}

// Register mounts GET /rules/:id and POST /rules/:id/land behind
// membership.
func (h *Handlers) Register(api *echo.Group) {
	g := api.Group("/rules", team.RequireMember(h.DB.SqlDB, h.TeamID))
	g.GET("/:id", h.get)
	g.POST("/:id/land", h.landRoute)
}

func (h *Handlers) log() *slog.Logger {
	if h.Options.Logger != nil {
		return h.Options.Logger
	}
	return slog.Default()
}

func (h *Handlers) engine() engine.Engine {
	if h.Engine == nil {
		return engine.Unavailable
	}
	return h.Engine
}

// lockOf is the lock of the workspace's rules.
func (h *Handlers) lockOf(workspaceID string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[string]*sync.Mutex{}
	}
	l := h.locks[workspaceID]
	if l == nil {
		l = &sync.Mutex{}
		h.locks[workspaceID] = l
	}
	return l
}

// get serves GET /rules/:id.
func (h *Handlers) get(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	r, err := load(c.Request().Context(), h.DB.SqlDB, id)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, r.View)
}

// querier reads the database, in a transaction or not.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// load reads rule id; sql.ErrNoRows for none.
func load(ctx context.Context, q querier, id int64) (rule, error) {
	var r rule
	var task sql.NullInt64
	var change sql.NullString
	var version sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT r.id, r.workspace_id, r.task_number, r.item_ref, r.form, r.path, r.branch,
		r.change, r.text, r.state, r.reason, r.commit_sha, r.head_sha, r.hub_version, r.author_id, COALESCE(u.username, ''),
		r.decision_id, r.created_at
		FROM outpost_rules r LEFT JOIN users u ON u.id = r.author_id WHERE r.id = ?`, id).Scan(
		&r.ID, &r.workspaceID, &task, &r.ItemRef, &r.Form, &r.Path, &r.Branch, &change, &r.Text, &r.State, &r.Reason,
		&r.Commit, &r.headSHA, &version, &r.Author.ID, &r.Author.Username, &r.decisionID, &r.CreatedAt)
	if err != nil {
		return rule{}, err
	}
	if task.Valid {
		r.TaskNumber = &task.Int64
	}
	if change.Valid {
		r.Change = &Change{}
		if err := json.Unmarshal([]byte(change.String), r.Change); err != nil {
			return rule{}, err
		}
	}
	if version.Valid {
		v := int(version.Int64)
		r.hubVersion = &v
	}
	return r, nil
}

// stepError is a failure of one step of writing a rule.
type stepError struct {
	step string
	err  error
}

func (e *stepError) Error() string { return e.step + " failed: " + e.err.Error() }

func failedAt(step string, err error) error { return &stepError{step: step, err: err} }

// gitFailure is a git command's failure: its last lines of output.
func gitFailure(what string, code int, out string) error {
	out = strings.TrimSpace(engine.LastLines(out, gitLines))
	if out == "" {
		return fmt.Errorf("%s: exit code %d", what, code)
	}
	return errors.New(out)
}

// write writes the recorded answer down as a rule and answers its view:
// on a branch rule-<id> from the workspace's default branch, pushed (on
// Parley to the rule's fork), a change opened and marked ready where the
// hub has them, and a rule decision asked of the answerer. A step that
// fails records the notice "rule not written: <step> failed: <reason>"
// on the task or item and answers nil; the answer stands.
func (h *Handlers) write(ctx context.Context, rec asks.Recorded) *View {
	a := rec.Ask
	var workspaceID string
	var err error
	if a.ItemRef != "" {
		err = h.DB.SqlDB.QueryRowContext(ctx, `SELECT workspace_id FROM outpost_items WHERE number = ?`, a.ItemRef).Scan(&workspaceID)
	} else {
		err = h.DB.SqlDB.QueryRowContext(ctx, `SELECT workspace_id FROM outpost_tasks WHERE number = ?`, a.TaskNumber).Scan(&workspaceID)
	}
	if err != nil {
		h.notWritten(ctx, a, failedAt(stepClone, err))
		return nil
	}
	lock := h.lockOf(workspaceID)
	lock.Lock()
	defer lock.Unlock()

	var task any
	if a.TaskNumber != 0 {
		task = a.TaskNumber
	}
	res, err := h.DB.SqlDB.ExecContext(ctx, `INSERT INTO outpost_rules (workspace_id, task_number, item_ref, form, state,
		author_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, workspaceID, task, a.ItemRef, rec.Form, StateProposed,
		rec.AnswererID, rec.At.UTC().Format(audit.TimeLayout))
	if err != nil {
		h.notWritten(ctx, a, failedAt(stepClone, err))
		return nil
	}
	id, err := res.LastInsertId()
	if err == nil {
		err = h.compose(ctx, workspaceID, id, rec)
	}
	if err != nil {
		if _, derr := h.DB.SqlDB.ExecContext(context.WithoutCancel(ctx), `DELETE FROM outpost_rules WHERE id = ?`, id); derr != nil {
			h.log().Warn("rules: removing a rule not written", "rule", id, "error", derr)
		}
		h.notWritten(ctx, a, err)
		return nil
	}
	r, err := load(ctx, h.DB.SqlDB, id)
	if err != nil {
		h.log().Warn("rules: reading a rule written", "rule", id, "error", err)
		return nil
	}
	return &r.View
}

// notWritten records why the ask's rule was not written on its task or
// item.
func (h *Handlers) notWritten(ctx context.Context, a asks.Ask, err error) {
	var se *stepError
	if !errors.As(err, &se) {
		se = &stepError{step: stepWrite, err: err}
	}
	notice := "rule not written: " + se.Error()
	h.log().Warn("rules: "+notice, "ask", a.ID)
	if nerr := h.notice(ctx, a.TaskNumber, a.ItemRef, notice); nerr != nil {
		h.log().Warn("rules: recording a notice", "ask", a.ID, "error", nerr)
	}
}

// notice records the notice on the task or the item.
func (h *Handlers) notice(ctx context.Context, task int64, itemRef, text string) error {
	if itemRef != "" {
		n, err := strconv.ParseInt(itemRef, 10, 64)
		if err != nil {
			return err
		}
		return items.AddNotice(ctx, h.DB.SqlDB, n, text)
	}
	return tasks.Notice(ctx, task, text)
}

// usernameOf is the user's username, "" for none.
func usernameOf(ctx context.Context, q querier, userID string) string {
	var name string
	_ = q.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, userID).Scan(&name)
	return name
}

// target is where a rule's branch lives: the workspace, its hub, the
// clone URL it is pushed to and, on Parley, the fork's slug.
type target struct {
	ws     workspaces.Session
	hub    hub.Hub
	url    string
	source string
}

// targetOf opens the workspace's hub and the remote of rule id: on Parley
// the fork r<id>, made or found, elsewhere the repository.
func (h *Handlers) targetOf(ctx context.Context, workspaceID string, id int64) (target, error) {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, workspaceID)
	if err != nil {
		return target{}, failedAt(stepClone, err)
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return target{}, failedAt(stepClone, err)
	}
	tg := target{ws: ws, hub: hb}
	if ws.Hub == hub.KindParley {
		if tg.url, err = hb.CreateFork(ctx, "r"+strconv.FormatInt(id, 10)); err != nil {
			return target{}, failedAt(stepFork, err)
		}
		tg.source = ws.Repo + "--r" + strconv.FormatInt(id, 10)
		return tg, nil
	}
	if tg.url = hb.CloneURL(); tg.url == "" {
		if err := hb.Reachable(ctx); err != nil {
			return target{}, failedAt(stepClone, err)
		}
		tg.url = hb.CloneURL()
	}
	return tg, nil
}

// cloneScript clones the branch $0 of $1 into repo.
const cloneScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo`

// readScript prints the file $0 of the clone, exiting 3 when it is not a
// file.
const readScript = `[ -f "repo/$0" ] || exit 3; cat -- "repo/$0"`

// commitPush is commitScript's exit code for a failed push; 12 is a
// failed write.
const commitPush = 13

// commitScript writes $2 to the file $1 of the clone on the branch $0,
// commits it as $3 <$4> with the message $5 unless the file is unchanged
// (exit 12 when any of that fails), pushes the branch to origin (exit 13)
// and prints the head.
const commitScript = `cd repo && git checkout --quiet -B "$0" && mkdir -p "$(dirname -- "$1")" && printf '%s' "$2" > "$1" &&
git add -- "$1" && { git diff --cached --quiet || git -c user.name="$3" -c user.email="$4" commit --quiet -m "$5"; } || exit 12
git push --quiet origin "HEAD:refs/heads/$0" || exit 13
git rev-parse HEAD`

// box is a one-shot container of the workspace's image, on a volume of
// its own, that runs git with the hub's credential.
type box struct {
	h     *Handlers
	id    string
	env   map[string]string
	close func()
}

// openBox starts the container of a rule's git work in the workspace.
func (h *Handlers) openBox(ctx context.Context, tg target) (*box, error) {
	eng := h.engine()
	name := "outpost-rules-" + tg.ws.ID + "-" + uuid.NewString()[:8]
	if err := eng.CreateVolume(ctx, name); err != nil {
		return nil, err
	}
	removeVolume := func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, name); err != nil {
			h.log().Warn("rules: removing a volume", "volume", name, "error", err)
		}
	}
	id, err := eng.Start(ctx, engine.ContainerSpec{Name: name, Image: tg.ws.Image, Volumes: map[string]string{name: items.VolumeMount},
		CPUs: h.Options.CPUs, MemoryMB: h.Options.MemoryMB, Network: h.Options.Network})
	if err != nil {
		removeVolume()
		return nil, err
	}
	env := map[string]string{}
	for k, v := range tg.hub.CloneEnv() {
		env[k] = v
	}
	env["HOME"], env["PATH"] = agent.Home, agent.Path
	return &box{h: h, id: id, env: env, close: func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			h.log().Warn("rules: removing a container", "container", id, "error", err)
		}
		removeVolume()
	}}, nil
}

// run runs sh -c script with the args in the box and answers its exit
// code and its output, stderr merged.
func (b *box) run(ctx context.Context, script string, args ...string) (int, string, error) {
	proc, err := b.h.engine().Exec(ctx, b.id, engine.ExecSpec{
		Cmd: append([]string{"sh", "-c", script}, args...), Env: b.env, Workdir: items.VolumeMount, MergeStderr: true,
	})
	if err != nil {
		return 0, "", err
	}
	_ = proc.Stdin().Close()
	out, _ := io.ReadAll(proc.Stdout())
	code, err := proc.Wait()
	return code, string(out), err
}

// clone clones the branch of the target into the box.
func (b *box) clone(ctx context.Context, tg target, branch string) error {
	code, out, err := b.run(ctx, cloneScript, branch, tg.url)
	switch {
	case err != nil:
		return failedAt(stepClone, err)
	case code != 0:
		return failedAt(stepClone, gitFailure("git clone", code, out))
	}
	return nil
}

// read answers the file of the clone and whether it is one.
func (b *box) read(ctx context.Context, file string) (string, bool, error) {
	code, out, err := b.run(ctx, readScript, file)
	switch {
	case err != nil:
		return "", false, failedAt(stepWrite, err)
	case code == 3:
		return "", false, nil
	case code != 0:
		return "", false, failedAt(stepWrite, gitFailure("reading "+file, code, out))
	}
	return out, true, nil
}

// commit writes the content to the file on the branch, commits it with
// the message, pushes the branch and answers the commit.
func (b *box) commit(ctx context.Context, branch, file, content, message string) (string, error) {
	code, out, err := b.run(ctx, commitScript, branch, file, content, committerName, committerEmail, message)
	switch {
	case err != nil:
		return "", failedAt(stepWrite, err)
	case code == commitPush:
		return "", failedAt(stepPush, gitFailure("git push", code, out))
	case code != 0:
		return "", failedAt(stepWrite, gitFailure("writing "+file, code, out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1]), nil
}

// compose writes rule id of the recorded answer: its file on its branch,
// pushed, its change opened and its rule decision asked, all stored on
// the rule.
func (h *Handlers) compose(ctx context.Context, workspaceID string, id int64, rec asks.Recorded) error {
	tg, err := h.targetOf(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	b, err := h.openBox(ctx, tg)
	if err != nil {
		return failedAt(stepClone, err)
	}
	defer b.close()
	if err := b.clone(ctx, tg, tg.ws.DefaultBranch); err != nil {
		return err
	}
	e := entryOf(rec, usernameOf(ctx, h.DB.SqlDB, rec.AnswererID))
	slug := Slug(e.title)
	taken, err := h.taken(ctx, workspaceID, id)
	if err != nil {
		return failedAt(stepWrite, err)
	}
	var file, text, content string
	switch rec.Form {
	case asks.FormADR:
		_, out, err := b.run(ctx, `ls -1 repo/`+adrDir+` 2>/dev/null; exit 0`)
		if err != nil {
			return failedAt(stepWrite, err)
		}
		names := strings.Fields(out)
		for p := range taken {
			if dir, name := path.Split(p); dir == adrDir+"/" {
				names = append(names, name)
			}
		}
		num := NextADR(names)
		file, text = adrDir+"/"+num+"-"+slug+".md", e.adrText(num)
		content = text
	case asks.FormSteering:
		old, exists, err := b.read(ctx, steeringPath)
		if err != nil {
			return err
		}
		file, text = steeringPath, e.steeringLine()
		content = steeringWith(old, exists, text)
	default:
		if file, err = b.free(ctx, decisionDir+"/"+date(e.at)+"-"+slug, taken); err != nil {
			return err
		}
		text = e.decisionText()
		content = text
	}
	branch := "rule-" + strconv.FormatInt(id, 10)
	head, err := b.commit(ctx, branch, file, content, "docs: record "+rec.Form+" "+slug)
	if err != nil {
		return err
	}
	change, err := h.openChange(ctx, tg, branch, cut("Rule: "+e.title, maxTitleRunes), text)
	if err != nil {
		return failedAt(stepChange, err)
	}
	version := h.versionOf(ctx, tg, change, head)
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		d, err := decisions.Create(ctx, tx, decisions.New{
			Kind: decisions.KindRule, TaskNumber: rec.Ask.TaskNumber, ItemRef: rec.Ask.ItemRef,
			Title: cut("Record rule: "+e.title, maxTitleRunes), Body: decisionBody(file, text), To: rec.AnswererID,
		})
		if err != nil {
			return err
		}
		return store(ctx, tx, id, map[string]any{"path": file, "branch": branch, "change": changeJSON(change),
			"text": text, "head_sha": head, "hub_version": version, "decision_id": d.ID})
	})
	if err != nil && change != nil {
		h.dropChange(ctx, tg, change.Number)
	}
	return err
}

// taken answers the paths of the workspace's rules other than id that
// are not discarded: an open rule holds its file as the default branch
// holds a landed one's.
func (h *Handlers) taken(ctx context.Context, workspaceID string, id int64) (map[string]bool, error) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT COALESCE(path, '') FROM outpost_rules
		WHERE workspace_id = ? AND id <> ? AND state <> ?`, workspaceID, id, StateDiscarded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p != "" {
			out[p] = true
		}
	}
	return out, rows.Err()
}

// free answers base.md, or base-2.md, base-3.md and on, the first that
// neither the clone nor another rule holds.
func (b *box) free(ctx context.Context, base string, taken map[string]bool) (string, error) {
	for n := 1; ; n++ {
		file := base + ".md"
		if n > 1 {
			file = fmt.Sprintf("%s-%d.md", base, n)
		}
		if taken[file] {
			continue
		}
		if _, exists, err := b.read(ctx, file); err != nil || !exists {
			return file, err
		}
	}
}

// dropChange abandons the change a rule that failed opened, logging a
// failure: nothing else would ever close it.
func (h *Handlers) dropChange(ctx context.Context, tg target, number int) {
	if err := tg.hub.AbandonChange(context.WithoutCancel(ctx), number); err != nil {
		h.log().Warn("rules: abandoning the change of a rule not written", "change", number, "error", err)
	}
}

// decisionBody is a rule decision's body: the path, a blank line and the
// text in a fenced block.
func decisionBody(file, text string) string { return file + "\n\n```\n" + text + "```" }

// cut is s cut at n characters.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// openChange opens the branch's change where the hub has changes and
// marks it ready; nil on a hub without them.
func (h *Handlers) openChange(ctx context.Context, tg target, branch, title, body string) (*Change, error) {
	c, err := tg.hub.OpenDraftChange(ctx, hub.DraftChange{SourceWorkspace: tg.source, Branch: branch,
		Base: tg.ws.DefaultBranch, Title: title, Body: body})
	var ce *hub.CapabilityError
	if errors.As(err, &ce) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tg.hub.MarkReady(ctx, c); err != nil {
		h.dropChange(ctx, tg, c.Number)
		return nil, err
	}
	return &Change{Number: c.Number, URL: c.URL, NodeID: c.NodeID}, nil
}

// versionOf is the change's version whose head is sha on Parley, nil
// elsewhere or when the hub gives none.
func (h *Handlers) versionOf(ctx context.Context, tg target, c *Change, sha string) *int {
	if c == nil || tg.ws.Hub != hub.KindParley {
		return nil
	}
	v, err := tg.hub.ChangeVersion(ctx, c.Number, sha)
	if err != nil {
		h.log().Warn("rules: reading a change's version", "change", c.Number, "error", err)
		return nil
	}
	return v
}

// changeJSON is the change as stored, nil for none.
func changeJSON(c *Change) any {
	if c == nil {
		return nil
	}
	data, _ := json.Marshal(c)
	return string(data)
}

// store sets the columns of rule id in tx.
func store(ctx context.Context, tx *sql.Tx, id int64, cols map[string]any) error {
	var set []string
	var args []any
	for _, k := range []string{"path", "branch", "change", "text", "state", "reason", "commit_sha", "head_sha",
		"hub_version", "decision_id"} {
		if v, ok := cols[k]; ok {
			set = append(set, k+" = ?")
			args = append(args, v)
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE outpost_rules SET `+strings.Join(set, ", ")+` WHERE id = ?`, append(args, id)...)
	return err
}
