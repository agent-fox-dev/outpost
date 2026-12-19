package accounts

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
)

// PreviewAccount is the account a session would run on, without its
// credential. Source is "own" for the member's account, "team" for a team
// key.
type PreviewAccount struct {
	Source string `json:"source"`
	ID     string `json:"id"`
	Agent  string `json:"agent"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
}

// Preview is the body of GET /me/session-preview: what a member's session
// for an agent would run on and receive. Secrets holds names, never values.
type Preview struct {
	Account PreviewAccount `json:"account"`
	Secrets []string       `json:"secrets"`
}

// preview serves GET /me/session-preview?agent=. It records nothing and
// starts nothing.
func (h *Handlers) preview(c echo.Context) error {
	agent := c.QueryParam("agent")
	if !ValidAgent(agent) {
		return echo.NewHTTPError(http.StatusBadRequest, MsgBadAgent)
	}
	me, err := callerID(c)
	if err != nil {
		return err
	}
	a, err := Resolve(c.Request().Context(), h.DB.SqlDB, me, agent)
	if errors.Is(err, ErrNoAccount) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		return err
	}
	source := "own"
	if a.Team {
		source = "team"
	}
	return c.JSON(http.StatusOK, Preview{
		Account: PreviewAccount{Source: source, ID: a.ID, Agent: a.Agent, Kind: a.Kind, Name: a.Name},
		Secrets: []string{},
	})
}
