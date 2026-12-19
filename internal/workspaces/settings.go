package workspaces

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/team"
)

// msgUnknownRole is the refusal of a settings change naming a role that is
// not planner, implementer or reviewer.
func msgUnknownRole(role string) string { return "unknown role " + role }

// IDOf is the id of the workspace ref names, by id, else by name, read
// with q (a *sql.DB or a *sql.Tx); ErrNotFound when it names none.
func IDOf(ctx context.Context, q rowQuerier, ref string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx,
		`SELECT id FROM outpost_workspaces WHERE id = ?1 OR name = ?1 ORDER BY id = ?1 DESC LIMIT 1`, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// settings is a settings change, once checked: a nil field is left as it
// is.
type settings struct {
	// models maps a role to its new model, or to nil to remove it.
	models         map[string]*Model
	healthCommand  *string
	healthTimeoutS *int
	image          *string
	paused         *bool
}

// present reports whether the body gives the field key a value other than
// null.
func present(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return ok && string(raw) != "null"
}

// readSettings reads the body of a settings change and checks each field
// it gives, in the order models, health_command, health_timeout_s, image
// and paused, answering 400 on the first that fails. A field absent or
// null is left as it is; the rules and messages are those of a
// registration, and a model's role must be planner, implementer or
// reviewer.
func readSettings(c echo.Context) (*settings, error) {
	fields, err := team.ReadObject(c)
	if err != nil {
		return nil, err
	}
	s := &settings{}
	if present(fields, "models") {
		if s.models, err = readModelChanges(fields["models"]); err != nil {
			return nil, err
		}
	}
	if present(fields, "health_command") {
		v, _, ok := text(fields, "health_command")
		if !ok || strings.TrimSpace(v) == "" {
			return nil, bad(MsgHealthRequired)
		}
		s.healthCommand = &v
	}
	if present(fields, "health_timeout_s") {
		var v int
		if json.Unmarshal(fields["health_timeout_s"], &v) != nil || v < 1 || v > maxHealthTimeoutS {
			return nil, bad(MsgBadHealthTimeout)
		}
		s.healthTimeoutS = &v
	}
	if present(fields, "image") {
		v, _, ok := text(fields, "image")
		if !ok || strings.TrimSpace(v) == "" {
			return nil, bad(MsgImageRequired)
		}
		s.image = &v
	}
	if present(fields, "paused") {
		v, ok := flag(fields, "paused")
		if !ok {
			return nil, bad(msgBadFlag("paused"))
		}
		s.paused = &v
	}
	return s, nil
}

// readModelChanges reads the models of a settings change: each role to
// its model, as a registration reads it, or to null to remove it. An
// unknown role is refused first, then the roles are checked in the order
// planner, implementer, reviewer.
func readModelChanges(raw json.RawMessage) (map[string]*Model, error) {
	var byRole map[string]json.RawMessage
	if json.Unmarshal(raw, &byRole) != nil || byRole == nil {
		return nil, bad(MsgBadModels)
	}
	var unknown []string
	for role := range byRole {
		if !slices.Contains(roles, role) {
			unknown = append(unknown, role)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, bad(msgUnknownRole(unknown[0]))
	}
	out := map[string]*Model{}
	for _, role := range roles {
		m, ok := byRole[role]
		if !ok {
			continue
		}
		if string(m) == "null" {
			out[role] = nil
			continue
		}
		one, err := json.Marshal(map[string]json.RawMessage{role: m})
		if err != nil {
			return nil, err
		}
		read, err := readModels(one)
		if err != nil {
			return nil, err
		}
		model := read[role]
		out[role] = &model
	}
	return out, nil
}

// change serves PATCH /workspaces/:ref: it changes the fields the body
// gives and answers the workspace. Models are merged role by role, a role
// set to null removed. A field that breaks its rule answers 400 and
// changes nothing. Neither a hub nor the engine is called.
func (h *Handlers) change(c echo.Context) error {
	ctx := c.Request().Context()
	s, err := readSettings(c)
	if err != nil {
		return err
	}
	var id string
	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
		}
		w, err := find(ctx, tx, c.Param("ref"))
		if err != nil {
			return err
		}
		id = w.ID
		for role, m := range s.models {
			if m == nil {
				delete(w.Models, role)
			} else {
				w.Models[role] = *m
			}
		}
		if s.healthCommand != nil {
			w.HealthCommand = *s.healthCommand
		}
		if s.healthTimeoutS != nil {
			w.HealthTimeoutS = *s.healthTimeoutS
		}
		if s.image != nil {
			w.Image = *s.image
		}
		if s.paused != nil {
			w.Paused = *s.paused
		}
		models, err := json.Marshal(w.Models)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE outpost_workspaces SET models = ?, health_command = ?, health_timeout_s = ?, image = ?, paused = ?
			  WHERE id = ?`,
			string(models), w.HealthCommand, w.HealthTimeoutS, w.Image, w.Paused, w.ID)
		return err
	})
	if err != nil {
		return err
	}
	w, err := find(ctx, h.DB.SqlDB, id)
	if err != nil {
		return err
	}
	v, err := h.view(ctx, h.DB.SqlDB, w)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, v)
}
