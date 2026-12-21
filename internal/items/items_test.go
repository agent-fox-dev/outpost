package items_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// member is a member of the fixture's team.
type member struct {
	ID, Key, Login string
}

// fixture is a server on the local engine and a test clock, with two Git
// workspaces w and v that allow items and hold a spec root, the members A
// (login a) and B (login b), and an Admin.
type fixture struct {
	*servertest.Server
	local *enginetest.Local
	clock *servertest.Clock
	speca *agenttest.Speca
	// volumes holds the local engine's volumes by name.
	volumes       string
	admin, a, b   member
	repoW, repoV  *gitrepo.Repo
	wID, vID      string
	workspaceRefs map[string]string
}

func newFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	volumes := t.TempDir()
	local := enginetest.New(enginetest.WithVolumeRoot(volumes))
	t.Cleanup(func() { _ = local.Close() })
	speca := agenttest.InstallSpeca(t)
	local.PathDirs(speca.Dir)
	clock := servertest.NewClock()
	f := &fixture{local: local, clock: clock, speca: speca, volumes: volumes}
	// No loop runs unless a test asks for one: the tests start the
	// sessions they look at.
	noLoop := servertest.WithOptions(func(o *server.Options) { o.ItemTick = -1 })
	f.Server = servertest.New(t, append([]servertest.Option{servertest.WithEngine(local), servertest.WithClock(clock), noLoop}, opts...)...)
	f.admin.ID, f.admin.Key = f.AdminKey(t)
	f.admin.Login = "admin"
	f.a.ID, f.a.Key = f.MakeMember(t, "a")
	f.a.Login = "a"
	f.b.ID, f.b.Key = f.MakeMember(t, "b")
	f.b.Login = "b"
	f.repoW, f.wID = f.register(t, "w")
	f.repoV, f.vID = f.register(t, "v")
	return f
}

// register registers a Git workspace served by gitrepo whose main branch
// holds a spec root with the active package 01_base, and answers its
// repository and id.
func (f *fixture) register(t *testing.T, name string) (*gitrepo.Repo, string) {
	t.Helper()
	repo := gitrepo.New(t)
	repo.Commit(t, "main", basePackage, "add the spec root")
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", repo)
	r := f.Do(t, http.MethodPost, "/api/v1/workspaces", f.admin.Key, map[string]any{
		"name": name, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": "registry.test/outpost/app:1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %s: status %d: %s", name, r.Status, r.Body)
	}
	var v struct {
		ID string `json:"id"`
	}
	r.JSON(t, &v)
	return repo, v.ID
}

func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.DB().SqlDB.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.DB().SqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// ref is a member or workspace as the item view names it.
type ref struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
}

// itemView is an item as the API answers it.
type itemView struct {
	Number       int64           `json:"number"`
	Workspace    ref             `json:"workspace"`
	Kind         string          `json:"kind"`
	Title        string          `json:"title"`
	Text         string          `json:"text"`
	State        string          `json:"state"`
	Hold         *string         `json:"hold"`
	Owner        ref             `json:"owner"`
	Package      json.RawMessage `json:"package"`
	Branch       string          `json:"branch"`
	PlanApproval bool            `json:"plan_approval"`
	CreatedAt    string          `json:"created_at"`
}

// create creates an item through the credential and fails the test unless
// it is created.
func (f *fixture) create(t *testing.T, credential string, body map[string]any) itemView {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/items", credential, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("creating an item: status %d: %s", r.Status, r.Body)
	}
	var v itemView
	r.JSON(t, &v)
	return v
}

// newItem creates an unplanned feature item on the workspace for the
// member.
func (f *fixture) newItem(t *testing.T, m member, workspace, title string) itemView {
	t.Helper()
	return f.create(t, m.Key, map[string]any{"workspace": workspace, "kind": "feature", "title": title, "text": "Do " + title, "plan": false})
}

func (f *fixture) item(t *testing.T, n int64) items.Item {
	t.Helper()
	it, err := items.Load(context.Background(), f.DB().SqlDB, n)
	if err != nil {
		t.Fatalf("loading item %d: %v", n, err)
	}
	return it
}

