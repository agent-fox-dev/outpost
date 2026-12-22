// Package web serves Outpost's web UI under /ui/: the single-page app built
// from web/ with Vite into dist, which the binary embeds, so that building
// and testing the Go code needs no Node.
package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/labstack/echo/v4"
)

//go:embed all:dist
var dist embed.FS

// CSP is the Content-Security-Policy of every answer of the UI: the page
// loads its scripts, styles and images from the server alone and talks to
// no other origin.
const CSP = "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'"

// Files is the built UI, index.html at its root.
func Files() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}

// file is one built file, read once.
type file struct {
	body []byte
	typ  string
	etag string
}

// Register serves the UI on e: the files under /ui/, index.html for every
// other path under /ui/ whose last segment has no extension (the app's own
// routes, an invite's page among them), and the redirects of / and of an
// invite's link, /join/<token>.
func Register(e *echo.Echo) {
	files := map[string]file{}
	err := fs.WalkDir(Files(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := fs.ReadFile(Files(), p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		typ := mime.TypeByExtension(path.Ext(p))
		if typ == "" {
			typ = http.DetectContentType(body)
		}
		files[p] = file{body: body, typ: typ, etag: `"` + hex.EncodeToString(sum[:16]) + `"`}
		return nil
	})
	if err != nil {
		panic(err)
	}
	index, ok := files["index.html"]
	if !ok {
		panic("web: the embedded UI has no index.html; run make ui")
	}

	serve := func(c echo.Context) error {
		name := strings.TrimPrefix(path.Clean("/"+c.Param("*")), "/")
		f, ok := files[name]
		switch {
		case ok:
		case path.Ext(name) == "":
			f = index
		default:
			c.Response().Header().Set("Content-Security-Policy", CSP)
			return c.String(http.StatusNotFound, "404 page not found\n")
		}
		return send(c, f)
	}
	e.GET("/", func(c echo.Context) error { return c.Redirect(http.StatusFound, "/ui/") })
	e.GET("/ui", func(c echo.Context) error { return c.Redirect(http.StatusFound, "/ui/") })
	e.GET("/join/:token", func(c echo.Context) error {
		return c.Redirect(http.StatusFound, "/ui/invite/"+url.PathEscape(c.Param("token")))
	})
	e.GET("/ui/*", serve)
	e.HEAD("/ui/*", serve)
	e.GET("/ui/invite/:token", func(c echo.Context) error { return send(c, index) })
}

// send answers the file, or 304 when the request already holds it.
func send(c echo.Context, f file) error {
	h := c.Response().Header()
	h.Set("Content-Security-Policy", CSP)
	h.Set("Cache-Control", "no-cache")
	h.Set("ETag", f.etag)
	for _, tag := range strings.Split(c.Request().Header.Get("If-None-Match"), ",") {
		if strings.TrimSpace(tag) == f.etag {
			return c.NoContent(http.StatusNotModified)
		}
	}
	return c.Blob(http.StatusOK, f.typ, f.body)
}
