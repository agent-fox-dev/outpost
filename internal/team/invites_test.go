package team_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

const timeLayout = "2006-01-02T15:04:05Z"

var hexToken = regexp.MustCompile(`^[0-9a-f]{64}$`)

type member struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

func teamMembers(t *testing.T, s *servertest.Server) []member {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/team", s.AdminToken, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/team: status %d: %s", r.Status, r.Body)
	}
	var team struct {
		Members []member `json:"members"`
	}
	r.JSON(t, &team)
	return team.Members
}

func roleOf(t *testing.T, s *servertest.Server, userID string) string {
	t.Helper()
	for _, m := range teamMembers(t, s) {
		if m.ID == userID {
			return m.Role
		}
	}
	return ""
}

// listedInvites returns the pending invites as GET /api/v1/team/invites
// lists them, keyed by id, each with every field the answer carries.
func listedInvites(t *testing.T, s *servertest.Server) map[string]map[string]any {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/team/invites", s.AdminToken, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/team/invites: status %d: %s", r.Status, r.Body)
	}
	var list []map[string]any
	r.JSON(t, &list)
	byID := map[string]map[string]any{}
	for _, inv := range list {
		id, _ := inv["id"].(string)
		byID[id] = inv
	}
	return byID
}

func countInvites(t *testing.T, s *servertest.Server) int {
	t.Helper()
	var n int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_invites`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setInviteColumn(t *testing.T, s *servertest.Server, id, column, value string) {
	t.Helper()
	if _, err := s.DB().SqlDB.Exec(`UPDATE outpost_invites SET `+column+` = ? WHERE id = ?`, value, id); err != nil {
		t.Fatal(err)
	}
}

type inviteState struct {
	ExpiresAt string
	RevokedAt *string
	UsedAt    *string
}

func inviteRow(t *testing.T, s *servertest.Server, id string) inviteState {
	t.Helper()
	var st inviteState
	if err := s.DB().SqlDB.QueryRow(
		`SELECT expires_at, revoked_at, used_at FROM outpost_invites WHERE id = ?`, id,
	).Scan(&st.ExpiresAt, &st.RevokedAt, &st.UsedAt); err != nil {
		t.Fatal(err)
	}
	return st
}

func randomToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func pastTime() string { return time.Now().UTC().Add(-time.Second).Format(timeLayout) }

func TestCreateInvite_StoresAndReturnsTokenOnce(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	cases := []struct {
		body     map[string]any
		wantRole string
		wantDays int
	}{
		{map[string]any{}, "member", 7},
		{map[string]any{"role": "admin"}, "admin", 7},
		{map[string]any{"expires_days": 1}, "member", 1},
		{map[string]any{"expires_days": 30}, "member", 30},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.body), func(t *testing.T) {
			r := s.Do(t, http.MethodPost, "/api/v1/team/invites", adminKey, tc.body)
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d, want 201: %s", r.Status, r.Body)
			}
			var inv servertest.Invite
			r.JSON(t, &inv)
			if inv.Role != tc.wantRole {
				t.Fatalf("role %q, want %q", inv.Role, tc.wantRole)
			}
			expires, err := time.Parse(timeLayout, inv.ExpiresAt)
			if err != nil {
				t.Fatalf("expires_at %q: %v", inv.ExpiresAt, err)
			}
			want := time.Now().UTC().Add(time.Duration(tc.wantDays) * 24 * time.Hour)
			if d := expires.Sub(want); d < -time.Minute || d > time.Minute {
				t.Fatalf("expires_at %s, want about %s", inv.ExpiresAt, want.Format(timeLayout))
			}
			if !hexToken.MatchString(inv.Token) {
				t.Fatalf("token %q is not 64 lowercase hex characters", inv.Token)
			}
			if inv.URL != servertest.ExternalURL+"/join/"+inv.Token {
				t.Fatalf("url %q, want %s/join/<token>", inv.URL, servertest.ExternalURL)
			}
			listed, ok := listedInvites(t, s)[inv.ID]
			if !ok {
				t.Fatalf("invite %s is not listed", inv.ID)
			}
			if _, has := listed["token"]; has {
				t.Fatalf("the list shows the token: %v", listed)
			}
			if _, has := listed["url"]; has {
				t.Fatalf("the list shows the url: %v", listed)
			}
			sum := sha256.Sum256([]byte(inv.Token))
			var id, role, tokenHash, expiresAt, createdBy, revokedAt, usedAt, usedBy string
			if err := s.DB().SqlDB.QueryRow(
				`SELECT id, role, token_hash, expires_at, COALESCE(created_by, ''), COALESCE(revoked_at, ''), COALESCE(used_at, ''), COALESCE(used_by, '')
				   FROM outpost_invites WHERE id = ?`, inv.ID,
			).Scan(&id, &role, &tokenHash, &expiresAt, &createdBy, &revokedAt, &usedAt, &usedBy); err != nil {
				t.Fatal(err)
			}
			if tokenHash != hex.EncodeToString(sum[:]) {
				t.Fatalf("token_hash %q is not the SHA-256 of the token", tokenHash)
			}
			for _, col := range []string{id, role, tokenHash, expiresAt, createdBy, revokedAt, usedAt, usedBy} {
				if strings.Contains(col, inv.Token) {
					t.Fatal("a column of the stored invite holds the token")
				}
			}
		})
	}
}

func TestCreateInvite_RejectsBadFields(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	cases := []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"role": "owner"}, "role"},
		{map[string]any{"role": ""}, "role"},
		{map[string]any{"expires_days": 0}, "expires_days"},
		{map[string]any{"expires_days": 31}, "expires_days"},
		{map[string]any{"expires_days": -1}, "expires_days"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.body), func(t *testing.T) {
			r := s.Do(t, http.MethodPost, "/api/v1/team/invites", adminKey, tc.body)
			if r.Status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", r.Status, r.Body)
			}
			if !strings.Contains(r.ErrorMessage(), tc.field) {
				t.Fatalf("message %q does not name %s", r.ErrorMessage(), tc.field)
			}
			if n := countInvites(t, s); n != 0 {
				t.Fatalf("%d invites stored, want none", n)
			}
		})
	}
}

func TestAcceptInvite_JoinsWithRole(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	for _, role := range []string{"member", "admin"} {
		t.Run(role, func(t *testing.T) {
			inv := s.CreateInvite(t, adminKey, role)
			userID, key := s.SignIn(t, "joiner-"+role, "joiner-"+role+"@example.com")
			r := s.Accept(t, key, inv.Token)
			if r.Status != http.StatusOK {
				t.Fatalf("status %d, want 200: %s", r.Status, r.Body)
			}
			var a struct {
				Team struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"team"`
				Role string `json:"role"`
			}
			r.JSON(t, &a)
			if a.Role != role || a.Team.ID != s.TeamID() || a.Team.Name != servertest.TeamName {
				t.Fatalf("answer %s, want role %s in team {%s %s}", r.Body, role, s.TeamID(), servertest.TeamName)
			}
			if got := roleOf(t, s, userID); got != role {
				t.Fatalf("the team lists the user with role %q, want %q", got, role)
			}
			if _, listed := listedInvites(t, s)[inv.ID]; listed {
				t.Fatal("the accepted invite is still listed")
			}
		})
	}
}

