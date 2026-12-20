package accounts_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/intercept/intercepttest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// claims decodes the part of a JWT, failing the test when it is not JSON.
func claims(t *testing.T, part string) map[string]any {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatalf("the JWT part %q: %v", part, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("the JWT part %q: %v", b, err)
	}
	return m
}

func TestContainerAuthJSON(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	real := accounts.Tokens{
		AccessToken: "real-access-token", RefreshToken: "real-refresh-token", AccountID: "account-1",
		IDToken: servertest.CodexJWT(map[string]any{"email": servertest.CodexEmail, "https://api.openai.com/auth": servertest.CodexAuthClaim,
			"iss": "https://auth.openai.com", "aud": "app", "sub": "real-id-subject"}),
	}
	b := accounts.ContainerAuthJSON(real, now)
	for _, secret := range []string{real.AccessToken, real.RefreshToken, real.IDToken, "real-id-subject"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("the container's auth.json holds %q", secret)
		}
	}
	var auth struct {
		AuthMode string `json:"auth_mode"`
		Tokens   struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
		LastRefresh string `json:"last_refresh"`
	}
	if err := json.Unmarshal(b, &auth); err != nil {
		t.Fatalf("the container's auth.json %s: %v", b, err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(b, &fields)
	if string(fields["OPENAI_API_KEY"]) != "null" {
		t.Fatalf("OPENAI_API_KEY is %s, want null", fields["OPENAI_API_KEY"])
	}
	if auth.AuthMode != "chatgptAuthTokens" || auth.Tokens.AccessToken != "outpost:credential:CODEX_ACCESS_TOKEN" ||
		auth.Tokens.RefreshToken != "" || auth.Tokens.AccountID != "account-1" || auth.LastRefresh != now.Format(time.RFC3339) {
		t.Fatalf("the container's auth.json is %s", b)
	}
	parts := strings.Split(auth.Tokens.IDToken, ".")
	if len(parts) != 3 || parts[2] != "placeholder" {
		t.Fatalf("the id token %q, want three parts, the last placeholder", auth.Tokens.IDToken)
	}
	if h := claims(t, parts[0]); h["alg"] != "none" {
		t.Fatalf("the id token's header %v, want alg none", h)
	}
	p := claims(t, parts[1])
	want, _ := json.Marshal(servertest.CodexAuthClaim)
	got, _ := json.Marshal(p["https://api.openai.com/auth"])
	if p["iss"] != "https://auth.openai.com" || p["aud"] != "codex" || p["exp"] != float64(now.Add(time.Hour).Unix()) ||
		p["email"] != servertest.CodexEmail || string(got) != string(want) {
		t.Fatalf("the id token's claims %v", p)
	}
}

// loginServer is a server holding a member's Codex login, and a client
// whose every connection reaches u, which serves the token endpoint.
type loginServer struct {
	s       *servertest.Server
	u       *intercepttest.Upstream
	client  *http.Client
	account string
	auth    accounts.Tokens
}

// newLoginServer connects a Codex login with the auth.json given and makes
// u's auth.openai.com answer new tokens after the delay.
func newLoginServer(t *testing.T, auth string, now time.Time, delay time.Duration) *loginServer {
	t.Helper()
	s := servertest.New(t)
	_, key := s.MakeMember(t, "mia")
	l := &loginServer{s: s, u: intercepttest.NewUpstream(t, "auth.openai.com")}
	l.account = s.ConnectAccountCredential(t, key, "codex", "subscription", "login", auth).ID
	l.auth, _ = accounts.ParseAuthJSON([]byte(auth))
	l.u.Handle("auth.openai.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  servertest.CodexJWT(map[string]any{"exp": now.Add(time.Hour).Unix(), "jti": "new-access"}),
			"refresh_token": "rotated-refresh",
			"id_token":      servertest.CodexJWT(map[string]any{"email": servertest.CodexEmail, "jti": "new-id"}),
		})
	}))
	l.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, l.u.Addr())
		},
		TLSClientConfig: &tls.Config{RootCAs: l.u.Roots()},
	}}
	return l
}

// logins is a CodexLogins of the server whose clock stands at now.
func (l *loginServer) logins(now time.Time) *accounts.CodexLogins {
	return &accounts.CodexLogins{DB: l.s.DB().SqlDB, Vault: l.s.Vault(), Client: l.client, Now: func() time.Time { return now }}
}

// stored reads the account's stored login.
func (l *loginServer) stored(t *testing.T) (accounts.Tokens, map[string]any) {
	t.Helper()
	var sealed []byte
	if err := l.s.DB().SqlDB.QueryRow(`SELECT sealed FROM outpost_agent_accounts WHERE id = ?`, l.account).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	b, err := l.s.Vault().Open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := accounts.ParseAuthJSON(b)
	if err != nil {
		t.Fatalf("the stored login %s: %v", b, err)
	}
	var fields map[string]any
	_ = json.Unmarshal(b, &fields)
	return tokens, fields
}

