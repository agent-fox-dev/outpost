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

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The kinds of work an offer hands over.
const (
	KindTask = "task"
	KindItem = "item"
)

// The states of an offer.
const (
	StateOpen      = "open"
	StateAccepted  = "accepted"
	StateDeclined  = "declined"
	StateWithdrawn = "withdrawn"
)

// SourceOffer is the source prefix of an offer's request: "offer:<id>".
const SourceOffer = "offer"

// The audited actions of offers.
const (
	ActionOfferCreate   = "offer.create"
	ActionOfferAccept   = "offer.accept"
	ActionOfferDecline  = "offer.decline"
	ActionOfferWithdraw = "offer.withdraw"
	SubjectOffer        = "offer"
	SubjectTask         = "task"
)

// The refusals of the offer routes.
const (
	MsgOfferSelf     = "cannot offer to yourself"
	MsgMemberMissing = "member not found"
	MsgOfferOpen     = "an offer is already open"
	MsgOfferNotFound = "offer not found"
	MsgBadTo         = "to must be a member's id or username"
	MsgNotApplied    = "the offer was not applied; answer again"
)

// Person is a member as an offer names them.
type Person struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// Offer is an offer as the API answers it.
type Offer struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Ref       int64  `json:"ref"`
	From      Person `json:"from"`
	To        Person `json:"to"`
	State     string `json:"state"`
	CreatedAt string `json:"created_at"`
	DecidedAt string `json:"decided_at,omitempty"`
	requestID string
}

// Handlers serves the offer routes.
type Handlers struct {
	DB     *apikit.DB
	TeamID string
	Logger *slog.Logger
	// SpawnsPerDay is the team's day limit of spawns; zero means
	// SpawnsPerDay.
	SpawnsPerDay int
}

// Register mounts POST /tasks/:n/offer, /items/:n/offer and
// /offers/:id/withdraw on the API group, behind the team's membership
// check.
func (h *Handlers) Register(api *echo.Group) {
	member := team.RequireMember(h.DB.SqlDB, h.TeamID)
	api.POST("/tasks/:n/offer", h.offerTask, member)
	api.POST("/items/:n/offer", h.offerItem, member)
	api.POST("/offers/:id/withdraw", h.withdraw, member)
	api.POST("/tasks/:n/spawn", h.spawn, member)
}

// work is the task or item an offer hands over, as the offer reads it.
type work struct {
	kind    string
	ref     int64
	title   string
	ownerID string
}

// refusal is the error of a request refused with the status and message.
func refusal(status int, message string) error { return echo.NewHTTPError(status, message) }

// number reads the route's :n.
func number(c echo.Context) (int64, error) {
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil || n < 1 {
		return 0, refusal(http.StatusNotFound, tasks.MsgTaskNotFound)
	}
	return n, nil
}