// visible is the types of the events the member may see.
func (f *fixture) visible(t *testing.T, userID string) []events.Event {
	t.Helper()
	evs, err := events.Visible(context.Background(), f.DB(), userID, 0, 1000)
	if err != nil {
		t.Fatalf("reading the events: %v", err)
	}
	return evs
}

// itemEvents is the events of the type about item n that the member sees.
func (f *fixture) itemEvents(t *testing.T, userID, typ string, n int64) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range f.visible(t, userID) {
		if e.Type != typ {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatalf("event %d: %v", e.ID, err)
		}
		if num, _ := data["number"].(float64); int64(num) == n {
			out = append(out, data)
		}
	}
	return out
}

func wantError(t *testing.T, r *servertest.Response, status int, message string) {
	t.Helper()
	if r.Status != status || r.ErrorMessage() != message {
		t.Fatalf("got %d %q, want %d %q: %s", r.Status, r.ErrorMessage(), status, message, r.Body)
	}
}

func TestItems_Create(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{
		"workspace": "w", "kind": "feature", "title": "Add x", "text": "Do x", "plan": false,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("status %d: %s", r.Status, r.Body)
	}
	var raw map[string]json.RawMessage
	r.JSON(t, &raw)
	for _, k := range []string{"number", "workspace", "kind", "title", "text", "state", "hold", "owner", "package", "branch", "plan_approval", "created_at"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("the view lacks %s: %s", k, r.Body)
		}
	}
	var v itemView
	r.JSON(t, &v)
	if v.Number != 1 || v.Workspace != (ref{ID: f.wID, Name: "w"}) || v.Kind != "feature" || v.Title != "Add x" ||
		v.Text != "Do x" || v.State != "new" || v.Hold != nil || v.Owner != (ref{ID: f.a.ID, Username: "a"}) ||
		string(v.Package) != "null" || v.Branch != "item-1" || !v.PlanApproval || v.CreatedAt == "" {
		t.Fatalf("view %s", r.Body)
	}
	second := f.newItem(t, f.b, "v", "Add y")
	if second.Number != 2 || second.Workspace.Name != "v" {
		t.Fatalf("the second item is %d on %s, want 2 on v", second.Number, second.Workspace.Name)
	}
	for _, m := range []member{f.a, f.b, f.admin} {
		if got := f.itemEvents(t, m.ID, "item.created", 1); len(got) != 1 {
			t.Errorf("%s sees %d item.created events of item 1, want 1", m.Login, len(got))
		}
	}
	g := f.Do(t, http.MethodGet, "/api/v1/items/1", f.b.Key, nil)
	if g.Status != http.StatusOK {
		t.Fatalf("GET as B: status %d: %s", g.Status, g.Body)
	}
	var got itemView
	g.JSON(t, &got)
	if got.Number != v.Number || got.Title != v.Title || got.Owner != v.Owner || got.State != v.State || got.CreatedAt != v.CreatedAt {
		t.Fatalf("GET as B %s, want %s", g.Body, r.Body)
	}
	pat := f.CreatePAT(t, f.a.Key, "items:read")
	if l := f.Do(t, http.MethodGet, "/api/v1/items", pat, nil); l.Status != http.StatusOK {
		t.Fatalf("list with items:read: status %d: %s", l.Status, l.Body)
	}
	wantError(t, f.Do(t, http.MethodPost, "/api/v1/items", pat, map[string]any{"workspace": "w", "kind": "feature", "title": "t", "text": "x"}),
		http.StatusForbidden, "this token lacks scope items:write")
}