func TestAcceptInvite_RefusesUnusableInvites(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	var n atomic.Int64
	nonMember := func(t *testing.T) (string, string) {
		login := fmt.Sprintf("outsider-%d", n.Add(1))
		return s.SignIn(t, login, login+"@example.com")
	}
	cases := []struct {
		name       string
		token      func(t *testing.T) string
		wantStatus int
		wantMsg    string
	}{
		{"expired", func(t *testing.T) string {
			inv := s.CreateInvite(t, adminKey, "admin")
			setInviteColumn(t, s, inv.ID, "expires_at", pastTime())
			return inv.Token
		}, http.StatusGone, "invite expired"},
		{"revoked", func(t *testing.T) string {
			inv := s.CreateInvite(t, adminKey, "admin")
			setInviteColumn(t, s, inv.ID, "revoked_at", time.Now().UTC().Format(timeLayout))
			return inv.Token
		}, http.StatusGone, "invite revoked"},
		{"already used", func(t *testing.T) string {
			inv := s.CreateInvite(t, adminKey, "admin")
			_, other := nonMember(t)
			if r := s.Accept(t, other, inv.Token); r.Status != http.StatusOK {
				t.Fatalf("the first acceptance: status %d: %s", r.Status, r.Body)
			}
			return inv.Token
		}, http.StatusGone, "invite already used"},
		{"unknown token", randomToken, http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token := tc.token(t)
			_, key := nonMember(t)
			before := teamMembers(t, s)
			r := s.Accept(t, key, token)
			if r.Status != tc.wantStatus || (tc.wantMsg != "" && r.ErrorMessage() != tc.wantMsg) {
				t.Fatalf("got %d %q, want %d %q", r.Status, r.ErrorMessage(), tc.wantStatus, tc.wantMsg)
			}
			if after := teamMembers(t, s); !reflect.DeepEqual(after, before) {
				t.Fatalf("members changed from %v to %v", before, after)
			}
			var user struct {
				Role string `json:"role"`
			}
			s.Do(t, http.MethodGet, "/api/v1/user", key, nil).JSON(t, &user)
			if user.Role != "user" {
				t.Fatalf("the caller's apikit role is %q, want user", user.Role)
			}
		})
	}

	t.Run("a member accepting an expired invite", func(t *testing.T) {
		_, memberKey := s.MakeMember(t, "settled")
		inv := s.CreateInvite(t, adminKey, "admin")
		setInviteColumn(t, s, inv.ID, "expires_at", pastTime())
		if r := s.Accept(t, memberKey, inv.Token); r.Status != http.StatusGone || r.ErrorMessage() != "invite expired" {
			t.Fatalf("got %d %q, want 410 invite expired", r.Status, r.ErrorMessage())
		}
	})
	t.Run("the admin token presenting an unknown token", func(t *testing.T) {
		if r := s.Accept(t, s.AdminToken, randomToken(t)); r.Status != http.StatusForbidden || r.ErrorMessage() != "the admin token cannot join the team" {
			t.Fatalf("got %d %q, want 403 the admin token cannot join the team", r.Status, r.ErrorMessage())
		}
	})
	t.Run("a revoked invite that has also expired", func(t *testing.T) {
		inv := s.CreateInvite(t, adminKey, "admin")
		setInviteColumn(t, s, inv.ID, "revoked_at", time.Now().UTC().Format(timeLayout))
		setInviteColumn(t, s, inv.ID, "expires_at", pastTime())
		_, key := nonMember(t)
		if r := s.Accept(t, key, inv.Token); r.Status != http.StatusGone || r.ErrorMessage() != "invite revoked" {
			t.Fatalf("got %d %q, want 410 invite revoked", r.Status, r.ErrorMessage())
		}
	})
}

