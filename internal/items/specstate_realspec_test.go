//go:build realspec

package items_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/items"
)

// The speca installed here answers a package's state in the shape
// ParseSpecState reads: its status and its tasks' states.
func TestParseSpecState_RealSpeca(t *testing.T) {
	path, err := exec.LookPath("speca")
	if err != nil {
		t.Skip("speca is not installed")
	}
	dir := t.TempDir()
	pkg := filepath.Join(dir, ".specs", "00_"+agenttest.PackageName)
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range agenttest.PackageFiles() {
		if err := os.WriteFile(filepath.Join(pkg, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "add the package"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	cmd := exec.Command(path, "00")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("speca 00: %v\n%s", err, out)
	}
	st, err := items.ParseSpecState(out)
	if err != nil {
		t.Fatalf("ParseSpecState: %v\n%s", err, out)
	}
	// speca lists the integration task it derives after the package's own.
	if st.Status != "draft" || len(st.Tasks) == 0 || st.Tasks[0].ID != 1 || st.Tasks[0].State != "pending" {
		t.Fatalf("speca 00 reads as %+v, want draft with task 1 pending", st)
	}
	if st.Finished() {
		t.Fatal("a draft package with a pending task reads as finished")
	}
}
