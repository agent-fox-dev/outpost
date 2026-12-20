package sessions_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/sessions"
)

// TestRealClaude_ReachesMCP runs the installed Claude Code with the MCP
// configuration Outpost gives sessions, when it and an API key are there.
func TestRealClaude_ReachesMCP(t *testing.T) {
	key := os.Getenv("ANTHROPIC_API_KEY")
	claude, err := exec.LookPath("claude")
	if key == "" || err != nil {
		t.Skip("needs ANTHROPIC_API_KEY and claude on PATH")
	}
	s := servertest.NewSessions(t, servertest.WithRecorder())
	tok := s.CreatePAT(t, s.A.Key, "team:read", "tasks:read")

	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".outpost"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".outpost", "token"), []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(home, ".outpost", "headers.sh")
	if err := os.WriteFile(helper, []byte(sessions.HeadersScript), 0o700); err != nil {
		t.Fatal(err)
	}
	config := agent.ClaudeMCPConfig(agent.MCP{URL: s.URL + "/api/v1/mcp", HeadersHelper: helper})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude, "-p", "--mcp-config", config, "--permission-mode", "bypassPermissions",
		"call the outpost tool list_tasks")
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "ANTHROPIC_API_KEY=" + key}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("claude: %v\n%s", err, out.String())
	}

	var initialized, called bool
	for _, e := range s.Recorder.Exchanges() {
		if e.Path != "/api/v1/mcp" || e.Authorization != "Bearer "+tok {
			continue
		}
		initialized = initialized || strings.Contains(string(e.RequestBody), `"initialize"`)
		called = called || strings.Contains(string(e.RequestBody), `"tools/call"`)
	}
	if !initialized || !called {
		t.Fatalf("the server received initialize %v and tools/call %v with the token; claude said:\n%s", initialized, called, out.String())
	}
}
