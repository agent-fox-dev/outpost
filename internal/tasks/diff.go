package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// MsgNoDiff answers the diff of a task with no container and no snapshot.
const MsgNoDiff = "no diff yet"

// maxPatch is the most of a diff's patch answered, in bytes.
const maxPatch = 1 << 20

// maxDiffOutput is the most of the diff script's output read.
const maxDiffOutput = 64 << 20

// diffSeparator separates the sections of the diff script's output.
const diffSeparator = "\x00--outpost-diff--\x00"

// diffScript prints, for the base branch $0, the merge base of HEAD with
// origin's base, fetched first, then, each after diffSeparator: the
// changes' name-status and numstat against it (renames found), the
// untracked files, their numstat, and the patch of all of them.
const diffScript = `exec 2>/dev/null
base=$0
git fetch --quiet origin "+refs/heads/$base:refs/remotes/origin/$base"
mb=$(git merge-base HEAD "refs/remotes/origin/$base") || exit 3
sep() { printf '\0--outpost-diff--\0'; }
untracked() { git -c core.quotepath=off ls-files --others --exclude-standard; }
printf '%s' "$mb"; sep
git diff --no-color --no-ext-diff -M -z --name-status "$mb"; sep
git diff --no-color --no-ext-diff -M -z --numstat "$mb"; sep
untracked; sep
untracked | while IFS= read -r f; do git diff --no-index --numstat -- /dev/null "$f" | cut -f1,2; done; sep
git diff --no-color --no-ext-diff -M "$mb"
untracked | while IFS= read -r f; do git diff --no-color --no-ext-diff --no-index -- /dev/null "$f"; done
exit 0`

// DiffFile is a file a task's branch changed.
type DiffFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// Diff is a task's changes against the merge base with its base branch,
// committed and not, untracked files included; SnapshotAt is set when it
// is the snapshot taken when the task's last session stopped.
type Diff struct {
	Base       string     `json:"base"`
	MergeBase  string     `json:"merge_base"`
	Files      []DiffFile `json:"files"`
	Patch      string     `json:"patch"`
	Truncated  bool       `json:"truncated"`
	SnapshotAt *string    `json:"snapshot_at"`
}

// getDiff serves GET /tasks/:n/diff to every role: live while the task
// is awake, else the snapshot taken when its last session stopped, else
// 409 "no diff yet".
func (h *Handlers) getDiff(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if t.containerID != "" && (t.state == StateIdle || t.state == StateWorking) && !t.archivedAt.Valid {
		d, err := h.Runner.liveDiff(ctx, t)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, d)
	}
	d, err := snapshotOf(ctx, h.DB.SqlDB, t.number)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusConflict, MsgNoDiff)
	}
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, d)
}

// liveDiff reads task t's diff in its container.
func (r *Runner) liveDiff(ctx context.Context, t *task) (Diff, error) {
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, t.workspaceID)
	if err != nil {
		return Diff{}, err
	}
	hb, err := r.openHub(ws.Spec)
	if err != nil {
		return Diff{}, err
	}
	proc, err := r.engine().Exec(ctx, t.containerID, engine.ExecSpec{
		Cmd: []string{"sh", "-c", diffScript, t.baseBranch}, Env: baseEnv(hb.CloneEnv()),
		Workdir: agent.Workdir, User: agent.User, MergeStderr: true,
	})
	if err != nil {
		return Diff{}, fmt.Errorf("reading the diff: %w", err)
	}
	_ = proc.Stdin().Close()
	out, err := io.ReadAll(io.LimitReader(proc.Stdout(), maxDiffOutput))
	_, _ = io.Copy(io.Discard, proc.Stdout())
	code, werr := proc.Wait()
	switch {
	case err != nil:
		return Diff{}, fmt.Errorf("reading the diff: %w", err)
	case werr != nil:
		return Diff{}, fmt.Errorf("reading the diff: %w", werr)
	case code == 3:
		return Diff{}, fmt.Errorf("reading the diff: the branch has no merge base with %s", t.baseBranch)
	case code != 0:
		return Diff{}, fmt.Errorf("reading the diff: exit code %d", code)
	}
	d, err := parseDiff(string(out))
	d.Base = t.baseBranch
	return d, err
}

