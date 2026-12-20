package sessions_test

import (
	"net/url"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/sessions"
)

func TestSessionURL(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "OUTPOST_SESSION_URL" {
				return v
			}
			return ""
		}
	}
	for _, tc := range []struct {
		flag, env string
		port      int
		want      string
	}{
		{"http://a:1", "http://b:2", 8443, "http://a:1"},
		{"", "http://b:2", 8443, "http://b:2"},
		{"", "", 8443, "http://host.containers.internal:8443"},
	} {
		if got := sessions.URL(tc.flag, env(tc.env), tc.port); got != tc.want {
			t.Fatalf("URL(%q, env %q, %d) = %q, want %q", tc.flag, tc.env, tc.port, got, tc.want)
		}
	}

	s := servertest.New(t)
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Server().SessionURL(), "http://host.containers.internal:"+u.Port(); got != want {
		t.Fatalf("a server on port 0 gives sessions %q, want %q", got, want)
	}
}
