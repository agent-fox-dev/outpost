// Package asks holds what agents and the item engine ask people:
// requests, which an agent asks through request_human, and decisions
// (package decisions), stored alike in outpost_asks.
package asks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/mcp"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The kinds of a request.
const (
	KindQuestion = "question"
	KindChoice   = "choice"
	KindConfirm  = "confirm"
)

// SourceRequest is the source of a request from the route or
// request_human.
const SourceRequest = "request"

// The refusals of the request routes.
const (
	MsgBadKind          = "kind must be question, choice or confirm"
	MsgBadQuestion      = "question must be 1 to 2000 characters"
	MsgChoiceOptions    = "choice needs 2 to 10 options"
	MsgDistinctOptions  = "options must be distinct"
	MsgOptionsForChoice = "options apply to choice"
	MsgRequestNotFound  = "request not found"
	MsgAnswered         = "request already answered"
	MsgCancelled        = "request cancelled"
	MsgBadAnswer        = "answer must be 1 to 10000 characters"
	MsgYesOrNo          = "answer must be yes or no"
	MsgOnlyAPerson      = "only a person can answer"
)

// The limits of a request.
const (
	maxQuestionRunes = 2000
	maxAnswerRunes   = 10000
	minOptions       = 2
	maxOptions       = 10
)

// The audit action and subject of an answered request.
const (
	ActionRequestAnswer = "request.answer"
	SubjectRequest      = "request"
)

// RequestSpec is a request to create: To is the addressee's user id. A
// request of an item gives ItemRef and no TaskNumber.
type RequestSpec struct {
	TaskNumber int64
	ItemRef    string
	Kind       string
	Question   string
	Options    []string
	To         string
	Source     string
}

// CreateRequest stores an open request of the spec in tx, addressed to To
// as given (no redirect), notifies its addressee, and answers it.
// Confirm's options are yes and no, a question's none.
func CreateRequest(ctx context.Context, tx *sql.Tx, spec RequestSpec) (Ask, error) {
	if spec.ItemRef == "" {
		// Read in the transaction that stores it, so an archive cannot
		// come between the check and the insert.
		var archived sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM outpost_tasks WHERE number = ?`, spec.TaskNumber).Scan(&archived); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Ask{}, echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
			}
			return Ask{}, err
		}
		if archived.Valid {
			return Ask{}, echo.NewHTTPError(http.StatusConflict, tasks.MsgArchived)
		}
	}
	options := spec.Options
	switch spec.Kind {
	case KindConfirm:
		options = []string{"yes", "no"}
	case KindQuestion:
		options = []string{}
	}
	a, err := Insert(ctx, tx, Ask{
		ID: uuid.NewString(), Type: TypeRequest, TaskNumber: spec.TaskNumber, ItemRef: spec.ItemRef, Kind: spec.Kind,
		Text: spec.Question, Options: options, ToID: spec.To, Source: spec.Source,
	})
	if err != nil {
		return Ask{}, err
	}
	title, link := fmt.Sprintf("Task %d asks you", a.TaskNumber), fmt.Sprintf("/tasks/%d", a.TaskNumber)
	if a.ItemRef != "" {
		title, link = "Item "+a.ItemRef+" asks you", "/items/"+a.ItemRef
	}
	return a, notify.Notify(ctx, tx, notify.Event{Type: notify.TypeRequest, Title: title, Body: a.Text, Link: link}, []string{a.ToID})
}

// Cancel cancels the open request id in tx; no answer handler runs, and a
// request no longer open is left as it is.
func Cancel(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE id = ? AND state = ?`, StateCancelled, id, StateOpen)
	return err
}

// CancelFunc is told, in the transaction, of an open request of its
// source that an archive or an abandon cancels.
type CancelFunc func(ctx context.Context, tx *sql.Tx, a Ask) error

var cancelHooks struct {
	mu sync.Mutex
	m  map[string]CancelFunc
}

