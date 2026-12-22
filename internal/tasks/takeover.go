package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The refusals of a takeover and a resume.
const (
	MsgTurnRunning = "a turn is running; stop it first"
	MsgNoRepo      = "task has no repository yet"
	MsgNotHeld     = "task is not held"
	msgHeldBy      = "task is held by "
	msgPushFailed  = "push failed: "
)

// gitTimeout bounds each git command of a takeover and a resume.
const gitTimeout = 2 * time.Minute

var (
	errTurnRunning = errors.New(MsgTurnRunning)
	errNoRepo      = errors.New(MsgNoRepo)
	errNotHeld     = errors.New(MsgNotHeld)
)

// heldError refuses a takeover of a task someone holds.
type heldError struct{ username string }

func (e *heldError) Error() string { return msgHeldBy + e.username }

// pushError is a takeover's push the remote refused, with git's message.
type pushError struct{ message string }

func (e *pushError) Error() string { return msgPushFailed + e.message }

// TakenOver is the answer of a takeover: the branch, the remote it was
// pushed to and the commit it is at.
type TakenOver struct {
	Branch string `json:"branch"`
	Remote string `json:"remote"`
	Head   string `json:"head"`
}

// takeoverScript commits a dirty tree off to the side, as the author
// $0 <$1>, leaving the branch, the index and the working tree as they
// were, and prints the commit to push: that one, or HEAD for a clean tree.
const takeoverScript = `set -e
head=$(git rev-parse HEAD)
if [ -n "$(git status --porcelain)" ]; then
	git add -A
	tree=$(git write-tree)
	head=$(GIT_AUTHOR_NAME="$0" GIT_AUTHOR_EMAIL="$1" GIT_COMMITTER_NAME="$0" GIT_COMMITTER_EMAIL="$1" \
		git commit-tree "$tree" -p HEAD -m "wip: taken over by $0")
	git reset -q
fi
printf '%s' "$head"`

// resumeScript moves the repository to the head of the branch $1 at the
// remote $0, dropping what the working tree held, and prints it.
const resumeScript = `set -e
git fetch --quiet "$0" "refs/heads/$1"
git reset -q --hard FETCH_HEAD
git clean -q -fd
git rev-parse HEAD`

// takeover serves POST /tasks/:n/takeover for the owner and Drivers.
func (h *Handlers) takeover(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleDriver)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	got, err := h.Runner.Takeover(c.Request().Context(), t.number, me)
	var held *heldError
	var push *pushError
	switch {
	case errors.Is(err, errArchived), errors.Is(err, errTurnRunning), errors.Is(err, errNoRepo), errors.As(err, &held):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.As(err, &push):
		return echo.NewHTTPError(http.StatusBadGateway, err.Error())
	case err != nil:
		return err
	}
	return c.JSON(http.StatusOK, got)
}

// resume serves POST /tasks/:n/resume for the holder, the owner and
// Drivers: 202 with the task, queued for its next session.
func (h *Handlers) resume(c echo.Context) error {
	t, role, err := h.taskAt(c, RoleWatcher)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	if role < RoleDriver && t.heldBy != me {
		return echo.NewHTTPError(http.StatusForbidden, MsgOnlyDriver)
	}
	ctx := c.Request().Context()
	switch err := h.Runner.Resume(ctx, t.number, me); {
	case errors.Is(err, errArchived), errors.Is(err, errNotHeld), errors.Is(err, errOffered):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case err != nil:
		return err
	}
	if t, err = loadTask(ctx, h.DB.SqlDB, t.number); err != nil {
		return err
	}
	return c.JSON(http.StatusAccepted, h.viewFor(c, t))
}

// takeoverRefusal is why task t cannot be taken over now, nil when it can.
func (r *Runner) takeoverRefusal(ctx context.Context, t *task) error {
	switch {
	case t.archivedAt.Valid:
		return errArchived
	case t.state == StateHeld:
		var username string
		_ = r.db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, t.heldBy).Scan(&username)
		return &heldError{username: username}
	case (t.state == StateQueued || t.state == StateStarting) && !t.promptSent:
		return errNoRepo
	case t.state == StateWorking || t.state == StateStarting || t.state == StateQueued:
		return errTurnRunning
	}
	return nil
}

