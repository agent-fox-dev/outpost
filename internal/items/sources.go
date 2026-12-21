package items

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The messages of an item's sources.
const (
	MsgTextOrIssue   = "give either text or issue"
	MsgOneSource     = "give only one of text, issue and package"
	MsgBadIssue      = "issue must be an issue's number"
	MsgBadPackage    = "package must be a package's number"
	MsgNoIssues      = "no issues on this hub"
	msgProbeFailed   = "the package could not be read"
	importedFromText = "Imported from issue %d: %s"
)

// packageRef is a package's number.
var packageRef = regexp.MustCompile(`^[0-9]{1,4}$`)

// probePrefix begins the names of the package probe's volumes and
// containers.
const probePrefix = "outpost-package-"

// probeRepo is where the package probe clones the default branch.
const probeRepo = "/probe/repo"

// readSource reads which source the new item has, exactly one of text
// (with its title), issue and package, into ni.
func readSource(f map[string]json.RawMessage, ni *newItem) error {
	_, hasText, _ := text(f, "text")
	issueRaw, hasIssue := present(f, "issue")
	pkgRaw, hasPackage := present(f, "package")
	switch {
	case hasPackage && (hasText || hasIssue):
		return bad(MsgOneSource)
	case hasIssue && hasText:
		return bad(MsgTextOrIssue)
	case hasIssue:
		var n int64
		if err := json.Unmarshal(issueRaw, &n); err != nil || n < 1 {
			return bad(MsgBadIssue)
		}
		ni.issueNumber = n
		return nil
	case hasPackage:
		var ref string
		if err := json.Unmarshal(pkgRaw, &ref); err != nil || !packageRef.MatchString(ref) {
			return bad(MsgBadPackage)
		}
		ni.packageRef = ref
		return nil
	}
	return readText(f, ni)
}

// present answers the field's value when it is given and not null.
func present(f map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, ok := f[key]
	if !ok || string(raw) == "null" {
		return nil, false
	}
	return raw, true
}

// resolveSource fills the new item from its issue or its package, read
// from the workspace's hub or default branch; a text item is left as it
// is.
func (h *Handlers) resolveSource(ctx context.Context, ni *newItem) error {
	switch {
	case ni.issueNumber != 0:
		return h.fromIssue(ctx, ni)
	case ni.packageRef != "":
		return h.fromPackage(ctx, ni)
	}
	return nil
}

// fromIssue makes the item of the workspace's hub issue: its title, cut
// to MaxTitle characters, and its body, or a line naming the issue when
// it has none.
func (h *Handlers) fromIssue(ctx context.Context, ni *newItem) error {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, ni.workspace)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	is, err := hb.Issue(ctx, ni.issueNumber)
	var ce *hub.CapabilityError
	switch {
	case errors.As(err, &ce) && ce.Name == hub.CapIssues:
		return conflict(MsgNoIssues)
	case errors.Is(err, hub.ErrIssueNotFound):
		return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("issue %d not found", ni.issueNumber))
	case err != nil:
		return echo.NewHTTPError(http.StatusBadGateway, fmt.Sprintf("reading issue %d: %v", ni.issueNumber, err))
	}
	ni.title = cut(strings.TrimSpace(is.Title), MaxTitle)
	if ni.title == "" {
		ni.title = fmt.Sprintf("Issue %d", is.Number)
	}
	ni.text = strings.TrimSpace(is.Body)
	if ni.text == "" {
		ni.text = fmt.Sprintf(importedFromText, is.Number, is.Title)
	}
	ni.text = cut(ni.text, MaxText)
	ni.issue = &IssueRef{Number: is.Number, URL: is.URL}
	return nil
}