func TestAcceptInvite_RefusesExistingMember(t *testing.T) {
	s := servertest.New(t)
	memberID, memberKey := s.MakeMember(t, "mia")
	inv := s.CreateInvite(t, s.AdminToken, "admin")
	r := s.Accept(t, memberKey, inv.Token)
	if r.Status != http.StatusConflict || r.ErrorMessage() != "already a member of the team" {
		t.Fatalf("got %d %q, want 409 already a member of the team", r.Status, r.ErrorMessage())
	}
	if got := roleOf(t, s, memberID); got != "member" {
		t.Fatalf("the member's role is %q, want member", got)
	}
	if _, listed := listedInvites(t, s)[inv.ID]; !listed {
		t.Fatal("the invite is no longer listed")
	}
}

func TestRevokeInvite(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	inv := s.CreateInvite(t, adminKey, "member")
	before := inviteRow(t, s, inv.ID)
	if r := s.Do(t, http.MethodDelete, "/api/v1/team/invites/"+inv.ID, adminKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("revoking a pending invite: status %d: %s", r.Status, r.Body)
	}
	if _, listed := listedInvites(t, s)[inv.ID]; listed {
		t.Fatal("the revoked invite is still listed")
	}
	_, outsider := s.SignIn(t, "outsider", "outsider@example.com")
	if r := s.Accept(t, outsider, inv.Token); r.Status != http.StatusGone || r.ErrorMessage() != "invite revoked" {
		t.Fatalf("accepting the revoked invite: got %d %q, want 410 invite revoked", r.Status, r.ErrorMessage())
	}
	after := inviteRow(t, s, inv.ID)
	if after.RevokedAt == nil || after.ExpiresAt != before.ExpiresAt {
		t.Fatalf("stored invite %+v, want revoked_at set and expires_at %s", after, before.ExpiresAt)
	}

	used := s.CreateInvite(t, adminKey, "member")
	_, joiner := s.SignIn(t, "joiner", "joiner@example.com")
	if r := s.Accept(t, joiner, used.Token); r.Status != http.StatusOK {
		t.Fatalf("accepting: status %d: %s", r.Status, r.Body)
	}
	expired := s.CreateInvite(t, adminKey, "member")
	setInviteColumn(t, s, expired.ID, "expires_at", pastTime())

	for _, tc := range []struct{ name, id string }{
		{"revoked", inv.ID}, {"used", used.ID}, {"expired", expired.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := inviteRow(t, s, tc.id)
			r := s.Do(t, http.MethodDelete, "/api/v1/team/invites/"+tc.id, adminKey, nil)
			if r.Status != http.StatusConflict || r.ErrorMessage() != "invite is not pending" {
				t.Fatalf("got %d %q, want 409 invite is not pending", r.Status, r.ErrorMessage())
			}
			if after := inviteRow(t, s, tc.id); !reflect.DeepEqual(after, before) {
				t.Fatalf("the invite changed from %+v to %+v", before, after)
			}
		})
	}
	if r := s.Do(t, http.MethodDelete, "/api/v1/team/invites/unknown-id", adminKey, nil); r.Status != http.StatusNotFound {
		t.Fatalf("revoking an unknown id: status %d, want 404", r.Status)
	}
}