// remoteOf is the URL task t's branch is pushed to: its fork on Parley,
// else the repository's clone URL.
func remoteOf(ctx context.Context, t *task, ws workspaces.Session, hb hub.Hub) (string, error) {
	if ws.Hub == hub.KindParley {
		return t.forkURL, nil
	}
	if url := hb.CloneURL(); url != "" {
		return url, nil
	}
	if err := hb.Reachable(ctx); err != nil {
		return "", err
	}
	return hb.CloneURL(), nil
}

// Takeover takes task n over for the member: under its lock, with no
// turn running, it commits a dirty tree as "wip: taken over by
// <username>", pushes the branch's head, plain, to the task's remote,
// moves the branch to it only once pushed, takes the diff's snapshot,
// stops the session as sleep does and holds the task for the member. An
// awake task's container runs the git commands; any other's volume gets a
// short-lived container of its image, removed afterwards. A refusal, or a
// push the remote refuses, changes nothing.
func (r *Runner) Takeover(ctx context.Context, n int64, member string) (TakenOver, error) {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	defer unlock()
	t, err := loadTask(ctx, r.db, n)
	if err != nil {
		return TakenOver{}, err
	}
	if err := r.takeoverRefusal(ctx, t); err != nil {
		return TakenOver{}, err
	}
	var username, email string
	if err := r.db.QueryRowContext(ctx, `SELECT username, email FROM users WHERE id = ?`, member).Scan(&username, &email); err != nil {
		return TakenOver{}, err
	}
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, t.workspaceID)
	if err != nil {
		return TakenOver{}, err
	}
	hb, err := r.openHub(ws.Spec)
	if err != nil {
		return TakenOver{}, err
	}
	remote, err := remoteOf(ctx, t, ws, hb)
	if err != nil {
		return TakenOver{}, err
	}
	id := t.containerID
	if t.state != StateIdle || id == "" {
		var done func()
		if id, done, err = r.shortLived(ctx, t, ws); err != nil {
			return TakenOver{}, err
		}
		defer done()
	}
	git := func(script string, env map[string]string, args ...string) (int, string, error) {
		return r.runExec(ctx, id, engine.ExecSpec{
			Cmd: append([]string{"sh", "-c", script}, args...), Env: baseEnv(env), Workdir: agent.Workdir, User: agent.User,
		}, gitTimeout)
	}
	if code, _, err := git(`git rev-parse --verify -q HEAD >/dev/null`, nil); err != nil {
		return TakenOver{}, err
	} else if code != 0 {
		return TakenOver{}, errNoRepo
	}
	code, out, err := git(takeoverScript, nil, username, email)
	if err != nil {
		return TakenOver{}, err
	}
	if code != 0 {
		return TakenOver{}, fmt.Errorf("committing the working tree: exit code %d: %s", code, strings.TrimSpace(out))
	}
	head := strings.TrimSpace(out)
	// Plain, never forced, and without the hooks: it acts for the person.
	code, out, err = git(`git push --quiet --no-verify "$0" "$1:refs/heads/$2"`, hb.CloneEnv(), remote, head, t.branch)
	if err != nil {
		return TakenOver{}, err
	}
	if code != 0 {
		return TakenOver{}, &pushError{message: cmpOr(strings.TrimSpace(out), fmt.Sprintf("exit code %d", code))}
	}
	if code, out, err := git(`git reset -q --soft "$0"`, nil, head); err != nil || code != 0 {
		return TakenOver{}, cmpErr(err, fmt.Errorf("moving the branch to %s: exit code %d: %s", head, code, strings.TrimSpace(out)))
	}
	snap := *t
	snap.containerID = id
	r.snapshotDiff(ctx, &snap)
	if err := r.hold(ctx, t, member); err != nil {
		return TakenOver{}, err
	}
	r.notice(ctx, t, "taken over by "+username)
	r.admitWaiting(ctx)
	return TakenOver{Branch: t.branch, Remote: remote, Head: head}, nil
}

