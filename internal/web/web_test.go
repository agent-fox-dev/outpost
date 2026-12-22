package web_test

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/web"
)

// csp is the Content-Security-Policy of every answer of the UI.
const csp = "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'"

var (
	scriptRef = regexp.MustCompile(`<script[^>]+src="/ui/(assets/[^"]+\.js)"`)
	styleRef  = regexp.MustCompile(`<link[^>]+href="/ui/(assets/[^"]+\.css)"`)
	cssURL    = regexp.MustCompile(`url\(\s*['"]?/ui/([^'")?#]+)`)
	anyRef    = regexp.MustCompile(`(?:src|href)="/ui/([^"]+)"`)
)

// noRedirect answers each redirect itself instead of following it.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func get(t *testing.T, url string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func readDist(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(web.Files(), name)
	if err != nil {
		t.Fatalf("the embedded UI has no %s: %v", name, err)
	}
	return string(b)
}

func TestServe(t *testing.T) {
	t.Parallel()
	srv := servertest.New(t)
	index := readDist(t, "index.html")
	entry := scriptRef.FindStringSubmatch(index)
	style := styleRef.FindStringSubmatch(index)
	if entry == nil || style == nil {
		t.Fatalf("index.html names no entry chunk or stylesheet:\n%s", index)
	}

	for _, row := range []struct {
		path, status, typ string
		index             bool
	}{
		{"/ui/", "200", "text/html", true},
		{"/ui/" + entry[1], "200", "text/javascript", false},
		{"/ui/" + style[1], "200", "text/css", false},
		{"/ui/tasks/3", "200", "text/html", true},
		{"/ui/invite/abc", "200", "text/html", true},
		{"/ui/missing.js", "404", "", false},
	} {
		t.Run(row.path, func(t *testing.T) {
			resp, body := get(t, srv.URL+row.path)
			if got := resp.Status[:3]; got != row.status {
				t.Fatalf("status %s, want %s", resp.Status, row.status)
			}
			if got := resp.Header.Get("Content-Security-Policy"); got != csp {
				t.Errorf("Content-Security-Policy %q, want %q", got, csp)
			}
			if row.typ != "" && !strings.HasPrefix(resp.Header.Get("Content-Type"), row.typ) {
				t.Errorf("Content-Type %q, want %s", resp.Header.Get("Content-Type"), row.typ)
			}
			if row.index && body != index {
				t.Errorf("the answer is not index.html:\n%s", body)
			}
			if row.status != "200" {
				return
			}
			etag := resp.Header.Get("ETag")
			if resp.Header.Get("Cache-Control") != "no-cache" || etag == "" {
				t.Fatalf("Cache-Control %q, ETag %q: want no-cache and an ETag", resp.Header.Get("Cache-Control"), etag)
			}
			again, _ := get(t, srv.URL+row.path, "If-None-Match", etag)
			if again.StatusCode != http.StatusNotModified {
				t.Errorf("If-None-Match %s: status %s, want 304", etag, again.Status)
			}
			if got := again.Header.Get("Content-Security-Policy"); got != csp {
				t.Errorf("the 304's Content-Security-Policy %q", got)
			}
		})
	}

	for path, to := range map[string]string{"/": "/ui/", "/join/abc": "/ui/invite/abc"} {
		resp, _ := get(t, srv.URL+path)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != to {
			t.Errorf("GET %s: %s to %q, want 302 to %s", path, resp.Status, resp.Header.Get("Location"), to)
		}
	}

	resp, body := get(t, srv.URL+"/api/v1/openapi.yaml")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "openapi:") {
		t.Errorf("GET /api/v1/openapi.yaml: %s", resp.Status)
	}
	if resp.Header.Get("Content-Security-Policy") != "" {
		t.Error("the API's answers carry the UI's Content-Security-Policy")
	}
	resp, _ = get(t, srv.URL+"/api/v1/tasks")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/tasks without a key: %s, want 401", resp.Status)
	}
}

func TestDistEmbedded(t *testing.T) {
	t.Parallel()
	index := readDist(t, "index.html")
	var names []string
	for _, m := range anyRef.FindAllStringSubmatch(index, -1) {
		names = append(names, m[1])
	}
	if len(names) < 2 {
		t.Fatalf("index.html references %v", names)
	}
	for _, name := range append([]string(nil), names...) {
		if strings.HasSuffix(name, ".css") {
			for _, m := range cssURL.FindAllStringSubmatch(readDist(t, name), -1) {
				names = append(names, m[1])
			}
		}
	}
	for _, name := range names {
		readDist(t, name)
	}

	// Every built file is embedded, names beginning with _ or . included
	// (all:dist), so the embedded tree is the directory's.
	if got, want := files(t, web.Files()), files(t, os.DirFS("dist")); !slices.Equal(got, want) {
		t.Errorf("the embedded UI holds %v, the build %v", got, want)
	}
}

// files are the paths of the regular files of fsys, sorted.
func files(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}