// posts are the token endpoint's requests, their forms parsed.
func (l *loginServer) posts(t *testing.T) []url.Values {
	t.Helper()
	var out []url.Values
	for _, r := range l.u.Requests("auth.openai.com") {
		form, err := url.ParseQuery(string(r.Body))
		if err != nil || r.Path != "/oauth/token" {
			t.Fatalf("a request to the token endpoint: %s %q", r.Path, r.Body)
		}
		out = append(out, form)
	}
	return out
}

// withAccessToken is the auth.json with its access token replaced.
func withAccessToken(t *testing.T, auth, token string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(auth), &m); err != nil {
		t.Fatal(err)
	}
	m["tokens"].(map[string]any)["access_token"] = token
	b, _ := json.Marshal(m)
	return string(b)
}

func TestCodexLogins_RefreshesNearTheEnd(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		left    time.Duration
		notJWT  bool
		refresh bool
	}{
		{"1 minute left", time.Minute, false, true},
		{"4:59 left", 4*time.Minute + 59*time.Second, false, true},
		{"5 minutes left", 5 * time.Minute, false, false},
		{"6 minutes left", 6 * time.Minute, false, false},
		{"not a JWT", time.Hour, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth := servertest.CodexAuthJSON(t, now.Add(tc.left))
			if tc.notJWT {
				auth = withAccessToken(t, auth, "not-a-jwt")
			}
			l := newLoginServer(t, auth, now, 0)
			got, err := l.logins(now).Current(context.Background(), l.account)
			if err != nil {
				t.Fatalf("Current: %v", err)
			}
			posts := l.posts(t)
			if !tc.refresh {
				if len(posts) != 0 || got != l.auth {
					t.Fatalf("%d refreshes, tokens %+v; want none and the stored ones", len(posts), got)
				}
				return
			}
			if len(posts) != 1 {
				t.Fatalf("%d posts to the token endpoint, want one", len(posts))
			}
			if f := posts[0]; f.Get("grant_type") != "refresh_token" || f.Get("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" ||
				f.Get("refresh_token") != l.auth.RefreshToken || len(f) != 3 {
				t.Fatalf("the refresh posted %v", f)
			}
			stored, fields := l.stored(t)
			if stored.AccessToken != got.AccessToken || !strings.Contains(stored.AccessToken, ".") || stored.RefreshToken != "rotated-refresh" ||
				!strings.Contains(stored.IDToken, ".") || stored.IDToken == l.auth.IDToken || stored.AccountID != l.auth.AccountID {
				t.Fatalf("the stored login %+v, the answer %+v", stored, got)
			}
			if _, ok := fields["OPENAI_API_KEY"]; !ok || fields["last_refresh"] != now.Format(time.RFC3339) {
				t.Fatalf("the stored login's other fields %v", fields)
			}
		})
	}
}

func TestCodexLogins_RefreshesOnce(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	l := newLoginServer(t, servertest.CodexAuthJSON(t, now.Add(time.Minute)), now, 200*time.Millisecond)
	logins := l.logins(now)
	var wg sync.WaitGroup
	got := make([]accounts.Tokens, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = logins.Current(context.Background(), l.account)
		}()
	}
	wg.Wait()
	stored, _ := l.stored(t)
	if errs[0] != nil || errs[1] != nil || got[0].AccessToken != stored.AccessToken || got[1].AccessToken != stored.AccessToken ||
		stored.AccessToken == l.auth.AccessToken {
		t.Fatalf("the callers got %+v, %v; the stored token is %q", got, errs, stored.AccessToken)
	}
	if n := len(l.posts(t)); n != 1 {
		t.Fatalf("%d posts to the token endpoint, want one", n)
	}
}

// deadlineTransport records its request's deadline and fails it.
type deadlineTransport struct {
	mu       sync.Mutex
	deadline time.Time
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline, _ = r.Context().Deadline()
	return nil, errors.New("no network here")
}

func TestCodexLogins_TenSecondsByDefault(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	l := newLoginServer(t, servertest.CodexAuthJSON(t, now.Add(time.Minute)), now, 0)
	tr := &deadlineTransport{}
	logins := &accounts.CodexLogins{DB: l.s.DB().SqlDB, Vault: l.s.Vault(), Client: &http.Client{Transport: tr}, Now: func() time.Time { return now }}
	called := time.Now()
	got, err := logins.Current(context.Background(), l.account)
	var refresh *accounts.RefreshError
	if !errors.As(err, &refresh) || got != l.auth {
		t.Fatalf("Current: %+v, %v; want the stored tokens and a RefreshError", got, err)
	}
	if d := tr.deadline.Sub(called); d < 9*time.Second || d > 11*time.Second {
		t.Fatalf("the refresh's deadline is %v after the call, want 10 s", d)
	}
	if stored, _ := l.stored(t); stored != l.auth {
		t.Fatalf("a failed refresh stored %+v", stored)
	}
}
