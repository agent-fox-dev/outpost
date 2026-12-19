package compose

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// checkout is the repository root, which holds compose.yaml and the Dockerfile.
func checkout(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// TestComposeFile_DeclaresTheInstall checks, without Docker, what the
// compose install declares: the image built from the Dockerfile, the named
// volume on /data, port 8080, the bootstrap variables from the environment
// and the restart policy; and that the image runs `outpost serve` as a
// non-root user with its XDG directories on /data.
func TestComposeFile_DeclaresTheInstall(t *testing.T) {
	root := checkout(t)
	raw, err := os.ReadFile(filepath.Join(root, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Build       any               `yaml:"build"`
			Ports       []string          `yaml:"ports"`
			Volumes     []string          `yaml:"volumes"`
			Environment map[string]string `yaml:"environment"`
			Restart     string            `yaml:"restart"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("compose.yaml: %v", err)
	}
	svc, ok := file.Services["outpost"]
	if !ok {
		t.Fatalf("compose.yaml has no outpost service")
	}
	if svc.Build == nil {
		t.Error("the outpost service is not built from the checkout")
	}
	if !slices.ContainsFunc(svc.Ports, func(p string) bool { return strings.HasSuffix(strings.Trim(p, `"`), "8080:8080") }) {
		t.Errorf("ports %v do not publish 8080", svc.Ports)
	}
	if !slices.Contains(svc.Volumes, "outpost-data:/data") {
		t.Errorf("volumes %v do not mount outpost-data on /data", svc.Volumes)
	}
	if _, ok := file.Volumes["outpost-data"]; !ok {
		t.Error("the named volume outpost-data is not declared")
	}
	for _, v := range []string{"OUTPOST_ADMIN_EMAIL", "OUTPOST_TEAM_NAME"} {
		if !strings.Contains(svc.Environment[v], "${"+v) {
			t.Errorf("%s is not passed from the environment: %q", v, svc.Environment[v])
		}
	}
	if svc.Restart != "unless-stopped" {
		t.Errorf("restart %q, want unless-stopped", svc.Restart)
	}

	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`CGO_ENABLED=0`),
		regexp.MustCompile(`(?m)^ENV .*XDG_CONFIG_HOME=/data/config`),
		regexp.MustCompile(`(?m)^ENV .*XDG_DATA_HOME=/data/data`),
		regexp.MustCompile(`(?m)^USER [^r0\s]\S*`),
		regexp.MustCompile(`(?m)^(ENTRYPOINT|CMD) .*"serve"`),
		regexp.MustCompile(`(?m)^EXPOSE 8080`),
	} {
		if !want.Match(dockerfile) {
			t.Errorf("the Dockerfile does not match %s", want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".dockerignore")); err != nil {
		t.Errorf(".dockerignore: %v", err)
	}
}
