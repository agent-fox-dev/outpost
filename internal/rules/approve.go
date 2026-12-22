package rules

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The refusals of the land route.
const (
	MsgLanded      = "rule is landed"
	MsgNotApproved = "rule is not approved"
)

// MsgReviseNeedsText refuses a revise of a rule without its new text.
const MsgReviseNeedsText = "revise needs the new text as its comment"

// pushFailed begins the reason of a rule landed whose default branch was
// not pushed to origin: the land route retries the push alone.
const pushFailed = "landed; push to origin failed: "

func init() {
	decisions.OnValidate(decisions.KindRule, func(a decisions.Answer) error {
		if a.Option == "revise" && strings.TrimSpace(a.Comment) == "" {
			return errors.New(MsgReviseNeedsText)
		}
		return nil
	})
	decisions.OnAnswer(decisions.KindRule, onRuleAnswer)
}

// onRuleAnswer acts on the author's answer to a rule decision: approve
// lands the rule, revise rewrites it, discard drops it.
func onRuleAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h := handlersOf(ctx)
	if h == nil {
		return errors.New("no rule writer in the context")
	}
	var id int64
	err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT id FROM outpost_rules WHERE decision_id = ?`, d.ID).Scan(&id)
	if err != nil {
		return fmt.Errorf("the rule of decision %s: %w", d.ID, err)
	}
	switch a.Option {
	case "approve":
		if err := h.set(ctx, id, map[string]any{"state": StateApproved, "reason": ""}); err != nil {
			return err
		}
		_, err = h.land(ctx, id)
	case "revise":
		err = h.revise(ctx, id, d.Title, a)
	case "discard":
		err = h.discard(ctx, id)
	}
	return err
}

// set sets the columns of rule id.
func (h *Handlers) set(ctx context.Context, id int64, cols map[string]any) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error { return store(ctx, tx, id, cols) })
}

// open reads the workspace of rule r and opens its hub.
func (h *Handlers) open(ctx context.Context, r rule) (target, error) {
	tg, err := h.targetOf(ctx, r.workspaceID, r.ID)
	var se *stepError
	if errors.As(err, &se) {
		err = se.err
	}
	return tg, err
}

// land lands approved rule id as package 13 lands, outside its order and
// health check: the three checks reported passed and the change landed
// through the hub, on Parley the default branch then pushed to origin;
// on plain Git its branch merged into the default branch and pushed. A
// landing that fails keeps the rule approved with the reason and tells
// its author with rule_failed. It answers the rule as it is after.
func (h *Handlers) land(ctx context.Context, id int64) (rule, error) {
	r, err := load(ctx, h.DB.SqlDB, id)
	if err != nil {
		return rule{}, err
	}
	lock := h.lockOf(r.workspaceID)
	lock.Lock()
	defer lock.Unlock()
	// Read again under the lock: a landing that held it may have landed
	// the rule already.
	if r, err = load(ctx, h.DB.SqlDB, id); err != nil {
		return rule{}, err
	}
	switch r.State {
	case StateApproved:
	case StateLanded:
		return r, echo.NewHTTPError(http.StatusConflict, MsgLanded)
	default:
		return r, echo.NewHTTPError(http.StatusConflict, MsgNotApproved)
	}
	tg, err := h.open(ctx, r)
	if err != nil {
		return h.failed(ctx, r, "land failed: "+err.Error())
	}
	if tg.ws.LandingItem != 0 {
		return h.failed(ctx, r, fmt.Sprintf("item %d is landing", tg.ws.LandingItem))
	}
	var commit string
	if tg.ws.Hub == hub.KindGit {
		var reason string
		if commit, reason = h.mergeHere(ctx, tg, r); reason != "" {
			return h.failed(ctx, r, reason)
		}
	} else {
		var reason string
		if commit, reason = h.landChange(ctx, tg, r); reason != "" {
			return h.failed(ctx, r, reason)
		}
	}
	if err := h.set(ctx, id, map[string]any{"state": StateLanded, "commit_sha": commit, "reason": ""}); err != nil {
		return rule{}, err
	}
	if tg.ws.Hub == hub.KindParley {
		return h.pushDefault(ctx, tg, id)
	}
	return load(ctx, h.DB.SqlDB, id)
}

// landChange reports the three checks passed on the rule's change and
// lands it, answering the commit, or the reason it did not land.
func (h *Handlers) landChange(ctx context.Context, tg target, r rule) (string, string) {
	if r.Change == nil {
		return "", "land failed: the rule has no change"
	}
	version := 0
	if tg.ws.Hub == hub.KindParley {
		v := r.hubVersion
		if v == nil {
			var err error
			if v, err = tg.hub.ChangeVersion(ctx, r.Change.Number, r.headSHA); err != nil {
				return "", "land failed: " + err.Error()
			}
		}
		if v == nil {
			return "", fmt.Sprintf("change %d has no version for %s", r.Change.Number, short(r.headSHA))
		}
		version = *v
	}
	summary := "rule approved by " + r.Author.Username
	for _, name := range hub.Checks {
		if err := tg.hub.ReportCheck(ctx, hub.Check{Change: r.Change.Number, HubVersion: version, SHA: r.headSHA,
			Name: name, Status: hub.CheckPassed, Summary: summary}); err != nil {
			return "", fmt.Sprintf("land failed: reporting %s: %v", name, err)
		}
	}
	landed, err := tg.hub.Land(ctx, hub.Land{Change: r.Change.Number, HubVersion: version, SHA: r.headSHA, Branch: r.Branch})
	if err != nil {
		return "", "land failed: " + err.Error()
	}
	return landed.SHA, ""
}

// The exit codes of mergeScript beside 0, 10 (the clone or the fetch
// failed) and git's own.
const (
	mergeConflict = 11
	mergePush     = 13
)

// mergeScript clones the default branch $0 of $1, fetches the rule's
// branch $2, merges its head $6 with a merge commit $5 by $3 <$4>,
// aborting a merge that conflicts (exit 11), pushes the merge to the
// default branch (exit 13) and prints it.
const mergeScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo && cd repo &&
git fetch --quiet origin "+refs/heads/$2:refs/remotes/rule/$2" || exit 10
if ! git -c user.name="$3" -c user.email="$4" merge --no-ff --quiet -m "$5" "$6"; then
  if git rev-parse -q --verify MERGE_HEAD >/dev/null; then git merge --abort; exit 11; fi
  exit 10
fi
git push --quiet origin "HEAD:$0" || exit 13
git rev-parse HEAD`