// parseDiff reads the diff script's output.
func parseDiff(out string) (Diff, error) {
	sections := strings.SplitN(out, diffSeparator, 6)
	if len(sections) != 6 {
		return Diff{}, errors.New("reading the diff: the git output is incomplete")
	}
	d := Diff{MergeBase: strings.TrimSpace(sections[0]), Files: []DiffFile{}}
	counts := numstat(sections[2])
	tokens := strings.Split(strings.TrimSuffix(sections[1], "\x00"), "\x00")
	for i := 0; i+1 < len(tokens); {
		status, path := tokens[i], tokens[i+1]
		i += 2
		if (strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")) && i < len(tokens) {
			path = tokens[i]
			i++
		}
		f := DiffFile{Path: path, Status: fileStatus(status)}
		f.Additions, f.Deletions = counts[path][0], counts[path][1]
		d.Files = append(d.Files, f)
	}
	untracked := strings.Split(strings.TrimSuffix(sections[3], "\n"), "\n")
	stats := strings.Split(strings.TrimSuffix(sections[4], "\n"), "\n")
	for i, path := range untracked {
		if path == "" {
			continue
		}
		f := DiffFile{Path: path, Status: "added"}
		if i < len(stats) {
			adds, _, _ := strings.Cut(stats[i], "\t")
			f.Additions, _ = strconv.Atoi(adds)
		}
		d.Files = append(d.Files, f)
	}
	slices.SortFunc(d.Files, func(a, b DiffFile) int { return strings.Compare(a.Path, b.Path) })
	d.Patch, d.Truncated = cutPatch(sections[5])
	return d, nil
}

// numstat reads git's numstat -z output: additions and deletions by path,
// a renamed file's by its new path; a binary file's are 0.
func numstat(section string) map[string][2]int {
	out := map[string][2]int{}
	tokens := strings.Split(strings.TrimSuffix(section, "\x00"), "\x00")
	for i := 0; i < len(tokens); i++ {
		fields := strings.SplitN(tokens[i], "\t", 3)
		if len(fields) != 3 {
			continue
		}
		path := fields[2]
		if path == "" && i+2 < len(tokens) {
			path = tokens[i+2]
			i += 2
		}
		adds, _ := strconv.Atoi(fields[0])
		dels, _ := strconv.Atoi(fields[1])
		out[path] = [2]int{adds, dels}
	}
	return out
}

// fileStatus names git's status letter.
func fileStatus(letter string) string {
	switch {
	case strings.HasPrefix(letter, "A"), strings.HasPrefix(letter, "C"):
		return "added"
	case strings.HasPrefix(letter, "D"):
		return "deleted"
	case strings.HasPrefix(letter, "R"):
		return "renamed"
	}
	return "modified"
}

// cutPatch cuts a patch longer than maxPatch at maxPatch bytes, back to the
// start of a character, and reports whether it did.
func cutPatch(patch string) (string, bool) {
	if len(patch) <= maxPatch {
		return patch, false
	}
	cut := maxPatch
	for cut > 0 && !utf8.RuneStart(patch[cut]) {
		cut--
	}
	return patch[:cut], true
}

// snapshotOf reads task n's last snapshot; sql.ErrNoRows when it has none.
func snapshotOf(ctx context.Context, q Querier, n int64) (Diff, error) {
	var raw, at string
	if err := q.QueryRowContext(ctx, `SELECT diff, snapshot_at FROM outpost_task_diffs WHERE task_number = ?`, n).Scan(&raw, &at); err != nil {
		return Diff{}, err
	}
	var d Diff
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return Diff{}, err
	}
	d.SnapshotAt = &at
	return d, nil
}

// snapshotDiff stores task t's live diff as its snapshot, before its
// session stops; a diff that cannot be read keeps the last snapshot.
func (r *Runner) snapshotDiff(ctx context.Context, t *task) {
	if t.containerID == "" {
		return
	}
	d, err := r.liveDiff(ctx, t)
	if err != nil {
		r.log.Warn("taking the diff's snapshot", "task", t.number, "error", err)
		return
	}
	d.SnapshotAt = nil
	raw, err := json.Marshal(d)
	if err != nil {
		return
	}
	err = r.exec(ctx, `INSERT INTO outpost_task_diffs (task_number, diff, snapshot_at) VALUES (?, ?, ?)
		ON CONFLICT (task_number) DO UPDATE SET diff = excluded.diff, snapshot_at = excluded.snapshot_at`,
		t.number, string(raw), r.stamp())
	if err != nil {
		r.log.Warn("storing the diff's snapshot", "task", t.number, "error", err)
	}
}