// offerTask serves POST /tasks/:n/offer {to}: the task's owner offers it
// to another member.
func (h *Handlers) offerTask(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "drive"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	n, err := number(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	role, err := tasks.Role(ctx, h.DB.SqlDB, n, me)
	if err != nil {
		return err
	}
	if role == tasks.RoleNone {
		return refusal(http.StatusNotFound, tasks.MsgTaskNotFound)
	}
	if _, ok := sessions.TaskOf(c); ok {
		return refusal(http.StatusForbidden, tasks.MsgNoSession)
	}
	if role != tasks.RoleOwner {
		return refusal(http.StatusForbidden, tasks.MsgOnlyOwner)
	}
	var archived sql.NullString
	w := work{kind: KindTask, ref: n}
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT title, owner_id, archived_at FROM outpost_tasks WHERE number = ?`, n).
		Scan(&w.title, &w.ownerID, &archived); err != nil {
		return err
	}
	if archived.Valid {
		return refusal(http.StatusConflict, tasks.MsgArchived)
	}
	return h.offer(c, me, w)
}

// offerItem serves POST /items/:n/offer {to}: the item's owner offers it
// to another member.
func (h *Handlers) offerItem(c echo.Context) error {
	if err := apikit.RequirePermission(c, "items", "write"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil || n < 1 {
		return refusal(http.StatusNotFound, items.MsgNotFound)
	}
	ctx := c.Request().Context()
	w := work{kind: KindItem, ref: n}
	var state string
	err = h.DB.SqlDB.QueryRowContext(ctx, `SELECT title, owner_id, state FROM outpost_items WHERE number = ?`, n).
		Scan(&w.title, &w.ownerID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return refusal(http.StatusNotFound, items.MsgNotFound)
	}
	if err != nil {
		return err
	}
	if w.ownerID != me {
		return refusal(http.StatusForbidden, tasks.MsgOnlyOwner)
	}
	if state == items.StateDone || state == items.StateAbandoned {
		return refusal(http.StatusConflict, "item is "+state)
	}
	return h.offer(c, me, w)
}

// offer reads the body's to and offers the work to that member, answering
// the offer 201.
func (h *Handlers) offer(c echo.Context, me string, w work) error {
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	var to string
	if raw, ok := fields["to"]; !ok || json.Unmarshal(raw, &to) != nil || to == "" {
		return refusal(http.StatusBadRequest, MsgBadTo)
	}
	ctx := c.Request().Context()
	receiver, err := member(ctx, h.DB.SqlDB, h.TeamID, to)
	if err != nil {
		return err
	}
	if receiver.ID == me {
		return refusal(http.StatusBadRequest, MsgOfferSelf)
	}
	var o Offer
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var err error
		o, err = create(ctx, tx, w, receiver.ID, audit.ActorFrom(c))
		return err
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, o)
}

// member is the team's member named by id or username; teamID "" takes
// the team of the server's database, which holds one.
func member(ctx context.Context, q querier, teamID, ref string) (Person, error) {
	var p Person
	err := q.QueryRowContext(ctx, `SELECT u.id, u.username FROM users u
		JOIN org_members m ON m.user_id = u.id AND (m.org_id = ? OR ? = '')
		WHERE u.id = ? OR u.username = ? ORDER BY u.id = ? DESC LIMIT 1`, teamID, teamID, ref, ref, ref).Scan(&p.ID, &p.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return Person{}, refusal(http.StatusBadRequest, MsgMemberMissing)
	}
	return p, err
}

// question is the question of an offer's request.
func question(ctx context.Context, q querier, w work, from string) string {
	return fmt.Sprintf("Accept %s %d '%s' from %s?", w.kind, w.ref, w.title, usernameOf(ctx, q, from))
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// usernameOf is the member's username, "" for none.
func usernameOf(ctx context.Context, q querier, id string) string {
	var name string
	_ = q.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, id).Scan(&name)
	return name
}

// now is the time as the store keeps it.
func now(ctx context.Context) (time.Time, string) {
	t := clock.From(ctx)()
	return t, t.UTC().Format(audit.TimeLayout)
}

// create stores in tx an open offer of the work from its owner to the
// member, with its request, and records offer.create by the actor. A work
// that holds an open offer answers 409 MsgOfferOpen.
func create(ctx context.Context, tx *sql.Tx, w work, to string, actor audit.Actor) (Offer, error) {
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_offers WHERE kind = ? AND ref = ? AND state = ?)`,
		w.kind, w.ref, StateOpen).Scan(&open); err != nil {
		return Offer{}, err
	}
	if open {
		return Offer{}, refusal(http.StatusConflict, MsgOfferOpen)
	}
	at, stamp := now(ctx)
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_offers (id, kind, ref, from_id, to_id, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, id, w.kind, w.ref, w.ownerID, to, StateOpen, stamp); err != nil {
		return Offer{}, err
	}
	if err := ask(ctx, tx, id, w.kind, w.ref, to, question(ctx, tx, w, w.ownerID)); err != nil {
		return Offer{}, err
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		At: at, Actor: actor, Action: ActionOfferCreate, SubjectKind: SubjectOffer, SubjectID: id,
		Details: map[string]any{"kind": w.kind, "ref": w.ref, "to": to},
	}); err != nil {
		return Offer{}, err
	}
	return load(ctx, tx, id)
}