// fromPackage makes the item of a package active on the workspace's
// default branch, read with speca in a probe container: the item is ready
// with the package, and is not planned.
func (h *Handlers) fromPackage(ctx context.Context, ni *newItem) error {
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, ni.workspace)
	if err != nil {
		return err
	}
	var supported bool
	var problem string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT spec_supported, spec_problem FROM outpost_workspaces WHERE id = ?`,
		ws.ID).Scan(&supported, &problem); err != nil {
		return err
	}
	if !supported {
		if problem == "" {
			problem = msgSpecUnusable
		}
		return conflict(problem)
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	pkg, err := h.probePackage(ctx, ws, hb, ni.packageRef)
	if err != nil {
		return err
	}
	if pkg.Status != "active" {
		return conflict(fmt.Sprintf("package %s is %s, not active", ni.packageRef, pkg.Status))
	}
	ni.pkg = pkg
	ni.title = cut(pkg.Title, MaxTitle)
	if ni.title == "" {
		ni.title = pkg.SpecID + "_" + pkg.SpecName
	}
	ni.text = fmt.Sprintf("Created from the package %s, active on %s.", pkg.SpecDir, ws.DefaultBranch)
	ni.state, ni.plan = StateReady, false
	return nil
}

// probePackage reads package ref on the workspace's default branch: in a
// container of its image of its own, on a volume of its own, it clones
// the branch's head with the hub's credential and runs speca <ref>. The
// container and the volume are removed whatever happens.
func (h *Handlers) probePackage(ctx context.Context, ws workspaces.Session, hb hub.Hub, ref string) (*Package, error) {
	eng := h.engine()
	name := probePrefix + uuid.NewString()
	if err := eng.CreateVolume(ctx, name); err != nil {
		return nil, err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, name); err != nil {
			slog.Warn("items: removing the package probe's volume", "volume", name, "error", err)
		}
	}()
	id, err := eng.Start(ctx, engine.ContainerSpec{Name: name, Image: ws.Image, Volumes: map[string]string{name: "/probe"},
		CPUs: h.Options.CPUs, MemoryMB: h.Options.MemoryMB, Network: h.Options.Network})
	if err != nil {
		return nil, err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			slog.Warn("items: removing the package probe's container", "container", id, "error", err)
		}
	}()
	url := hb.CloneURL()
	if url == "" {
		if err := hb.Reachable(ctx); err != nil {
			return nil, err
		}
		url = hb.CloneURL()
	}
	code, out, err := h.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"git", "clone", "--quiet", "--depth", "1", "--branch", ws.DefaultBranch, url, probeRepo},
		Env: baseEnv(hb.CloneEnv()), Workdir: "/probe",
	}, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, withOutput(fmt.Sprintf("%s: the clone failed: exit code %d", msgProbeFailed, code), out)
	}
	code, out, err = h.runExec(ctx, id, engine.ExecSpec{Cmd: []string{"speca", ref}, Env: baseEnv(nil), Workdir: probeRepo}, nil)
	if err != nil {
		return nil, err
	}
	var answer struct {
		OK     bool `json:"ok"`
		Result struct {
			SpecDir  string `json:"spec_dir"`
			SpecID   string `json:"spec_id"`
			SpecName string `json:"spec_name"`
			Title    string `json:"title"`
			Status   string `json:"status"`
		} `json:"result"`
		Error struct {
			Stage string `json:"stage"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal([]byte(lastJSON(out)), &answer); jerr != nil {
		return nil, withOutput(fmt.Sprintf("%s: speca %s: exit code %d", msgProbeFailed, ref, code), out)
	}
	if !answer.OK {
		if answer.Error.Stage == "resolve" || code == 2 {
			return nil, echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("package %s not found on %s", ref, ws.DefaultBranch))
		}
		return nil, withOutput(fmt.Sprintf("%s: speca %s: exit code %d", msgProbeFailed, ref, code), out)
	}
	r := answer.Result
	return &Package{SpecID: r.SpecID, SpecName: r.SpecName, SpecDir: r.SpecDir, Title: r.Title, Status: r.Status}, nil
}
