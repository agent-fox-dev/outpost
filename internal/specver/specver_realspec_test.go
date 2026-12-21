//go:build realspec

package specver_test

import (
	"os/exec"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/specver"
)

// The speca installed here prints a version Parse reads.
func TestParse_RealSpeca(t *testing.T) {
	path, err := exec.LookPath("speca")
	if err != nil {
		t.Skip("speca is not installed")
	}
	out, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("speca --version: %v\n%s", err, out)
	}
	v, err := specver.Parse(string(out))
	if err != nil {
		t.Fatalf("Parse(%q): %v", out, err)
	}
	t.Logf("speca %s, supported: %v", v, specver.Supported(v))
}
