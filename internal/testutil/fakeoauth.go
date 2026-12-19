// Package testutil holds test doubles shared by Outpost's tests.
package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// FakeOAuth is an OAuth provider served by httptest, speaking the protocol of
// apikit's `github` provider type: a code is exchanged at /token for an
// access token, which /user answers with the identity the test chose.
type FakeOAuth struct {
	srv *httptest.Server

	mu         sync.Mutex
	identities map[string]identity // code (also the access token) → identity
	ids        map[string]int64    // login → stable numeric id
	next       int
}

type identity struct {
	Login string
	Email string
	ID    int64
}

// NewFakeOAuth starts a fake provider, closed when the test ends.
func NewFakeOAuth(t testing.TB) *FakeOAuth {
	t.Helper()
	f := &FakeOAuth{identities: map[string]identity{}, ids: map[string]int64{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", f.token)
	mux.HandleFunc("GET /user", f.user)
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// AuthorizeURL, TokenURL and UserinfoURL are the endpoints to configure for
// apikit's `github` provider.
func (f *FakeOAuth) AuthorizeURL() string { return f.srv.URL + "/authorize" }
func (f *FakeOAuth) TokenURL() string     { return f.srv.URL + "/token" }
func (f *FakeOAuth) UserinfoURL() string  { return f.srv.URL + "/user" }

// Code returns a fresh authorization code for the person with this login and
// email. The same login always carries the same provider id, so signing in
// again with it is the same apikit user.
func (f *FakeOAuth) Code(login, email string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.ids[login]
	if !ok {
		id = int64(1000 + len(f.ids))
		f.ids[login] = id
	}
	f.next++
	code := fmt.Sprintf("code-%d", f.next)
	f.identities[code] = identity{Login: login, Email: email, ID: id}
	return code
}

func (f *FakeOAuth) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	code := r.PostForm.Get("code")
	f.mu.Lock()
	_, ok := f.identities[code]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": code, "token_type": "bearer"})
}

func (f *FakeOAuth) user(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	who, ok := f.identities[token]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"login": who.Login, "email": who.Email, "id": who.ID})
}