// OnCancel makes fn told of the requests whose Source starts with
// "<prefix>:" that the archive of their task or the abandon of their item
// cancels, before they are; an error rolls the archive or abandon back.
func OnCancel(prefix string, fn CancelFunc) {
	cancelHooks.mu.Lock()
	defer cancelHooks.mu.Unlock()
	if cancelHooks.m == nil {
		cancelHooks.m = map[string]CancelFunc{}
	}
	cancelHooks.m[prefix] = fn
}

// tellCancelled tells the cancel hooks of the open requests where selects
// (over outpost_asks a) that they are cancelled.
func tellCancelled(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, `SELECT a.id, a.source FROM outpost_asks a WHERE a.type = 'request' AND a.state = 'open'
		AND a.source <> '' AND `+where, args...)
	if err != nil {
		return err
	}
	type told struct {
		id string
		fn CancelFunc
	}
	var todo []told
	for rows.Next() {
		var id, source string
		if err := rows.Scan(&id, &source); err != nil {
			rows.Close()
			return err
		}
		prefix, _, _ := strings.Cut(source, ":")
		cancelHooks.mu.Lock()
		fn := cancelHooks.m[prefix]
		cancelHooks.mu.Unlock()
		if fn != nil {
			todo = append(todo, told{id, fn})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range todo {
		a, err := Load(ctx, tx, t.id)
		if err != nil {
			return err
		}
		if err := t.fn(ctx, tx, a); err != nil {
			return err
		}
	}
	return nil
}

// cancelArchived cancels the archived task n's open asks in tx, telling
// the cancel hooks of its requests first.
func cancelArchived(ctx context.Context, tx *sql.Tx, n int64) error {
	if err := tellCancelled(ctx, tx, `a.task_number = ?`, n); err != nil {
		return err
	}
	return cancelOpen(ctx, tx, n)
}

// requestView is a request as the API answers it.
type requestView struct {
	ID         string   `json:"id"`
	TaskNumber int64    `json:"task_number"`
	Kind       string   `json:"kind"`
	Question   string   `json:"question"`
	Options    []string `json:"options"`
	To         Person   `json:"to"`
	State      string   `json:"state"`
	CreatedAt  string   `json:"created_at"`
	Answer     *string  `json:"answer,omitempty"`
	AnsweredBy *Person  `json:"answered_by,omitempty"`
	AnsweredAt *string  `json:"answered_at,omitempty"`
}

func viewOfRequest(a Ask) requestView {
	v := requestView{
		ID: a.ID, TaskNumber: a.TaskNumber, Kind: a.Kind, Question: a.Text, Options: a.Options,
		To: Person{ID: a.ToID, Username: a.ToUsername}, State: a.State, CreatedAt: a.CreatedAt,
	}
	if a.State == StateAnswered {
		v.Answer, v.AnsweredBy, v.AnsweredAt = &a.Answer, a.AnsweredBy, &a.AnsweredAt
	}
	return v
}

// Handlers serves the request routes.
type Handlers struct {
	DB     *apikit.DB
	TeamID string
	Logger *slog.Logger
}

// Register mounts POST /tasks/:n/requests, POST /requests/:id/answer and
// GET /me/inbox on the API group, behind the team's membership check.
func (h *Handlers) Register(api *echo.Group) {
	member := team.RequireMember(h.DB.SqlDB, h.TeamID)
	api.POST("/tasks/:n/requests", h.ask, member)
	api.POST("/requests/:id/answer", h.answer, member)
	// Outside the /me group, whose routes need the scope me:manage.
	api.GET("/me/inbox", h.inbox, member, team.RequirePerson)
}

// taskRow is the part of a task the requests read.
type taskRow struct {
	id       string
	number   int64
	ownerID  string
	archived bool
}

// ownedTask reads task :n for its owner (or the owner's session token);
// anyone else is answered 404 "task not found".
func (h *Handlers) ownedTask(c echo.Context) (taskRow, error) {
	me, err := team.CallerID(c)
	if err != nil {
		return taskRow{}, err
	}
	var t taskRow
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err == nil {
		var archived sql.NullString
		err = h.DB.SqlDB.QueryRowContext(c.Request().Context(),
			`SELECT id, number, owner_id, archived_at FROM outpost_tasks WHERE number = ?`, n).
			Scan(&t.id, &t.number, &t.ownerID, &archived)
		t.archived = archived.Valid
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, strconv.ErrSyntax) || errors.Is(err, strconv.ErrRange) {
			return taskRow{}, echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
		}
		return taskRow{}, err
	}
	// Only the owner asks on the task's behalf; a member it is shared with
	// is refused, anyone else does not see it.
	role, err := tasks.Role(c.Request().Context(), h.DB.SqlDB, t.number, me)
	switch {
	case err != nil:
		return taskRow{}, err
	case role == tasks.RoleNone:
		return taskRow{}, echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
	case role < tasks.RoleOwner:
		return taskRow{}, echo.NewHTTPError(http.StatusForbidden, tasks.MsgOnlyOwner)
	}
	return t, nil
}