func TestItems_CreateRejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.exec(t, `INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command,
		health_timeout_s, image, items_allowed, items_reason, weak_policy, state, state_reason, created_at, spec_root)
		SELECT 'no-items', 'closed', hub, repo, hub_url, credential_user, default_branch, health_command, health_timeout_s, image,
		0, 'branch protection does not require Outpost''s checks', weak_policy, state, state_reason, created_at, 1
		FROM outpost_workspaces WHERE id = ?`, f.wID)
	f.exec(t, `INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command,
		health_timeout_s, image, items_allowed, items_reason, weak_policy, state, state_reason, created_at, spec_root)
		SELECT 'no-spec', 'bare', hub, repo, hub_url, credential_user, default_branch, health_command, health_timeout_s, image,
		1, '', weak_policy, state, state_reason, created_at, 0
		FROM outpost_workspaces WHERE id = ?`, f.wID)
	body := func(change map[string]any) map[string]any {
		b := map[string]any{"workspace": "w", "kind": "feature", "title": "t", "text": "x", "plan": false}
		for k, v := range change {
			if v == nil {
				delete(b, k)
				continue
			}
			b[k] = v
		}
		return b
	}
	for _, c := range []struct {
		name    string
		change  map[string]any
		status  int
		message string
	}{
		{"no workspace", map[string]any{"workspace": nil}, 400, "workspace is required"},
		{"empty workspace", map[string]any{"workspace": ""}, 400, "workspace is required"},
		{"kind", map[string]any{"kind": "chore"}, 400, "kind must be feature, defect or change"},
		{"empty title", map[string]any{"title": ""}, 400, "title must be 1 to 200 characters"},
		{"long title", map[string]any{"title": strings.Repeat("a", 201)}, 400, "title must be 1 to 200 characters"},
		{"title of 200", map[string]any{"title": strings.Repeat("a", 200)}, 201, ""},
		{"title of 200 é", map[string]any{"title": strings.Repeat("é", 200)}, 201, ""},
		{"title of 201 é", map[string]any{"title": strings.Repeat("é", 201)}, 400, "title must be 1 to 200 characters"},
		{"empty text", map[string]any{"text": ""}, 400, "text must be 1 to 100000 characters"},
		{"long text", map[string]any{"text": strings.Repeat("a", 100001)}, 400, "text must be 1 to 100000 characters"},
		{"text of 100000", map[string]any{"text": strings.Repeat("a", 100000)}, 201, ""},
		{"text of 60000 é", map[string]any{"text": strings.Repeat("é", 60000)}, 201, ""},
		{"no workspace", map[string]any{"workspace": "nope"}, 404, "workspace not found"},
		{"items not allowed", map[string]any{"workspace": "closed"}, 409, "branch protection does not require Outpost's checks"},
		{"no spec root", map[string]any{"workspace": "bare"}, 409, "initialise spec first"},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := f.count(t, `SELECT COUNT(*) FROM outpost_items`)
			r := f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, body(c.change))
			after := f.count(t, `SELECT COUNT(*) FROM outpost_items`)
			if c.status == 201 {
				if r.Status != 201 || after != before+1 {
					t.Fatalf("status %d, %d items after %d: %s", r.Status, after, before, r.Body)
				}
				return
			}
			wantError(t, r, c.status, c.message)
			if after != before {
				t.Fatalf("%d items stored after %d", after, before)
			}
		})
	}
	// A holds no claude-code account: the planner's start needs one, the
	// create does not.
	r := f.Do(t, http.MethodPost, "/api/v1/items", f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "t", "text": "x"})
	if r.Status != http.StatusCreated {
		t.Fatalf("a planned item without an account: status %d: %s", r.Status, r.Body)
	}
}

func listNumbers(t *testing.T, f *fixture, credential, query string) []int64 {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/items"+query, credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /items%s: status %d: %s", query, r.Status, r.Body)
	}
	var l struct {
		Items []itemView `json:"items"`
	}
	r.JSON(t, &l)
	out := []int64{}
	for _, it := range l.Items {
		out = append(out, it.Number)
	}
	return out
}

func TestItems_List(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.newItem(t, f.a, "w", "one")
	f.newItem(t, f.b, "w", "two")
	f.newItem(t, f.a, "v", "three")
	f.exec(t, `UPDATE outpost_items SET state = 'abandoned' WHERE number = 2`)
	f.exec(t, `UPDATE outpost_items SET state = 'ready' WHERE number = 3`)
	for _, c := range []struct {
		who   member
		query string
		want  []int64
	}{
		{f.b, "", []int64{3, 2, 1}},
		{f.b, "?state=new", []int64{1}},
		{f.b, "?workspace=w", []int64{2, 1}},
		{f.a, "?mine=true", []int64{3, 1}},
		{f.b, "?state=new&workspace=v", []int64{}},
		{f.a, "?state=ready&mine=true", []int64{3}},
	} {
		if got := listNumbers(t, f, c.who.Key, c.query); !slices.Equal(got, c.want) {
			t.Errorf("%s as %s: %v, want %v", c.query, c.who.Login, got, c.want)
		}
	}
	wantError(t, f.Do(t, http.MethodGet, "/api/v1/items?state=bogus", f.b.Key, nil), 400, "unknown state bogus")
}