func TestAcceptInvite_ConcurrentAcceptsAdmitOne(t *testing.T) {
	s := servertest.New(t)
	var people atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(2, 16).Draw(rt, "n")
		ids := make([]string, n)
		keys := make([]string, n)
		for i := range n {
			login := fmt.Sprintf("racer-%d", people.Add(1))
			ids[i], keys[i] = s.SignIn(t, login, login+"@example.com")
		}
		inv := s.CreateInvite(t, s.AdminToken, "member")
		before := len(teamMembers(t, s))

		answers := make([]*servertest.Response, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				answers[i] = s.Accept(t, keys[i], inv.Token)
			}()
		}
		wg.Wait()

		winner := -1
		for i, r := range answers {
			switch {
			case r.Status == http.StatusOK:
				if winner >= 0 {
					rt.Fatalf("two acceptances answered 200")
				}
				winner = i
			case r.Status == http.StatusGone && r.ErrorMessage() == "invite already used":
			default:
				rt.Fatalf("an acceptance answered %d %q", r.Status, r.ErrorMessage())
			}
		}
		if winner < 0 {
			rt.Fatalf("no acceptance answered 200")
		}
		members := teamMembers(t, s)
		if len(members) != before+1 {
			rt.Fatalf("the team grew by %d, want 1", len(members)-before)
		}
		if roleOf(t, s, ids[winner]) == "" {
			rt.Fatalf("the user whose acceptance answered 200 is not a member")
		}
	})
}

func TestAcceptInvite_RefusesAdminToken(t *testing.T) {
	s := servertest.New(t)
	inv := s.CreateInvite(t, s.AdminToken, "member")
	var createdBy *string
	if err := s.DB().SqlDB.QueryRow(`SELECT created_by FROM outpost_invites WHERE id = ?`, inv.ID).Scan(&createdBy); err != nil {
		t.Fatal(err)
	}
	if createdBy != nil {
		t.Fatalf("created_by is %q, want NULL for the admin token", *createdBy)
	}
	before := teamMembers(t, s)
	r := s.Accept(t, s.AdminToken, inv.Token)
	if r.Status != http.StatusForbidden || r.ErrorMessage() != "the admin token cannot join the team" {
		t.Fatalf("got %d %q, want 403 the admin token cannot join the team", r.Status, r.ErrorMessage())
	}
	if _, listed := listedInvites(t, s)[inv.ID]; !listed {
		t.Fatal("the invite is no longer listed")
	}
	if after := teamMembers(t, s); !reflect.DeepEqual(after, before) {
		t.Fatalf("members changed from %v to %v", before, after)
	}
}

// logBuffer collects apikit's log lines, written by the server's goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestAcceptInvite_TokenStaysOutOfTheLog(t *testing.T) {
	s := servertest.New(t, servertest.WithLogLevel("info"))
	var log logBuffer
	logrus.SetOutput(&log)
	t.Cleanup(func() { logrus.SetOutput(os.Stderr) })

	_, memberKey := s.MakeMember(t, "mem")
	_, outsiderKey := s.SignIn(t, "outsider", "outsider@example.com")
	accepted := s.CreateInvite(t, s.AdminToken, "member")
	pending := s.CreateInvite(t, s.AdminToken, "member")
	calls := []struct {
		key, token string
		status     int
	}{
		{outsiderKey, accepted.Token, http.StatusOK},
		{memberKey, pending.Token, http.StatusConflict},
		{s.AdminToken, pending.Token, http.StatusForbidden},
	}
	for _, c := range calls {
		if r := s.Accept(t, c.key, c.token); r.Status != c.status {
			t.Fatalf("accepting: status %d, want %d: %s", r.Status, c.status, r.Body)
		}
	}
	// The request log is written after the answer: wait for its lines.
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(log.String(), "/accept") < len(calls) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := strings.Count(log.String(), "/accept"); n < len(calls) {
		t.Fatalf("the log holds %d accept requests, want %d:\n%s", n, len(calls), log.String())
	}
	for _, tok := range []string{accepted.Token, pending.Token} {
		if strings.Contains(log.String(), tok) {
			t.Fatalf("the log holds an invite token:\n%s", log.String())
		}
	}
}