// ask serves POST /tasks/:n/requests {kind, question, options, to}: the
// request is checked in the order of the rules, addressed to to when the
// owner (in this package the only member who may answer for the task),
// else to the owner with a notice saying why, and answered 201 at once.
func (h *Handlers) ask(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "drive"); err != nil {
		return err
	}
	t, err := h.ownedTask(c)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	spec, to, err := parseRequest(fields)
	if err != nil {
		return err
	}
	if t.archived {
		return echo.NewHTTPError(http.StatusConflict, tasks.MsgArchived)
	}
	ctx := c.Request().Context()
	owner := usernameOf(ctx, h.DB.SqlDB, t.ownerID)
	var notices []string
	spec.TaskNumber, spec.To, spec.Source = t.number, t.ownerID, SourceRequest
	if to != "" && to != t.ownerID && to != owner {
		// A member who drives the task may answer for it; anyone else's
		// request goes to the owner.
		var id string
		_ = h.DB.SqlDB.QueryRowContext(ctx, `SELECT id FROM users WHERE id = ? OR username = ? ORDER BY id = ? DESC LIMIT 1`, to, to, to).Scan(&id)
		if role, err := tasks.Role(ctx, h.DB.SqlDB, t.number, id); err == nil && id != "" && role >= tasks.RoleDriver {
			spec.To = id
		} else {
			notices = append(notices, fmt.Sprintf("request addressed to %s: %s cannot answer for this task", owner, to))
		}
	}
	var a Ask
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		a, err = CreateRequest(ctx, tx, spec)
		return err
	})
	if err != nil {
		return err
	}
	// The request is stored: a notice that cannot be appended is logged,
	// not answered as an error a client would retry.
	notices = append(notices, fmt.Sprintf("asked %s: %s", a.ToUsername, a.Text))
	for _, text := range notices {
		if _, err := tasks.AppendEvent(ctx, h.DB.SqlDB, t.id, agent.KindNotice, "", map[string]any{"text": text}); err != nil {
			h.logger().Warn("appending a request's notice", "task", t.number, "request", a.ID, "error", err)
		}
	}
	return c.JSON(http.StatusCreated, viewOfRequest(a))
}

// parseRequest reads a request's fields by the rules, in their order, and
// answers it and the addressee given, "" for none.
func parseRequest(fields map[string]json.RawMessage) (RequestSpec, string, error) {
	var spec RequestSpec
	if !stringField(fields, "kind", &spec.Kind) || !slices.Contains([]string{KindQuestion, KindChoice, KindConfirm}, spec.Kind) {
		return spec, "", bad(MsgBadKind)
	}
	if !stringField(fields, "question", &spec.Question) {
		return spec, "", bad(MsgBadQuestion)
	}
	if n := utf8.RuneCountInString(spec.Question); n < 1 || n > maxQuestionRunes {
		return spec, "", bad(MsgBadQuestion)
	}
	raw, given := fields["options"]
	given = given && string(raw) != "null"
	if given && json.Unmarshal(raw, &spec.Options) != nil {
		return spec, "", bad(MsgChoiceOptions)
	}
	switch {
	case spec.Kind == KindChoice && (len(spec.Options) < minOptions || len(spec.Options) > maxOptions):
		return spec, "", bad(MsgChoiceOptions)
	case spec.Kind == KindChoice && len(slices.Compact(slices.Sorted(slices.Values(spec.Options)))) != len(spec.Options):
		return spec, "", bad(MsgDistinctOptions)
	case spec.Kind != KindChoice && given:
		return spec, "", bad(MsgOptionsForChoice)
	}
	var to string
	if _, ok := fields["to"]; ok && !stringField(fields, "to", &to) {
		return spec, "", bad("to must be a member's id or username")
	}
	return spec, to, nil
}