func TestItems_PauseResume(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.newItem(t, f.a, "w", "one")
	r := f.Do(t, http.MethodPost, "/api/v1/items/1/pause", f.a.Key, nil)
	var v itemView
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.Hold == nil || *v.Hold != "paused" {
		t.Fatalf("pause: status %d: %s", r.Status, r.Body)
	}
	if evs := f.itemEvents(t, f.b.ID, "item.state", 1); len(evs) != 1 || evs[0]["hold"] != "paused" {
		t.Fatalf("item.state events after the pause: %v", evs)
	}
	wantError(t, f.Do(t, http.MethodPost, "/api/v1/items/1/pause", f.a.Key, nil), 409, "item is paused")
	r = f.Do(t, http.MethodPost, "/api/v1/items/1/resume", f.a.Key, nil)
	v = itemView{}
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.Hold != nil {
		t.Fatalf("resume: status %d: %s", r.Status, r.Body)
	}
	if evs := f.itemEvents(t, f.b.ID, "item.state", 1); len(evs) != 2 || evs[1]["hold"] != nil {
		t.Fatalf("item.state events after the resume: %v", evs)
	}
	wantError(t, f.Do(t, http.MethodPost, "/api/v1/items/1/pause", f.b.Key, nil), 403, "only the item's owner or an Admin can do this")
	if r := f.Do(t, http.MethodPost, "/api/v1/items/1/pause", f.admin.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause by an Admin: status %d: %s", r.Status, r.Body)
	}

	// A held item has no step due, which it has once its hold is gone.
	planned := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "p", "text": "x"})
	if _, ok := items.Due(f.item(t, planned.Number)); !ok {
		t.Fatalf("item %d has no step due before the pause", planned.Number)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(planned.Number, 10)+"/pause", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause: status %d: %s", r.Status, r.Body)
	}
	if step, ok := items.Due(f.item(t, planned.Number)); ok {
		t.Fatalf("held item %d has the step %s due", planned.Number, step)
	}
	f.ConnectAccount(t, f.a.Key, "claude-code", "api_key", "mine")
	f.Items().RunOnce(context.Background())
	time.Sleep(200 * time.Millisecond)
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_item_sessions WHERE item_number = ?`, planned.Number); n != 0 {
		t.Fatalf("the loop started %d sessions of a held item", n)
	}

	// take_over and give_back only move between their own holds.
	taken := f.newItem(t, f.a, "w", "taken")
	path := "/api/v1/items/" + strconv.FormatInt(taken.Number, 10)
	wantError(t, f.Do(t, http.MethodPost, path+"/give-back", f.a.Key, nil), 409, "item is new")
	move(t, f, taken.Number, "take_over")
	wantError(t, f.Do(t, http.MethodPost, path+"/resume", f.a.Key, nil), 409, "item is taken_over")
	if got := f.item(t, taken.Number).Hold; got != "taken_over" {
		t.Fatalf("hold %q after a refused resume, want taken_over", got)
	}
	if r := f.Do(t, http.MethodPost, path+"/give-back", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("give-back: status %d: %s", r.Status, r.Body)
	}
	if got := f.item(t, taken.Number).Hold; got != "" {
		t.Fatalf("hold %q after give-back, want none", got)
	}
}

// move moves item n by the event through items.Move.
func move(t *testing.T, f *fixture, n int64, event string) {
	t.Helper()
	ctx := context.Background()
	if err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error { return items.Move(ctx, tx, n, event) }); err != nil {
		t.Fatalf("moving item %d by %s: %v", n, event, err)
	}
}

// openRequest stores an open request of 08 for item n, addressed to the
// member, and answers its id.
func openRequest(t *testing.T, f *fixture, n int64, to string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	err := events.WithTx(ctx, f.DB().SqlDB, func(tx *sql.Tx) error {
		a, err := asks.Insert(ctx, tx, asks.Ask{ID: uuid.NewString(), Type: asks.TypeRequest, ItemRef: strconv.FormatInt(n, 10),
			Kind: "question", Text: "Which way?", ToID: to, Source: asks.SourceRequest})
		id = a.ID
		return err
	})
	if err != nil {
		t.Fatalf("storing a request of item %d: %v", n, err)
	}
	return id
}

func askState(t *testing.T, f *fixture, id string) string {
	t.Helper()
	var state string
	if err := f.DB().SqlDB.QueryRow(`SELECT state FROM outpost_asks WHERE id = ?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestItems_Abandon(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.newItem(t, f.a, "w", "one")
	f.newItem(t, f.a, "w", "two")
	first := openRequest(t, f, 1, f.a.ID)
	second := openRequest(t, f, 2, f.a.ID)
	r := f.Do(t, http.MethodPost, "/api/v1/items/1/abandon", f.a.Key, nil)
	var v itemView
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.State != "abandoned" {
		t.Fatalf("abandon: status %d: %s", r.Status, r.Body)
	}
	if evs := f.itemEvents(t, f.a.ID, "item.state", 1); len(evs) != 1 || evs[0]["to"] != "abandoned" {
		t.Fatalf("item.state events: %v", evs)
	}
	if got := askState(t, f, first); got != "cancelled" {
		t.Fatalf("item 1's request is %s, want cancelled", got)
	}
	if got := askState(t, f, second); got != "open" {
		t.Fatalf("item 2's request is %s, want open", got)
	}
	wantError(t, f.Do(t, http.MethodPost, "/api/v1/items/1/abandon", f.a.Key, nil), 409, "item is abandoned")
	f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = 2`)
	wantError(t, f.Do(t, http.MethodPost, "/api/v1/items/2/abandon", f.a.Key, nil), 409, "item is done")

	paused := f.newItem(t, f.a, "w", "four")
	ppath := "/api/v1/items/" + strconv.FormatInt(paused.Number, 10)
	if r := f.Do(t, http.MethodPost, ppath+"/pause", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause: status %d: %s", r.Status, r.Body)
	}
	r = f.Do(t, http.MethodPost, ppath+"/abandon", f.a.Key, nil)
	v = itemView{}
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.State != "abandoned" || v.Hold != nil {
		t.Fatalf("abandon of a paused item: status %d: %s", r.Status, r.Body)
	}
}

const day = 24 * time.Hour

// abandonAt abandons item n with the fixture's clock at when, and puts the
// clock back.
func (f *fixture) abandonAt(t *testing.T, n int64, when time.Time) {
	t.Helper()
	now := f.clock.Now()
	f.clock.Set(when)
	defer f.clock.Set(now)
	if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/abandon", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandoning item %d: status %d: %s", n, r.Status, r.Body)
	}
}

// withVolume gives item n its volume on the local engine, as its first
// session would.
func (f *fixture) withVolume(t *testing.T, n int64) {
	t.Helper()
	if _, err := f.local.EnsureVolume(context.Background(), items.Volume(n)); err != nil {
		t.Fatal(err)
	}
}

func TestItems_VolumeKeptThirtyDays(t *testing.T) {
	t.Parallel()

	t.Run("while the server runs", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.SweepEvery = 50 * time.Millisecond }))
		now := time.Now()
		old := f.newItem(t, f.a, "w", "abandoned 31 days ago").Number
		recent := f.newItem(t, f.a, "w", "abandoned 29 days ago").Number
		open := f.newItem(t, f.a, "w", "not finished").Number
		for _, n := range []int64{old, recent, open} {
			f.withVolume(t, n)
		}
		f.abandonAt(t, old, now.Add(-31*day))
		f.abandonAt(t, recent, now.Add(-29*day))
		f.exec(t, `UPDATE outpost_items SET updated_at = ? WHERE number = ?`, now.Add(-31*day).UTC().Format(audit.TimeLayout), open)

		deadline := time.Now().Add(time.Second)
		for f.local.VolumeDir(items.Volume(old)) != "" {
			if time.Now().After(deadline) {
				t.Fatal("the running server kept the volume of an item abandoned 31 days ago for a second")
			}
			time.Sleep(10 * time.Millisecond)
		}
		// A few more sweeps leave the others.
		time.Sleep(200 * time.Millisecond)
		for _, n := range []int64{recent, open} {
			if f.local.VolumeDir(items.Volume(n)) == "" {
				t.Errorf("the running server deleted the volume of item %d (%s)", n, f.item(t, n).Title)
			}
		}
	})
	t.Run("the sweep", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		now := f.clock.Now()
		stamp := func(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }
		cases := []struct {
			name    string
			end     func(n int64)
			deleted bool
		}{
			{"abandoned 31 days ago", func(n int64) { f.abandonAt(t, n, now.Add(-31*day)) }, true},
			{"abandoned 30 days and a minute ago", func(n int64) { f.abandonAt(t, n, now.Add(-30*day-time.Minute)) }, true},
			{"abandoned 30 days less a minute ago", func(n int64) { f.abandonAt(t, n, now.Add(-30*day+time.Minute)) }, false},
			{"done 31 days ago", func(n int64) {
				f.exec(t, `UPDATE outpost_items SET state = 'done', ended_at = ?, updated_at = ? WHERE number = ?`,
					stamp(now.Add(-31*day)), stamp(now), n)
			}, true},
			{"done 29 days ago", func(n int64) {
				f.exec(t, `UPDATE outpost_items SET state = 'done', ended_at = ? WHERE number = ?`, stamp(now.Add(-29*day)), n)
			}, false},
			{"abandoned before ended_at was kept, updated 31 days ago", func(n int64) {
				f.abandonAt(t, n, now.Add(-31*day))
				f.exec(t, `UPDATE outpost_items SET ended_at = NULL WHERE number = ?`, n)
			}, true},
			{"planning, updated 31 days ago", func(n int64) {
				move(t, f, n, items.EventPlan)
				f.exec(t, `UPDATE outpost_items SET updated_at = ? WHERE number = ?`, stamp(now.Add(-31*day)), n)
			}, false},
		}
		numbers := make([]int64, len(cases))
		for i, c := range cases {
			numbers[i] = f.newItem(t, f.a, "w", c.name).Number
			f.withVolume(t, numbers[i])
			c.end(numbers[i])
		}
		// An abandon records when the item ended.
		var ended sql.NullString
		if err := f.DB().SqlDB.QueryRow(`SELECT ended_at FROM outpost_items WHERE number = ?`, numbers[0]).Scan(&ended); err != nil {
			t.Fatal(err)
		}
		if want := stamp(now.Add(-31 * day)); ended.String != want {
			t.Fatalf("ended_at of the item abandoned 31 days ago is %q, want %q", ended.String, want)
		}

		if err := items.SweepVolumes(context.Background(), f.DB().SqlDB, f.local, now); err != nil {
			t.Fatalf("SweepVolumes: %v", err)
		}
		for i, c := range cases {
			n := numbers[i]
			gone := f.local.VolumeDir(items.Volume(n)) == ""
			var deletedAt sql.NullString
			if err := f.DB().SqlDB.QueryRow(`SELECT files_deleted_at FROM outpost_items WHERE number = ?`, n).Scan(&deletedAt); err != nil {
				t.Fatal(err)
			}
			if gone != c.deleted || deletedAt.Valid != c.deleted {
				t.Errorf("item %s: volume deleted %v, files_deleted_at %q; want deleted %v", c.name, gone, deletedAt.String, c.deleted)
			}
			if deletedAt.Valid && deletedAt.String != stamp(now) {
				t.Errorf("item %s: files_deleted_at %q, want %q", c.name, deletedAt.String, stamp(now))
			}
		}
		if got := f.item(t, numbers[0]); got.Title != cases[0].name {
			t.Fatalf("the swept item is %+v, want it kept", got)
		}

		// A second sweep finds nothing more to do, and a volume already
		// gone counts as deleted.
		f.exec(t, `UPDATE outpost_items SET files_deleted_at = NULL WHERE number = ?`, numbers[0])
		if err := items.SweepVolumes(context.Background(), f.DB().SqlDB, f.local, now); err != nil {
			t.Fatalf("the second SweepVolumes: %v", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM outpost_items WHERE files_deleted_at IS NOT NULL`); n != 4 {
			t.Fatalf("%d items have files_deleted_at after the second sweep, want 4", n)
		}
	})
}