// mergeHere lands rule r on a plain Git workspace, as package 13 merges
// an item: a merge commit of the rule's head into the default branch,
// pushed. It answers the commit, or the reason it did not land.
func (h *Handlers) mergeHere(ctx context.Context, tg target, r rule) (string, string) {
	b, err := h.openBox(ctx, tg)
	if err != nil {
		return "", "land failed: " + err.Error()
	}
	defer b.close()
	code, out, err := b.run(ctx, mergeScript, tg.ws.DefaultBranch, tg.url, r.Branch, committerName, committerEmail,
		"Merge rule "+strconv.FormatInt(r.ID, 10), r.headSHA)
	switch {
	case err != nil:
		return "", "land failed: " + err.Error()
	case code == mergeConflict:
		return "", "land failed: merge conflict"
	case code == mergePush:
		return "", "push failed: " + gitFailure("git push", code, out).Error()
	case code != 0:
		return "", "land failed: " + gitFailure("git merge", code, out).Error()
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1]), ""
}

// pushDefault pushes the default branch of the Parley workspace to
// origin after rule id landed: a failure leaves the rule landed with the
// reason, which the land route retries, and tells its author.
func (h *Handlers) pushDefault(ctx context.Context, tg target, id int64) (rule, error) {
	r, err := load(ctx, h.DB.SqlDB, id)
	if err != nil {
		return rule{}, err
	}
	if _, err := tg.hub.PushDefault(ctx, tg.ws.DefaultBranch); err != nil {
		return h.failed(ctx, r, pushFailed+err.Error())
	}
	if err := h.set(ctx, id, map[string]any{"reason": ""}); err != nil {
		return rule{}, err
	}
	return load(ctx, h.DB.SqlDB, id)
}

// failed records why rule r did not land, keeping its state, and tells
// its author with rule_failed.
func (h *Handlers) failed(ctx context.Context, r rule, reason string) (rule, error) {
	h.log().Warn("rules: rule did not land", "rule", r.ID, "reason", reason)
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := store(ctx, tx, r.ID, map[string]any{"reason": reason}); err != nil {
			return err
		}
		return notify.Notify(ctx, tx, notify.Event{
			Type: notify.TypeRuleFailed, Title: fmt.Sprintf("Rule %d did not land", r.ID), Body: reason,
			Link: "/rules/" + strconv.FormatInt(r.ID, 10),
		}, []string{r.Author.ID})
	})
	if err != nil {
		return rule{}, err
	}
	return load(ctx, h.DB.SqlDB, r.ID)
}

