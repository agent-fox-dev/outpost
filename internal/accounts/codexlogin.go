package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// The Codex login's OAuth client and token endpoint, and how near its end
// an access token is refreshed.
const (
	CodexClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	CodexTokenURL    = "https://auth.openai.com/oauth/token"
	codexRefreshLead = 5 * time.Minute
	codexTimeout     = 10 * time.Second
)

// CodexAccessToken is the variable whose placeholder the container's
// auth.json holds in place of the access token.
const CodexAccessToken = "CODEX_ACCESS_TOKEN"

// Tokens are the tokens of a Codex ChatGPT login, as its auth.json holds
// them.
type Tokens struct {
	AccessToken, RefreshToken, IDToken, AccountID string
}

// authJSON is the part of a Codex auth.json Outpost reads.
type authJSON struct {
	Tokens struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

// ParseAuthJSON reads the tokens of a Codex auth.json, failing with
// "codex login: auth.json lacks <field>" when the access token, the refresh
// token or the account id is missing.
func ParseAuthJSON(b []byte) (Tokens, error) {
	var a authJSON
	if err := json.Unmarshal(b, &a); err != nil {
		return Tokens{}, fmt.Errorf("codex login: auth.json is not JSON: %w", err)
	}
	t := Tokens{AccessToken: a.Tokens.AccessToken, RefreshToken: a.Tokens.RefreshToken, IDToken: a.Tokens.IDToken, AccountID: a.Tokens.AccountID}
	for _, f := range []struct{ name, value string }{
		{"tokens.access_token", t.AccessToken}, {"tokens.refresh_token", t.RefreshToken}, {"tokens.account_id", t.AccountID},
	} {
		if f.value == "" {
			return Tokens{}, errors.New("codex login: auth.json lacks " + f.name)
		}
	}
	return t, nil
}

// ContainerAuthJSON is the auth.json a session's container gets for the
// login: the access token's placeholder, no refresh token, and an unsigned
// id token holding only the real one's email and
// https://api.openai.com/auth claims, which Codex reads the plan from.
func ContainerAuthJSON(t Tokens, now time.Time) []byte {
	claims := map[string]any{"iss": "https://auth.openai.com", "aud": "codex", "exp": now.Add(time.Hour).Unix()}
	if real, ok := jwtClaims(t.IDToken); ok {
		for _, k := range []string{"email", "https://api.openai.com/auth"} {
			if v, ok := real[k]; ok {
				claims[k] = v
			}
		}
	}
	b, _ := json.Marshal(map[string]any{
		"auth_mode":      "chatgptAuthTokens",
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token":      jwtPart(map[string]any{"alg": "none", "typ": "JWT"}) + "." + jwtPart(claims) + ".placeholder",
			"access_token":  intercept.Placeholder(CodexAccessToken),
			"refresh_token": "",
			"account_id":    t.AccountID,
		},
		"last_refresh": now.UTC().Format(time.RFC3339),
	})
	return b
}