func removed(l *enginetest.Local, id string) bool {
	for _, c := range l.Containers() {
		if c.ID == id {
			return c.Removed
		}
	}
	return false
}

// threadEntry is one entry of an item's thread.
type threadEntry struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Author *ref   `json:"author"`
}

func TestItems_NotesAndThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.newItem(t, f.a, "w", "one")
	r := f.Do(t, http.MethodPost, "/api/v1/items/1/notes", f.b.Key, map[string]any{"text": "keep it small"})
	if r.Status != http.StatusCreated {
		t.Fatalf("note: status %d: %s", r.Status, r.Body)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/items/1/pause", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("pause: status %d: %s", r.Status, r.Body)
	}
	if r := f.Do(t, http.MethodPost, "/api/v1/items/1/notes", f.a.Key, map[string]any{"text": "and tested"}); r.Status != http.StatusCreated {
		t.Fatalf("second note: status %d: %s", r.Status, r.Body)
	}
	th := f.Do(t, http.MethodGet, "/api/v1/items/1/thread", f.b.Key, nil)
	if th.Status != http.StatusOK {
		t.Fatalf("thread: status %d: %s", th.Status, th.Body)
	}
	var got struct {
		Entries []threadEntry `json:"entries"`
	}
	th.JSON(t, &got)
	want := []threadEntry{
		{Type: "notice", Text: "created by a"},
		{Type: "note", Text: "keep it small", Author: &ref{ID: f.b.ID, Username: "b"}},
		{Type: "notice", Text: "paused by a"},
		{Type: "note", Text: "and tested", Author: &ref{ID: f.a.ID, Username: "a"}},
	}
	if len(got.Entries) != len(want) {
		t.Fatalf("thread %s", th.Body)
	}
	for i, e := range got.Entries {
		w := want[i]
		if e.Type != w.Type || e.Text != w.Text || (w.Author != nil && (e.Author == nil || *e.Author != *w.Author)) {
			t.Fatalf("entry %d: %+v, want %+v: %s", i, e, w, th.Body)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM outpost_item_thread WHERE item_number = 1`); n != 4 {
		t.Fatalf("%d thread rows, want 4", n)
	}

	wantError(t, f.Do(t, http.MethodPatch, "/api/v1/items/1", f.a.Key, map[string]any{"owner": f.b.ID}), 403, "only an Admin can reassign an item")
	f.exec(t, `INSERT INTO outpost_item_sessions (id, item_number, step, state, container_id, started_at) VALUES ('s1', 1, 'planner', 'running', '', '')`)
	wantError(t, f.Do(t, http.MethodPatch, "/api/v1/items/1", f.admin.Key, map[string]any{"owner": f.b.ID}), 409, "a session is running")
	f.exec(t, `UPDATE outpost_item_sessions SET state = 'ended' WHERE id = 's1'`)
	p := f.Do(t, http.MethodPatch, "/api/v1/items/1", f.admin.Key, map[string]any{"owner": f.b.ID})
	var v itemView
	p.JSON(t, &v)
	if p.Status != http.StatusOK || v.Owner != (ref{ID: f.b.ID, Username: "b"}) {
		t.Fatalf("reassign: status %d: %s", p.Status, p.Body)
	}
}

// toolResult is a tools/call result.
type toolResult struct {
	Text    string
	IsError bool
}

// callTool calls the MCP tool with the arguments through the credential.
func (f *fixture) callTool(t *testing.T, credential, name string, args map[string]any) toolResult {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	r := f.DoRaw(t, http.MethodPost, "/api/v1/mcp", credential, body)
	var a struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if r.Status != http.StatusOK || json.Unmarshal(r.Body, &a) != nil || a.Error != nil || len(a.Result.Content) != 1 {
		t.Fatalf("tools/call %s: status %d: %s", name, r.Status, r.Body)
	}
	return toolResult{Text: a.Result.Content[0].Text, IsError: a.Result.IsError}
}

// toolSchemas are the MCP tools' input schemas, by name.
func (f *fixture) toolSchemas(t *testing.T, credential string) map[string]map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	r := f.DoRaw(t, http.MethodPost, "/api/v1/mcp", credential, body)
	var a struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if r.Status != http.StatusOK || json.Unmarshal(r.Body, &a) != nil {
		t.Fatalf("tools/list: status %d: %s", r.Status, r.Body)
	}
	out := map[string]map[string]any{}
	for _, tl := range a.Result.Tools {
		out[tl.Name] = tl.InputSchema
	}
	return out
}

func TestItems_MCP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pat := f.CreatePAT(t, f.a.Key, "items:read", "items:write")
	created := f.callTool(t, pat, "create_item", map[string]any{"workspace": "w", "kind": "feature", "title": "Greet", "text": "x", "plan": false})
	var v items.View
	if created.IsError || json.Unmarshal([]byte(created.Text), &v) != nil || v.Number != 1 || v.Title != "Greet" || v.State != items.StateNew {
		t.Fatalf("create_item answered %+v", created)
	}
	if got := f.callTool(t, pat, "get_item", map[string]any{"number": 1}); got.IsError || !strings.Contains(got.Text, `"title":"Greet"`) {
		t.Fatalf("get_item answered %+v", got)
	}
	if got := f.callTool(t, pat, "list_items", map[string]any{"state": "new"}); got.IsError || !strings.Contains(got.Text, `"number":1`) {
		t.Fatalf("list_items answered %+v", got)
	}

	// A task's session token reaches its task alone.
	f.seedTask(t, 1, f.wID, f.a.ID, false, "hi")
	token, err := sessions.Issue(context.Background(), f.DB().SqlDB, f.a.ID, 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := f.callTool(t, token, "create_item", map[string]any{"workspace": "w", "kind": "feature", "title": "t", "text": "x"}); !got.IsError ||
		!strings.Contains(got.Text, "this token is limited to task 1") {
		t.Fatalf("create_item with a session token answered %+v", got)
	}

	// A token that reads items cannot create one.
	reader := f.CreatePAT(t, f.a.Key, "items:read")
	if got := f.callTool(t, reader, "create_item", map[string]any{"workspace": "w", "kind": "feature", "title": "t", "text": "x"}); !got.IsError ||
		!strings.Contains(got.Text, "this token lacks scope items:write") {
		t.Fatalf("create_item with items:read answered %+v", got)
	}
	for name, args := range map[string]map[string]any{"list_items": {}, "get_item": {"number": 1}} {
		if got := f.callTool(t, reader, name, args); got.IsError {
			t.Fatalf("%s with items:read answered %+v", name, got)
		}
	}

	schemas := f.toolSchemas(t, f.a.Key)
	for name, want := range map[string]struct {
		props    map[string]string
		required []string
	}{
		"create_item": {map[string]string{"workspace": "string", "kind": "string", "title": "string", "text": "string", "issue": "integer",
			"package": "string", "plan": "boolean", "plan_approval": "boolean"}, []string{"workspace", "kind"}},
		"list_items": {map[string]string{"state": "string", "workspace": "string", "mine": "boolean"}, nil},
		"get_item":   {map[string]string{"number": "integer"}, []string{"number"}},
	} {
		s := schemas[name]
		props, _ := s["properties"].(map[string]any)
		if len(props) != len(want.props) {
			t.Fatalf("%s has the properties %v, want %v", name, props, want.props)
		}
		for p, typ := range want.props {
			if prop, _ := props[p].(map[string]any); prop["type"] != typ {
				t.Fatalf("%s.%s is %v, want %s", name, p, props[p], typ)
			}
		}
		var required []string
		if r, ok := s["required"].([]any); ok {
			for _, x := range r {
				required = append(required, x.(string))
			}
		}
		slices.Sort(required)
		if !slices.Equal(required, slices.Sorted(slices.Values(want.required))) {
			t.Fatalf("%s requires %v, want %v", name, required, want.required)
		}
	}
}
