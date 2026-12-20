package notify

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// The refusals of PATCH /me/notifications.
const (
	MsgURLRequired = "webhook url is required"
	MsgURLScheme   = "webhook url must be http or https"
)

// settings are a member's notification settings.
type settings struct {
	Browser      map[string]bool
	WebhookURL   string
	WebhookTypes []string
	secret       []byte // sealed
}

// browser reports whether the member's browser shows the type: a type
// not set is shown.
func (s settings) browser(typ string) bool {
	on, set := s.Browser[typ]
	return on || !set
}

// load reads the member's settings; the defaults for a member with none.
func load(ctx context.Context, q Querier, user string) (settings, error) {
	var browser, types string
	var webhook sql.NullString
	st := settings{Browser: map[string]bool{}}
	err := q.QueryRowContext(ctx, `SELECT browser, webhook_url, webhook_types, webhook_secret FROM outpost_notify_settings
		WHERE user_id = ?`, user).Scan(&browser, &webhook, &types, &st.secret)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return settings{}, err
	}
	if err := json.Unmarshal([]byte(browser), &st.Browser); err != nil {
		return settings{}, err
	}
	if err := json.Unmarshal([]byte(types), &st.WebhookTypes); err != nil {
		return settings{}, err
	}
	st.WebhookURL = webhook.String
	return st, nil
}

// view is the settings as the API answers them; secret only once.
func (s settings) view(secret string) map[string]any {
	browser := map[string]bool{}
	for _, t := range Types {
		browser[t] = s.browser(t)
	}
	out := map[string]any{"browser": browser, "webhook": nil}
	if s.WebhookURL != "" {
		w := map[string]any{"url": s.WebhookURL, "types": s.WebhookTypes}
		if secret != "" {
			w["secret"] = secret
		}
		out["webhook"] = w
	}
	return out
}

// Handlers serves the member's notification settings.
type Handlers struct {
	DB    *apikit.DB
	Vault *vault.Vault
}

// Register mounts GET and PATCH /notifications on the /me group, whose
// routes need a member, a person and the scope me:manage.
func (h *Handlers) Register(me *echo.Group) {
	me.GET("/notifications", h.show)
	me.PATCH("/notifications", h.update)
}

func (h *Handlers) show(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	st, err := load(c.Request().Context(), h.DB.SqlDB, me)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, st.view(""))
}

// patch is the body of PATCH /me/notifications.
type patch struct {
	Browser map[string]bool `json:"browser"`
	// Webhook is absent, null (remove it), or the webhook's changes.
	Webhook json.RawMessage `json:"webhook"`
}

type webhookPatch struct {
	URL   *string   `json:"url"`
	Types *[]string `json:"types"`
}

// update serves PATCH /me/notifications {browser, webhook}: the browser's
// types are checked, then the webhook's, then its url, required unless one
// is stored, http or https. A webhook set without types takes every type;
// a stored one keeps its types. A new url gets a new secret of 32 random
// bytes as 64 hex characters, sealed, and answered this once.
func (h *Handlers) update(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	var p patch
	if err := c.Bind(&p); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "the body must be a JSON object")
	}
	ctx := c.Request().Context()
	var st settings
	var secret string
	// Read and written in one transaction, so two changes at once both
	// stand.
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if st, err = load(ctx, tx, me); err != nil {
			return err
		}
		for typ, on := range p.Browser {
			if err := known(typ); err != nil {
				return err
			}
			st.Browser[typ] = on
		}
		if secret, err = h.applyWebhook(&st, p.Webhook); err != nil {
			return err
		}
		browser, _ := json.Marshal(st.Browser)
		types, _ := json.Marshal(st.WebhookTypes)
		var webhookURL any
		if st.WebhookURL != "" {
			webhookURL = st.WebhookURL
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO outpost_notify_settings (user_id, browser, webhook_url, webhook_types, webhook_secret)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT (user_id) DO UPDATE SET browser = excluded.browser, webhook_url = excluded.webhook_url,
			webhook_types = excluded.webhook_types, webhook_secret = excluded.webhook_secret`,
			me, string(browser), webhookURL, string(types), st.secret)
		return err
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, st.view(secret))
}

// applyWebhook applies the webhook's part of a PATCH to st, and answers
// the new secret when the url is new.
func (h *Handlers) applyWebhook(st *settings, raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	if string(raw) == "null" {
		st.WebhookURL, st.WebhookTypes, st.secret = "", []string{}, nil
		return "", nil
	}
	var w webhookPatch
	if err := json.Unmarshal(raw, &w); err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, "webhook must be an object or null")
	}
	if w.Types != nil {
		for _, typ := range *w.Types {
			if err := known(typ); err != nil {
				return "", err
			}
		}
	}
	if w.URL == nil && st.WebhookURL == "" {
		return "", echo.NewHTTPError(http.StatusBadRequest, MsgURLRequired)
	}
	if w.URL != nil {
		u, err := url.Parse(*w.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", echo.NewHTTPError(http.StatusBadRequest, MsgURLScheme)
		}
	}
	switch {
	case w.Types != nil:
		st.WebhookTypes = slices.Clone(*w.Types)
	case st.WebhookURL == "":
		st.WebhookTypes = slices.Clone(Types)
	}
	if w.URL == nil || *w.URL == st.WebhookURL {
		return "", nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(b)
	sealed, err := h.Vault.Seal([]byte(secret))
	if err != nil {
		return "", err
	}
	st.WebhookURL, st.secret = *w.URL, sealed
	return secret, nil
}

// known refuses a type that is not a notification's.
func known(typ string) error {
	if !slices.Contains(Types, typ) {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("unknown notification type %s", typ))
	}
	return nil
}
