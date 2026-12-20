package servertest_test

import (
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// Test servers started by parallel tests each run on their own directories
// and their own team, and leave the process's environment as they found it.
func TestNew_StartsServersForParallelTests(t *testing.T) {
	configHome, configSet := os.LookupEnv("XDG_CONFIG_HOME")
	dataHome, dataSet := os.LookupEnv("XDG_DATA_HOME")
	t.Run("servers", func(t *testing.T) {
		for i := range 4 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				s := servertest.New(t)
				if s.AdminToken == "" {
					t.Fatal("the server printed no admin token on its first start")
				}
				_, key := s.AdminKey(t)
				if r := s.Do(t, http.MethodGet, "/api/v1/team", key, nil); r.Status != http.StatusOK {
					t.Fatalf("GET /api/v1/team: status %d: %s", r.Status, r.Body)
				}
			})
		}
	})
	if got, set := os.LookupEnv("XDG_CONFIG_HOME"); got != configHome || set != configSet {
		t.Errorf("XDG_CONFIG_HOME is %q (set %v) after the servers started, want %q (set %v)", got, set, configHome, configSet)
	}
	if got, set := os.LookupEnv("XDG_DATA_HOME"); got != dataHome || set != dataSet {
		t.Errorf("XDG_DATA_HOME is %q (set %v) after the servers started, want %q (set %v)", got, set, dataHome, dataSet)
	}
}
