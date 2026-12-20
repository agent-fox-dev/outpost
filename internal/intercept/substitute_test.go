package intercept_test

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/intercept"
)

func TestSubstitute_BasicPassword(t *testing.T) {
	t.Parallel()
	printable := rapid.ByteRange(0x20, 0x7e)
	rapid.Check(t, func(t *rapid.T) {
		user := string(rapid.SliceOfN(printable.Filter(func(b byte) bool { return b != ':' }), 0, 64).Draw(t, "user"))
		value := string(rapid.SliceOfN(printable, 1, 512).Draw(t, "value"))
		h := http.Header{}
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+intercept.Placeholder("GITHUB_TOKEN"))))
		err := intercept.Substitute(h, "github.com", intercept.NewBindings(nil), func(name string) (string, bool) {
			return value, name == "GITHUB_TOKEN"
		})
		if err != nil {
			t.Fatalf("Substitute: %v", err)
		}
		encoded, ok := strings.CutPrefix(h.Get("Authorization"), "Basic ")
		if !ok {
			t.Fatalf("the header is %q, want Basic", h.Get("Authorization"))
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || string(decoded) != user+":"+value {
			t.Fatalf("the header decodes to %q (%v), want %q", decoded, err, user+":"+value)
		}
	})
}
