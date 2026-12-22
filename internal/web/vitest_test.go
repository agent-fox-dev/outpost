package web_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestVitest runs each of the UI's own test files with vitest, so that go
// test reports them too. It skips where Node or web/node_modules is missing.
func TestVitest(t *testing.T) {
	t.Parallel()
	webDir, err := filepath.Abs("../../web")
	if err != nil {
		t.Fatal(err)
	}
	vitest := filepath.Join(webDir, "node_modules", "vitest", "vitest.mjs")
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if _, err := os.Stat(vitest); err != nil {
		t.Skip("web/node_modules is not installed: run npm --prefix web ci")
	}
	for name, file := range map[string]string{
		"design-system": "src/design-system.test.ts",
		"design-rules":  "src/design-rules.test.ts",
		"api":           "src/api.test.ts",
		"transcript":    "src/transcript.test.ts",
		"ui-check":      "scripts/ui-check.test.ts",
	} {
		// One file at a time, as each starts Node.
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(node, vitest, "run", file)
			cmd.Dir = webDir
			cmd.Env = append(os.Environ(), "CI=1", "NO_COLOR=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("vitest run %s: %v\n%s", file, err, out)
			}
		})
	}
}