func jwtPart(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

// jwtClaims reads the claims of a JWT, unverified.
func jwtClaims(token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if json.Unmarshal(b, &claims) != nil {
		return nil, false
	}
	return claims, true
}

// expiresBefore reports whether the access token's exp is before at, or
// cannot be read.
func expiresBefore(token string, at time.Time) bool {
	claims, ok := jwtClaims(token)
	if !ok {
		return true
	}
	exp, ok := claims["exp"].(float64)
	return !ok || time.Unix(int64(exp), 0).Before(at)
}

// RefreshError is a refresh of a Codex login that failed: the token
// endpoint answered other than 200, or not in time. Nothing was stored.
type RefreshError struct{ Reason string }

func (e *RefreshError) Error() string { return e.Reason }

// CodexLogins keeps the Codex ChatGPT logins of the agent accounts fresh,
// refreshing each on the server, one refresh at a time per account.
type CodexLogins struct {
	DB    *sql.DB
	Vault *vault.Vault
	// TokenURL is the token endpoint; empty means CodexTokenURL.
	TokenURL string
	// Client reaches the token endpoint; nil means http.DefaultClient.
	Client *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Timeout bounds a refresh; zero means 10 s.
	Timeout time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// lock locks the account's refreshes and answers the unlock.
func (c *CodexLogins) lock(accountID string) func() {
	c.mu.Lock()
	if c.locks == nil {
		c.locks = map[string]*sync.Mutex{}
	}
	l, ok := c.locks[accountID]
	if !ok {
		l = &sync.Mutex{}
		c.locks[accountID] = l
	}
	c.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (c *CodexLogins) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Current answers the tokens of the account's login, refreshed first when
// its access token expires in less than 5 minutes or its exp cannot be
// read. A refresh that fails answers the stored tokens with a
// *RefreshError; a login that cannot be read answers ParseAuthJSON's error.
func (c *CodexLogins) Current(ctx context.Context, accountID string) (Tokens, error) {
	unlock := c.lock(accountID)
	defer unlock()
	var sealed []byte
	if err := c.DB.QueryRowContext(ctx, `SELECT sealed FROM outpost_agent_accounts WHERE id = ?`, accountID).Scan(&sealed); err != nil {
		return Tokens{}, fmt.Errorf("reading the codex login of account %s: %w", accountID, err)
	}
	raw, err := c.Vault.Open(sealed)
	if err != nil {
		return Tokens{}, fmt.Errorf("opening the codex login of account %s: %w", accountID, err)
	}
	tokens, err := ParseAuthJSON(raw)
	if err != nil {
		return Tokens{}, err
	}
	now := c.now()
	if !expiresBefore(tokens.AccessToken, now.Add(codexRefreshLead)) {
		return tokens, nil
	}
	fresh, err := c.refresh(ctx, tokens)
	if err != nil {
		return tokens, err
	}
	stored, err := withTokens(raw, fresh, now)
	if err != nil {
		return tokens, &RefreshError{Reason: err.Error()}
	}
	if sealed, err = c.Vault.Seal(stored); err != nil {
		return tokens, err
	}
	if _, err := c.DB.ExecContext(ctx, `UPDATE outpost_agent_accounts SET sealed = ? WHERE id = ?`, sealed, accountID); err != nil {
		return tokens, fmt.Errorf("storing the codex login of account %s: %w", accountID, err)
	}
	return fresh, nil
}

// refresh posts the refresh token to the token endpoint and answers the
// new tokens, the account id kept and the refresh token kept when the
// answer rotates none.
func (c *CodexLogins) refresh(ctx context.Context, t Tokens) (Tokens, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = codexTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tokenURL := c.TokenURL
	if tokenURL == "" {
		tokenURL = CodexTokenURL
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {CodexClientID}, "refresh_token": {t.RefreshToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return t, &RefreshError{Reason: err.Error()}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return t, &RefreshError{Reason: fmt.Sprintf("the token endpoint did not answer in %s", timeout)}
		}
		// A transport's error may quote the request; the reason names only
		// the endpoint.
		return t, &RefreshError{Reason: "the token endpoint could not be reached"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return t, &RefreshError{Reason: "the token endpoint answered " + resp.Status}
	}
	var answer struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil || answer.AccessToken == "" {
		return t, &RefreshError{Reason: "the token endpoint answered no access token"}
	}
	fresh := Tokens{AccessToken: answer.AccessToken, RefreshToken: t.RefreshToken, IDToken: t.IDToken, AccountID: t.AccountID}
	if answer.RefreshToken != "" {
		fresh.RefreshToken = answer.RefreshToken
	}
	if answer.IDToken != "" {
		fresh.IDToken = answer.IDToken
	}
	return fresh, nil
}

// withTokens is the stored auth.json with the tokens and last_refresh
// replaced, every other field kept.
func withTokens(raw []byte, t Tokens, now time.Time) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	tokens, _ := doc["tokens"].(map[string]any)
	if tokens == nil {
		tokens = map[string]any{}
	}
	tokens["access_token"], tokens["refresh_token"], tokens["id_token"] = t.AccessToken, t.RefreshToken, t.IDToken
	doc["tokens"] = tokens
	doc["last_refresh"] = now.UTC().Format(time.RFC3339)
	return json.Marshal(doc)
}