// short is the first seven characters of a commit.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// revise rewrites rule id with the answer's comment: committed on its
// branch and pushed, and a new rule decision titled as the answered one.
func (h *Handlers) revise(ctx context.Context, id int64, title string, a decisions.Answer) error {
	r, err := load(ctx, h.DB.SqlDB, id)
	if err != nil {
		return err
	}
	lock := h.lockOf(r.workspaceID)
	lock.Lock()
	defer lock.Unlock()
	tg, err := h.targetOf(ctx, r.workspaceID, r.ID)
	if err != nil {
		return h.notRevised(ctx, r, title, err)
	}
	b, err := h.openBox(ctx, tg)
	if err != nil {
		return h.notRevised(ctx, r, title, err)
	}
	defer b.close()
	if err := b.clone(ctx, tg, r.Branch); err != nil {
		return h.notRevised(ctx, r, title, err)
	}
	text := revised(r.Form, r.Text, a.Comment, usernameOf(ctx, h.DB.SqlDB, a.By), a.At)
	content := text
	if r.Form == asks.FormSteering {
		old, _, err := b.read(ctx, r.Path)
		if err != nil {
			return h.notRevised(ctx, r, title, err)
		}
		// The rule's own line is the last of its text: an earlier rule may
		// have written the same line.
		if i := strings.LastIndex(old, r.Text); i >= 0 {
			content = old[:i] + text + old[i+len(r.Text):]
		} else {
			content = steeringWith(old, true, text)
		}
	}
	head, err := b.commit(ctx, r.Branch, r.Path, content, "docs: revise "+r.Form+" "+Slug(strings.TrimPrefix(title, "Record rule: ")))
	if err != nil {
		return h.notRevised(ctx, r, title, err)
	}
	version := h.versionOf(ctx, tg, r.Change, head)
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		d, err := decisions.Create(ctx, tx, decisions.New{Kind: decisions.KindRule, TaskNumber: taskOf(r), ItemRef: r.ItemRef,
			Title: title, Body: decisionBody(r.Path, text), To: r.Author.ID})
		if err != nil {
			return err
		}
		return store(ctx, tx, id, map[string]any{"text": text, "head_sha": head, "hub_version": version,
			"decision_id": d.ID, "state": StateProposed})
	})
}

// notRevised records on the rule's task or item that it was not revised,
// and asks the rule decision titled title again with the rule's text, so
// that its author can answer once more.
func (h *Handlers) notRevised(ctx context.Context, r rule, title string, err error) error {
	if nerr := h.notice(ctx, taskOf(r), r.ItemRef, fmt.Sprintf("rule %d not revised: %v", r.ID, err)); nerr != nil {
		h.log().Warn("rules: recording a notice", "rule", r.ID, "error", nerr)
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		d, err := decisions.Create(ctx, tx, decisions.New{Kind: decisions.KindRule, TaskNumber: taskOf(r), ItemRef: r.ItemRef,
			Title: title, Body: decisionBody(r.Path, r.Text), To: r.Author.ID})
		if err != nil {
			return err
		}
		return store(ctx, tx, r.ID, map[string]any{"decision_id": d.ID, "state": StateProposed})
	})
}

// taskOf is the rule's task number, 0 for an item's.
func taskOf(r rule) int64 {
	if r.TaskNumber == nil {
		return 0
	}
	return *r.TaskNumber
}

// discard drops rule id: its change abandoned where it has one. A change
// the hub would not abandon leaves the notice "rule <id> discarded; change
// <n> not closed: <reason>" on the rule's task or item, and the rule is
// discarded all the same.
func (h *Handlers) discard(ctx context.Context, id int64) error {
	r, err := load(ctx, h.DB.SqlDB, id)
	if err != nil {
		return err
	}
	if r.Change != nil {
		tg, err := h.open(ctx, r)
		if err == nil {
			err = tg.hub.AbandonChange(ctx, r.Change.Number)
		}
		if err != nil {
			text := fmt.Sprintf("rule %d discarded; change %d not closed: %v", r.ID, r.Change.Number, err)
			if nerr := h.notice(ctx, taskOf(r), r.ItemRef, text); nerr != nil {
				h.log().Warn("rules: recording a notice", "rule", r.ID, "error", nerr)
			}
		}
	}
	return h.set(ctx, id, map[string]any{"state": StateDiscarded, "reason": ""})
}

// landRoute serves POST /rules/:id/land for the rule's author: an
// approved rule is landed again; a landed one whose push to origin
// failed is pushed again; anything else is refused.
func (h *Handlers) landRoute(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	ctx := c.Request().Context()
	r, err := load(ctx, h.DB.SqlDB, id)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	if err != nil {
		return err
	}
	if r.Author.ID != me {
		return echo.NewHTTPError(http.StatusForbidden, "only "+r.Author.Username+" can land this rule")
	}
	switch {
	case r.State == StateLanded && strings.HasPrefix(r.Reason, pushFailed):
		lock := h.lockOf(r.workspaceID)
		lock.Lock()
		tg, err := h.open(ctx, r)
		if err == nil {
			r, err = h.pushDefault(ctx, tg, id)
		}
		lock.Unlock()
		if err != nil {
			return err
		}
	case r.State == StateLanded:
		return echo.NewHTTPError(http.StatusConflict, MsgLanded)
	case r.State == StateApproved:
		if r, err = h.land(ctx, id); err != nil {
			return err
		}
	default:
		return echo.NewHTTPError(http.StatusConflict, MsgNotApproved)
	}
	return c.JSON(http.StatusOK, r.View)
}
