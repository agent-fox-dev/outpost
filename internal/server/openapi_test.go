package server_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/pb33f/libopenapi"

	"github.com/agent-fox-dev/outpost/api"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestOpenAPI_ServedWithoutCredential(t *testing.T) {
	s := servertest.New(t)
	r := s.Do(t, http.MethodGet, "/api/v1/openapi.yaml", "", nil)
	if r.Status != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", r.Status, r.Body)
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/yaml") {
		t.Fatalf("Content-Type %q, want application/yaml", ct)
	}
	doc, err := libopenapi.NewDocument(r.Body)
	if err != nil {
		t.Fatalf("libopenapi cannot read the document: %v", err)
	}
	if v := doc.GetVersion(); !strings.HasPrefix(v, "3.1") {
		t.Fatalf("openapi %q, want 3.1", v)
	}
	if !bytes.Equal(r.Body, api.OpenAPI) {
		t.Fatal("the served document is not the embedded api/openapi.yaml")
	}
}

var echoParam = regexp.MustCompile(`:([A-Za-z_][A-Za-z0-9_]*)`)

func TestOpenAPI_MatchesRoutes(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	config := "[server]\nport = 0\nbind = \"127.0.0.1\"\n\n[logging]\nlevel = \"error\"\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := server.New(context.Background(), server.Options{AdminEmail: "admin@example.com", TeamName: "team", Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB().Close() })

	routes := map[string]bool{}
	for _, r := range s.Echo().Routes() {
		if r.Method == echo.RouteNotFound || !strings.HasPrefix(r.Path, server.MountPoint) {
			continue
		}
		routes[r.Method+" "+echoParam.ReplaceAllString(r.Path, "{$1}")] = true
	}

	doc, err := libopenapi.NewDocument(api.OpenAPI)
	if err != nil {
		t.Fatalf("libopenapi cannot read the document: %v", err)
	}
	model, err := doc.BuildV3Model()
	if err != nil {
		t.Fatalf("building the OpenAPI model: %v", err)
	}
	ops := map[string]bool{}
	if model.Model.Paths != nil {
		for path, item := range model.Model.Paths.PathItems.FromOldest() {
			for method := range item.GetOperations().FromOldest() {
				ops[strings.ToUpper(method)+" "+server.MountPoint+path] = true
			}
		}
	}
	if len(model.Model.Servers) > 0 {
		// The paths are written below the server URL, which is the mount point.
		if u := model.Model.Servers[0].URL; u != server.MountPoint {
			t.Fatalf("servers[0].url %q, want %s", u, server.MountPoint)
		}
	}

	var missing, extra []string
	for r := range routes {
		if !ops[r] {
			missing = append(missing, r)
		}
	}
	for o := range ops {
		if !routes[o] {
			extra = append(extra, o)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("routes the document does not describe:\n  %s\noperations the server does not serve:\n  %s",
			strings.Join(missing, "\n  "), strings.Join(extra, "\n  "))
	}
}
