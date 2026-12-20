package decisions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The refusals of the decision routes.
const (
	MsgNotFound    = "decision not found"
	MsgOnlyAPerson = "only a person can answer"
	MsgCancelled   = "decision cancelled"
	MsgLongComment = "comment must be at most 2000 characters"
	// MsgApprovalAddressee refuses a Driver an approval addressed to the
	// task's owner.
	MsgApprovalAddressee = "only the addressee can answer an approval"
	maxCommentRunes      = 2000
)

// The audit action and subject of an answered decision.
const (
	ActionDecisionAnswer = "decision.answer"
	SubjectDecision      = "decision"
)

// Handlers serves the decision routes.
type Handlers struct {
	DB     *apikit.DB
	TeamID string
	Logger *slog.Logger
}

// Register mounts GET /decisions/:id and POST /decisions/:id/answer on the
// API group, behind the team's membership check.
func (h *Handlers) Register(api *echo.Group) {
	member := team.RequireMember(h.DB.SqlDB, h.TeamID)
	api.GET("/decisions/:id", h.show, member)
	api.POST("/decisions/:id/answer", h.answer, member)
}

// view is a decision as the API answers it.
type view struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	TaskNumber *int64   `json:"task_number"`
	ItemRef    *string  `json:"item_ref"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Options    []string `json:"options"`
	To         Person   `json:"to"`
	State      string   `json:"state"`
	CreatedAt  string   `json:"created_at"`
	Option     *string  `json:"option,omitempty"`
	Comment    *string  `json:"comment,omitempty"`
	AnsweredBy *Person  `json:"answered_by,omitempty"`
	AnsweredAt *string  `json:"answered_at,omitempty"`
}

// View is the decision as the API answers it.
func View(d Decision) any {
	v := view{
		ID: d.ID, Kind: d.Kind, Title: d.Title, Body: d.Body, Options: d.Options, To: d.To, State: d.State,
		CreatedAt: d.CreatedAt,
	}
	if d.TaskNumber != 0 {
		v.TaskNumber = &d.TaskNumber
	} else {
		v.ItemRef = &d.ItemRef
	}
	if d.State == asks.StateAnswered {
		v.Option, v.Comment, v.AnsweredBy, v.AnsweredAt = &d.Option, &d.Comment, d.AnsweredBy, &d.AnsweredAt
	}
	return v
}

// show serves GET /decisions/:id to the decision's addressee, its task's
// owner and, for a decision addressed to the owner, the task's Drivers;
// anyone else is answered 404 "decision not found".
func (h *Handlers) show(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "read"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	d, err := Load(ctx, h.DB.SqlDB, c.Param("id"))
	if errors.Is(err, asks.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	if err != nil {
		return err
	}
	if d.To.ID != me {
		var owner string
		if d.TaskNumber != 0 {
			_ = h.DB.SqlDB.QueryRowContext(ctx, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, d.TaskNumber).Scan(&owner)
		}
		drives, err := tasks.AnswersFor(ctx, h.DB.SqlDB, d.TaskNumber, d.To.ID, me)
		if err != nil {
			return err
		}
		if owner != me && !drives {
			return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
		}
	}
	return c.JSON(http.StatusOK, View(d))
}

// answer serves POST /decisions/:id/answer {option, comment} for the
// decision's addressee, or a Driver of its task for a decision addressed
// to the task's owner, except an approval, which only its addressee
// answers: the decision is marked answered once, with the
// audit entry decision.answer, and after the commit the kind's handler
// runs; its error is logged and the answer stands.
func (h *Handlers) answer(c echo.Context) error {
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType == "admin_token" {
		return echo.NewHTTPError(http.StatusForbidden, MsgOnlyAPerson)
	}
	if err := apikit.RequirePermission(c, "decisions", "answer"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	d, err := Load(ctx, h.DB.SqlDB, c.Param("id"))
	if errors.Is(err, asks.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	if err != nil {
		return err
	}
	if d.To.ID != me {
		drives, err := tasks.AnswersFor(ctx, h.DB.SqlDB, d.TaskNumber, d.To.ID, me)
		switch {
		case err != nil:
			return err
		case drives && d.Kind == KindApproval:
			return echo.NewHTTPError(http.StatusForbidden, MsgApprovalAddressee)
		case !drives:
			return echo.NewHTTPError(http.StatusForbidden, "this decision is addressed to "+d.To.Username)
		}
	}
	var body struct {
		Option  string `json:"option"`
		Comment string `json:"comment"`
	}
	if err := readBody(c, &body); err != nil {
		return err
	}
	if !d.isOption(body.Option) {
		return echo.NewHTTPError(http.StatusBadRequest, "option must be one of: "+strings.Join(d.Options, ", "))
	}
	if utf8.RuneCountInString(body.Comment) > maxCommentRunes {
		return echo.NewHTTPError(http.StatusBadRequest, MsgLongComment)
	}
	a := Answer{Option: body.Option, Comment: body.Comment, By: me, At: clock.From(ctx)()}
	if err := h.record(c, d, a); err != nil {
		return err
	}
	if d, err = Load(ctx, h.DB.SqlDB, d.ID); err != nil {
		return err
	}
	if hd := handlerOf(d.Kind); hd != nil {
		if err := hd(context.WithoutCancel(ctx), d, a); err != nil {
			h.logger().Error(fmt.Sprintf("decision %s: handler failed: %v", d.ID, err))
		}
	}
	return c.JSON(http.StatusOK, View(d))
}

// record marks d answered with a, if it is still open, and records the
// audit entry, in one transaction; a decision answered or cancelled
// meanwhile is refused with 409.
func (h *Handlers) record(c echo.Context, d Decision, a Answer) error {
	ctx := c.Request().Context()
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ?, answer = ?, comment = ?, answered_by = ?, answered_at = ?
			WHERE id = ? AND state = ?`, asks.StateAnswered, a.Option, a.Comment, a.By, a.At.UTC().Format(audit.TimeLayout),
			d.ID, asks.StateOpen)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			now, err := Load(ctx, tx, d.ID)
			if err != nil {
				return err
			}
			if now.State == asks.StateCancelled {
				return echo.NewHTTPError(http.StatusConflict, MsgCancelled)
			}
			by := ""
			if now.AnsweredBy != nil {
				by = now.AnsweredBy.Username
			}
			return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("decision already answered: %s by %s", now.Option, by))
		}
		return audit.Record(ctx, tx, audit.Entry{
			At: a.At, Actor: audit.ActorFrom(c), Action: ActionDecisionAnswer, SubjectKind: SubjectDecision, SubjectID: d.ID,
			Details: map[string]any{"kind": d.Kind, "option": a.Option},
		})
	})
}

// readBody decodes the request's JSON object into v.
func readBody(c echo.Context, v any) error {
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "option and comment must be strings")
	}
	return nil
}

func (h *Handlers) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}