// hold stops task t's session as sleep does, its agent's end expected,
// its container removed and its tokens revoked, and holds it for the
// member; task t's lock is held.
func (r *Runner) hold(ctx context.Context, t *task, member string) error {
	r.ended(ctx, t.number, EndSession)
	r.stopAgent(t.number)
	if t.containerID != "" && t.state == StateIdle {
		rctx, cancel := context.WithTimeout(ctx, stopTimeout)
		err := r.engine().Remove(rctx, t.containerID)
		cancel()
		if err != nil {
			return fmt.Errorf("removing the container: %w", err)
		}
	}
	r.revoke(ctx, t.number)
	return r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			if _, err := setState(ctx, tx, t.number, StateHeld, "", t.state); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET held_by = ?, container_id = '' WHERE number = ?`, member, t.number); err != nil {
				return err
			}
			return recordOn(ctx, tx, t.number, audit.Actor{Kind: audit.ActorMember, ID: member}, ActionTakeover, nil)
		})
	})
}

// shortLived starts a container of task t's image on its volume for a
// takeover's git commands, and answers it with the function that removes
// it.
func (r *Runner) shortLived(ctx context.Context, t *task, ws workspaces.Session) (string, func(), error) {
	eng := r.engine()
	name := ContainerName(t.number)
	id, err := eng.Start(ctx, engine.ContainerSpec{
		Name: name + "-takeover", Image: ws.Image, Volumes: map[string]string{name: VolumeMount},
		CPUs: r.opts.CPUs, MemoryMB: r.opts.MemoryMB, Network: r.opts.TaskNetwork,
	})
	if err != nil {
		return "", nil, fmt.Errorf("starting a container for the takeover: %w", err)
	}
	return id, func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			r.log.Warn("removing the takeover's container", "task", t.number, "error", err)
		}
	}, nil
}

// Resume gives held task n back to an agent for the member: the task is
// queued with the resume, which its next start carries out (resumeBranch),
// and admitted like a new start.
func (r *Runner) Resume(ctx context.Context, n int64, member string) error {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	t, err := loadTask(ctx, r.db, n)
	switch {
	case err != nil:
		unlock()
		return err
	case t.archivedAt.Valid:
		unlock()
		return errArchived
	case t.state == StateOffered:
		unlock()
		return errOffered
	case t.state != StateHeld:
		unlock()
		return errNotHeld
	}
	err = r.write(func() error {
		return events.WithTx(ctx, r.db, func(tx *sql.Tx) error {
			if _, err := setState(ctx, tx, n, StateQueued, "", StateHeld); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_tasks SET held_by = '', resume_by = ? WHERE number = ?`, member, n); err != nil {
				return err
			}
			return recordOn(ctx, tx, n, audit.Actor{Kind: audit.ActorMember, ID: member}, ActionResume, nil)
		})
	})
	unlock()
	if err != nil {
		return err
	}
	_, err = r.Admit(ctx, n)
	return err
}

// resumeBranch carries out the resume the start of task t carries, in its
// container id: the repository is moved to the head of the branch at its
// remote, its working tree cleaned, and the notice "resumed by <username>
// at <sha7>" appended.
func (r *Runner) resumeBranch(ctx context.Context, t *task, ws workspaces.Session, id string) error {
	if t.resumeBy == "" {
		return nil
	}
	hb, err := r.openHub(ws.Spec)
	if err != nil {
		return err
	}
	remote, err := remoteOf(ctx, t, ws, hb)
	if err != nil {
		return failed("resume: %s", err.Error())
	}
	code, out, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"sh", "-c", resumeScript, remote, t.branch}, Env: baseEnv(hb.CloneEnv()), Workdir: agent.Workdir, User: agent.User,
	}, gitTimeout)
	if err != nil {
		return err
	}
	if code != 0 {
		return failed("%s", withOutput(fmt.Sprintf("resume: exit code %d", code), out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	head := lines[len(lines)-1]
	var username string
	_ = r.db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, t.resumeBy).Scan(&username)
	if err := r.exec(ctx, `UPDATE outpost_tasks SET resume_by = '' WHERE id = ?`, t.id); err != nil {
		return err
	}
	t.resumeBy = ""
	unlock := r.lock(t.number)
	r.notice(ctx, t, fmt.Sprintf("resumed by %s at %.7s", username, head))
	unlock()
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// cmpErr is err when there is one, else fallback.
func cmpErr(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}