// stringField reads the string field key into v; false for a value that
// is not a string. An absent field leaves v as it is.
func stringField(fields map[string]json.RawMessage, key string, v *string) bool {
	raw, ok := fields[key]
	if !ok || string(raw) == "null" {
		return true
	}
	return json.Unmarshal(raw, v) == nil
}

// bad is a 400 with the message.
func bad(msg string) error { return echo.NewHTTPError(http.StatusBadRequest, msg) }

// answer serves POST /requests/:id/answer {answer, record} for the
// request's addressee: it is marked answered with the audit entry
// request.answer, then the answer is sent to the task as a message by
// the answerer, waking it when asleep. With record {form} the answer is
// then written down as a rule, and the view carries it as rule, null
// when it could not be written.
func (h *Handlers) answer(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "drive"); err != nil {
		return err
	}
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType == "admin_token" {
		return echo.NewHTTPError(http.StatusForbidden, MsgOnlyAPerson)
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	a, err := h.answerable(ctx, c.Param("id"), me)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	var answer string
	if !stringField(fields, "answer", &answer) {
		return bad(MsgBadAnswer)
	}
	if err := fits(a, answer); err != nil {
		return err
	}
	form, err := RecordForm(fields["record"])
	if err != nil {
		return err
	}
	now := clock.From(ctx)()
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ?, answer = ?, answered_by = ?, answered_at = ?
			WHERE id = ? AND state = ?`, StateAnswered, answer, me, format(now), a.ID, StateOpen)
		if err != nil {
			return err
		}
		if changed, err := res.RowsAffected(); err != nil || changed == 0 {
			if err != nil {
				return err
			}
			// Answered or cancelled since it was read.
			var state string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM outpost_asks WHERE id = ?`, a.ID).Scan(&state); err != nil {
				return err
			}
			return refuseClosed(state)
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			At: now, Actor: audit.ActorFrom(c), Action: ActionRequestAnswer, SubjectKind: SubjectRequest, SubjectID: a.ID,
			Details: map[string]any{"task_number": a.TaskNumber, "kind": a.Kind},
		}); err != nil {
			return err
		}
		return notifyAnswer(ctx, tx, a, me, answer)
	})
	if err != nil {
		return err
	}
	if fn := answerHandler(a.Source); fn != nil {
		if err := fn(ctx, h.DB.SqlDB, a, me, answer); err != nil {
			h.logger().Error(fmt.Sprintf("request %s: answer not handled: %v", a.ID, err))
		}
	} else {
		text := fmt.Sprintf("Answer to %q: %s", a.Text, answer)
		if err := tasks.Send(ctx, a.TaskNumber, me, text, "an answer"); err != nil {
			h.logger().Error(fmt.Sprintf("request %s: message not delivered: %v", a.ID, err))
		}
	}
	if a, err = Load(ctx, h.DB.SqlDB, a.ID); err != nil {
		return err
	}
	if form == "" {
		return c.JSON(http.StatusOK, viewOfRequest(a))
	}
	// The answer took effect; the rule is written after it, whatever
	// becomes of it.
	rule := Record(context.WithoutCancel(ctx), Recorded{Ask: a, AnswererID: me, Answer: answer, Form: form, At: now})
	v, err := WithRule(viewOfRequest(a), rule)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, v)
}