// ask makes the confirm request of the offer id to the member and makes
// it the offer's request.
func ask(ctx context.Context, tx *sql.Tx, id, kind string, ref int64, to, text string) error {
	spec := asks.RequestSpec{Kind: asks.KindConfirm, Question: text, To: to, Source: SourceOffer + ":" + id}
	if kind == KindTask {
		spec.TaskNumber = ref
	} else {
		spec.ItemRef = items.Ref(ref)
	}
	a, err := asks.CreateRequest(ctx, tx, spec)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE outpost_offers SET request_id = ? WHERE id = ?`, a.ID, id)
	return err
}

// load reads the offer id.
func load(ctx context.Context, q querier, id string) (Offer, error) {
	var o Offer
	var decided sql.NullString
	err := q.QueryRowContext(ctx, `SELECT o.id, o.kind, o.ref, o.from_id, COALESCE(f.username, ''), o.to_id,
		COALESCE(t.username, ''), o.state, o.request_id, o.created_at, o.decided_at
		FROM outpost_offers o LEFT JOIN users f ON f.id = o.from_id LEFT JOIN users t ON t.id = o.to_id
		WHERE o.id = ?`, id).Scan(&o.ID, &o.Kind, &o.Ref, &o.From.ID, &o.From.Username, &o.To.ID, &o.To.Username,
		&o.State, &o.requestID, &o.CreatedAt, &decided)
	if errors.Is(err, sql.ErrNoRows) {
		return Offer{}, refusal(http.StatusNotFound, MsgOfferNotFound)
	}
	o.DecidedAt = decided.String
	return o, err
}

// decide moves the open offer to the state in tx and records the action
// by the actor; an offer no longer open is left as it is and answers
// false.
func decide(ctx context.Context, tx *sql.Tx, o Offer, state, action string, actor audit.Actor) (bool, error) {
	at, stamp := now(ctx)
	res, err := tx.ExecContext(ctx, `UPDATE outpost_offers SET state = ?, decided_at = ? WHERE id = ? AND state = ?`,
		state, stamp, o.ID, StateOpen)
	if err != nil {
		return false, err
	}
	if changed, err := res.RowsAffected(); err != nil || changed == 0 {
		return false, err
	}
	return true, audit.Record(ctx, tx, audit.Entry{
		At: at, Actor: actor, Action: action, SubjectKind: SubjectOffer, SubjectID: o.ID,
		Details: map[string]any{"kind": o.Kind, "ref": o.Ref, "to": o.To.ID},
	})
}

// withdraw serves POST /offers/:id/withdraw: the owner who made an open
// offer takes it back, its request cancelled.
func (h *Handlers) withdraw(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	o, err := load(ctx, h.DB.SqlDB, c.Param("id"))
	if err != nil {
		return err
	}
	resource, action := "tasks", "drive"
	if o.Kind == KindItem {
		resource, action = "items", "write"
	}
	if err := apikit.RequirePermission(c, resource, action); err != nil {
		return err
	}
	if o.From.ID != me {
		return refusal(http.StatusForbidden, tasks.MsgOnlyOwner)
	}
	if o.State != StateOpen {
		return refusal(http.StatusConflict, "offer is "+o.State)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		ok, err := decide(ctx, tx, o, StateWithdrawn, ActionOfferWithdraw, audit.ActorFrom(c))
		if err != nil {
			return err
		}
		if !ok {
			var state string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM outpost_offers WHERE id = ?`, o.ID).Scan(&state); err != nil {
				return err
			}
			return refusal(http.StatusConflict, "offer is "+state)
		}
		if err := asks.Cancel(ctx, tx, o.requestID); err != nil {
			return err
		}
		return refused(ctx, tx, o)
	})
	if err != nil {
		return err
	}
	if err := archiveRefused(ctx, o, "offer withdrawn by "+usernameOf(ctx, h.DB.SqlDB, me)); err != nil {
		return err
	}
	if o, err = load(ctx, h.DB.SqlDB, o.ID); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, o)
}

// errChangedHands is an accept of work its maker no longer owns.
var errChangedHands = errors.New("the work changed hands since the offer")

// offerOf is the offer whose request is a.
func offerOf(ctx context.Context, q querier, a asks.Ask) (Offer, bool, error) {
	id, found := strings.CutPrefix(a.Source, SourceOffer+":")
	if !found {
		return Offer{}, false, nil
	}
	o, err := load(ctx, q, id)
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return Offer{}, false, nil
	}
	if err != nil {
		return Offer{}, false, err
	}
	return o, o.requestID == a.ID && o.State == StateOpen, nil
}

// cancelled withdraws, in the transaction that cancels it, the open offer
// whose request an archive of its task or an abandon of its item cancels.
func cancelled(ctx context.Context, tx *sql.Tx, a asks.Ask) error {
	o, open, err := offerOf(ctx, tx, a)
	if err != nil || !open {
		return err
	}
	if _, err = decide(ctx, tx, o, StateWithdrawn, ActionOfferWithdraw, audit.Actor{Kind: audit.ActorMember, ID: o.From.ID}); err != nil {
		return err
	}
	return refused(ctx, tx, o)
}