// answerable loads the open request id that me may answer: its
// addressee, or a Driver of its task answering for the owner unless only
// the addressee may.
func (h *Handlers) answerable(ctx context.Context, id, me string) (Ask, error) {
	a, err := Load(ctx, h.DB.SqlDB, id)
	if errors.Is(err, ErrNotFound) || (err == nil && a.Type != TypeRequest) {
		return Ask{}, echo.NewHTTPError(http.StatusNotFound, MsgRequestNotFound)
	}
	if err != nil {
		return Ask{}, err
	}
	if a.ToID != me {
		if addresseeOnly(a.Source) {
			return Ask{}, echo.NewHTTPError(http.StatusForbidden, "this request is addressed to "+a.ToUsername)
		}
		ok, err := tasks.AnswersFor(ctx, h.DB.SqlDB, a.TaskNumber, a.ToID, me)
		if err != nil {
			return Ask{}, err
		}
		if !ok {
			return Ask{}, echo.NewHTTPError(http.StatusForbidden, "this request is addressed to "+a.ToUsername)
		}
	}
	return a, refuseClosed(a.State)
}

// AnswerHandler takes the answer to a request in place of the message to
// the task's agent: the request, the answerer's user id and the answer.
type AnswerHandler func(ctx context.Context, db *sql.DB, a Ask, answererID, answer string) error

var answerHandlers struct {
	mu sync.Mutex
	m  map[string]AnswerHandler
}

// RegisterAnswerHandler makes fn take the answers to the requests whose
// Source starts with "<prefix>:", so that the package that made them,
// which this one does not import, acts on them; their agent is sent no
// message.
func RegisterAnswerHandler(prefix string, fn AnswerHandler) {
	answerHandlers.mu.Lock()
	defer answerHandlers.mu.Unlock()
	if answerHandlers.m == nil {
		answerHandlers.m = map[string]AnswerHandler{}
	}
	answerHandlers.m[prefix] = fn
}

// addresseeOnlySources are the source prefixes whose requests only their
// addressee answers.
var addresseeOnlySources sync.Map

// AddresseeOnly makes the requests whose Source starts with "<prefix>:"
// answerable by their addressee alone, not by the Drivers who answer for
// a task's owner.
func AddresseeOnly(prefix string) { addresseeOnlySources.Store(prefix, true) }

// addresseeOnly reports whether only the addressee answers a request of
// the source.
func addresseeOnly(source string) bool {
	prefix, _, ok := strings.Cut(source, ":")
	if !ok {
		return false
	}
	_, only := addresseeOnlySources.Load(prefix)
	return only
}

// answerHandler is the handler of a request's source, nil for none.
func answerHandler(source string) AnswerHandler {
	prefix, _, ok := strings.Cut(source, ":")
	if !ok {
		return nil
	}
	answerHandlers.mu.Lock()
	defer answerHandlers.mu.Unlock()
	return answerHandlers.m[prefix]
}

// notifyAnswer tells the task's owner of an answer by someone else.
func notifyAnswer(ctx context.Context, tx *sql.Tx, a Ask, by, answer string) error {
	var owner string
	query, ref, what, link := `SELECT owner_id FROM outpost_tasks WHERE number = ?`, any(a.TaskNumber),
		fmt.Sprintf("task %d", a.TaskNumber), fmt.Sprintf("/tasks/%d", a.TaskNumber)
	if a.TaskNumber == 0 && a.ItemRef != "" {
		query, ref, what, link = `SELECT owner_id FROM outpost_items WHERE number = ?`, a.ItemRef, "item "+a.ItemRef, "/items/"+a.ItemRef
	}
	if err := tx.QueryRowContext(ctx, query, ref).Scan(&owner); err != nil {
		return err
	}
	if owner == by {
		return nil
	}
	return notify.Notify(ctx, tx, notify.Event{
		Type: notify.TypeAnswer, Title: fmt.Sprintf("%s answered on %s", usernameOf(ctx, tx, by), what),
		Body: answer, Link: link,
	}, []string{owner})
}

// refuseClosed refuses an answer to a request in the state, nil for an
// open one.
func refuseClosed(state string) error {
	switch state {
	case StateAnswered:
		return echo.NewHTTPError(http.StatusConflict, MsgAnswered)
	case StateCancelled:
		return echo.NewHTTPError(http.StatusConflict, MsgCancelled)
	}
	return nil
}