// answered handles the receiver's answer to an offer's request: no
// declines it; yes hands the work over in one transaction, and when that
// fails, the offer stays open and the receiver is asked again.
func answered(ctx context.Context, db *sql.DB, a asks.Ask, answerer, answer string) error {
	o, open, err := offerOf(ctx, db, a)
	if err != nil || !open {
		return err
	}
	actor := audit.Actor{Kind: audit.ActorMember, ID: answerer}
	if answer != "yes" {
		if err := events.WithTx(ctx, db, func(tx *sql.Tx) error {
			if _, err := decide(ctx, tx, o, StateDeclined, ActionOfferDecline, actor); err != nil {
				return err
			}
			return refused(ctx, tx, o)
		}); err != nil {
			return err
		}
		return archiveRefused(ctx, o, "declined by "+usernameOf(ctx, db, answerer))
	}
	err = events.WithTx(ctx, db, func(tx *sql.Tx) error { return accept(ctx, tx, o, actor) })
	if err == nil {
		// A task created for the receiver starts now.
		tasks.AdmitQueued(ctx)
		return nil
	}
	// An offer closed, or work that changed hands, while the answer was
	// applied is not asked about again.
	if now, lerr := load(ctx, db, o.ID); lerr != nil || now.State != StateOpen || errors.Is(err, errChangedHands) {
		return fmt.Errorf("offer %s not applied: %w", o.ID, err)
	}
	if rerr := events.WithTx(ctx, db, func(tx *sql.Tx) error {
		return ask(ctx, tx, o.ID, o.Kind, o.Ref, o.To.ID, MsgNotApplied)
	}); rerr != nil {
		return fmt.Errorf("offer %s not applied: %w; asking again: %v", o.ID, err, rerr)
	}
	return fmt.Errorf("offer %s not applied: %w", o.ID, err)
}

// accept hands the offer's work to its receiver in tx: the owner changes,
// the previous owner of a task drives it, the work's open requests and
// decisions addressed to the previous owner go to the new one, and each
// open child of the work the previous owner holds, with no open offer, is
// offered to the receiver.
func accept(ctx context.Context, tx *sql.Tx, o Offer, actor audit.Actor) error {
	from, to := o.From.ID, o.To.ID
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT owner_id FROM outpost_`+o.Kind+`s WHERE number = ?`, o.Ref).Scan(&owner); err != nil {
		return err
	}
	if owner != from {
		return errChangedHands
	}
	switch o.Kind {
	case KindTask:
		if err := tasks.HandOver(ctx, tx, o.Ref, to); err != nil {
			return err
		}
		if err := tasks.Grant(ctx, tx, o.Ref, from, "driver", actor); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET to_id = ? WHERE task_number = ? AND to_id = ? AND state = ?`,
			to, o.Ref, from, asks.StateOpen); err != nil {
			return err
		}
		if _, err := tasks.Unoffer(ctx, tx, o.Ref); err != nil {
			return err
		}
	case KindItem:
		_, stamp := now(ctx)
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET owner_id = ?, updated_at = ? WHERE number = ?`, to, stamp, o.Ref); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET to_id = ? WHERE item_ref = ? AND to_id = ? AND state = ?`,
			to, items.Ref(o.Ref), from, asks.StateOpen); err != nil {
			return err
		}
		if err := items.OfferDecided(ctx, tx, o.Ref, true); err != nil {
			return err
		}
	}
	children, err := openChildren(ctx, tx, o.Kind, o.Ref, from)
	if err != nil {
		return err
	}
	for _, w := range children {
		if _, err := create(ctx, tx, w, to, actor); err != nil {
			return err
		}
	}
	ok, err := decide(ctx, tx, o, StateAccepted, ActionOfferAccept, actor)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the offer is no longer open")
	}
	return nil
}

// openChildren are the open children of the work the member owns and
// that hold no open offer: tasks not archived, items neither done nor
// abandoned, oldest first.
func openChildren(ctx context.Context, tx *sql.Tx, kind string, ref int64, owner string) ([]work, error) {
	rows, err := tx.QueryContext(ctx, `SELECT 'task', number, title, owner_id FROM outpost_tasks
		WHERE parent_kind = ? AND parent = ? AND owner_id = ? AND archived_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM outpost_offers o WHERE o.kind = 'task' AND o.ref = number AND o.state = 'open')
		UNION ALL
		SELECT 'item', number, title, owner_id FROM outpost_items
		WHERE parent_kind = ? AND parent = ? AND owner_id = ? AND state NOT IN (?, ?)
		AND NOT EXISTS (SELECT 1 FROM outpost_offers o WHERE o.kind = 'item' AND o.ref = number AND o.state = 'open')`,
		kind, ref, owner, kind, ref, owner, items.StateDone, items.StateAbandoned)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []work
	for rows.Next() {
		var w work
		if err := rows.Scan(&w.kind, &w.ref, &w.title, &w.ownerID); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func init() {
	asks.AddresseeOnly(SourceOffer)
	asks.KeepWhileHeld(SourceOffer)
	asks.RegisterAnswerHandler(SourceOffer, answered)
	asks.OnCancel(SourceOffer, cancelled)
}