// fits refuses an answer that does not fit the request's kind.
func fits(a Ask, answer string) error {
	switch a.Kind {
	case KindChoice:
		if !slices.Contains(a.Options, answer) {
			return bad("answer must be one of: " + strings.Join(a.Options, ", "))
		}
	case KindConfirm:
		if answer != "yes" && answer != "no" {
			return bad(MsgYesOrNo)
		}
	default:
		if n := utf8.RuneCountInString(answer); n < 1 || n > maxAnswerRunes {
			return bad(MsgBadAnswer)
		}
	}
	return nil
}

func (h *Handlers) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func init() {
	// Archiving a task cancels its open requests and decisions.
	tasks.OnArchive(cancelArchived)
	// Every task view carries the caller's status.
	tasks.SetStatus(taskStatus)
	mcp.MustRegister(mcp.Tool{
		Name: "request_human",
		Description: "Ask a person a question and go on: the call answers at once, and the answer arrives later " +
			"as a message, the task woken if it is asleep. kind is question (a free answer), choice (one of options, " +
			"2 to 10) or confirm (yes or no); to is a member's id or username, by default the task's owner.",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"number":   {Type: mcp.Integer, Description: "The task's number.", Required: true},
			"kind":     {Type: mcp.String, Description: "question, choice or confirm.", Required: true},
			"question": {Type: mcp.String, Description: "The question, 1 to 2000 characters.", Required: true},
			"options":  {Type: mcp.Strings, Description: "For choice: 2 to 10 distinct options."},
			"to":       {Type: mcp.String, Description: "The member to ask, by id or username; the task's owner by default."},
		}),
		Method: http.MethodPost, Path: "/tasks/{number}/requests",
	})
}

// workspaceKinds are the kinds of decision an item raises about its
// workspace, and its rule decisions, which outlive the item.
var workspaceKinds = []any{"policy", "main_red", "origin", KindRule}

// notWorkspaceKind leaves out the kinds workspaceKinds lists.
var notWorkspaceKind = ` AND kind NOT IN (?` + strings.Repeat(", ?", len(workspaceKinds)-1) + `)`

// keptWhileHeld are the sources whose requests outlive a takeover of
// their item.
var keptWhileHeld sync.Map

// KeepWhileHeld makes the requests of the source (the prefix of
// "<prefix>:...") stay open when their item is taken over.
func KeepWhileHeld(prefix string) { keptWhileHeld.Store(prefix, true) }

// CancelForHold is CancelForItem for an item taken over: the requests of a
// source KeepWhileHeld names stay open, their cancel hooks not told.
func CancelForHold(ctx context.Context, tx *sql.Tx, itemRef string) error {
	where, args := `a.item_ref = ?`, []any{itemRef}
	keep, keepArgs := "", []any{}
	keptWhileHeld.Range(func(k, _ any) bool {
		keep += ` AND source NOT LIKE ?`
		keepArgs = append(keepArgs, k.(string)+":%")
		return true
	})
	if err := tellCancelled(ctx, tx, where+strings.ReplaceAll(keep, "source", "a.source"), append(args, keepArgs...)...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE item_ref = ? AND state = ?`+notWorkspaceKind+keep, append(append([]any{StateCancelled, itemRef, StateOpen}, workspaceKinds...), keepArgs...)...)
	return err
}

// CancelForItem cancels in tx every open request and decision of the item
// itemRef, as an abandon does, but its decisions about the workspace
// (policy, main_red and origin) and its rule decisions. No answer handler runs; the cancel hooks
// of its requests are told.
func CancelForItem(ctx context.Context, tx *sql.Tx, itemRef string) error {
	if err := tellCancelled(ctx, tx, `a.item_ref = ?`, itemRef); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE item_ref = ? AND state = ?`+notWorkspaceKind, append([]any{StateCancelled, itemRef, StateOpen}, workspaceKinds...)...)
	return err
}
