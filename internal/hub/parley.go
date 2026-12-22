package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// parley is a workspace on a Parley hub, called through Parley's REST API
// (docs/api.md of agent-fox-dev/parley) with the credential as a bearer
// token.
type parley struct {
	spec Spec
	base string // the hub URL without a final slash
	call caller

	mu  sync.Mutex
	org string // the workspace's org_slug, once Reachable read it
}

func newParley(spec Spec) *parley {
	p := &parley{spec: spec, base: strings.TrimRight(spec.HubURL, "/")}
	p.call = caller{
		name:      spec.HubURL,
		header:    http.Header{"Authorization": {"Bearer " + string(spec.Credential)}, "Accept": {"application/json"}},
		message:   parleyMessage,
		errorType: parleyErrorType,
	}
	return p
}

// parleyMessage reads the message of Parley's error envelope
// {"error": {"code", "message", "error_type"}}.
func parleyMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Error.Message != "" {
		return envelope.Error.Message
	}
	return string(body)
}

// parleyErrorType reads the error_type of Parley's error envelope.
func parleyErrorType(body []byte) string {
	var envelope struct {
		Error struct {
			Type string `json:"error_type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	return envelope.Error.Type
}

func (p *parley) url(path string) string {
	return p.base + "/api/v1/workspaces/" + url.PathEscape(p.spec.Repo) + path
}

// Reachable reads the workspace, and keeps its organization for CloneURL.
func (p *parley) Reachable(ctx context.Context) error {
	var ws struct {
		OrgSlug string `json:"org_slug"`
	}
	if _, err := p.call.json(ctx, http.MethodGet, p.url(""), nil, nil, &ws); err != nil {
		return err
	}
	p.mu.Lock()
	p.org = ws.OrgSlug
	p.mu.Unlock()
	return nil
}

// syncFollows are the sync results of a branch that follows origin.
var syncFollows = []string{"created", "up_to_date", "fast_forward", "ahead"}

// FollowsOrigin syncs the workspace from origin and reads the branch's
// result.
func (p *parley) FollowsOrigin(ctx context.Context, branch string) error {
	branches, err := p.sync(ctx)
	if err != nil {
		return err
	}
	for _, b := range branches {
		if b.Name != branch {
			continue
		}
		switch {
		case slices.Contains(syncFollows, b.Result):
			return nil
		case b.Result == "diverged":
			return fmt.Errorf("%s diverged from origin", branch)
		case b.Result == "name_conflict":
			return fmt.Errorf("%s has a name conflict on the hub", branch)
		}
		return fmt.Errorf("%s does not follow origin: the sync answered %s", branch, b.Result)
	}
	return fmt.Errorf("branch %s not found", branch)
}

// syncBranch is one branch of Parley's sync answer.
type syncBranch struct {
	Name     string `json:"name"`
	Result   string `json:"result"`
	LocalSHA string `json:"local_sha"`
}

// sync syncs the workspace from origin, under the sync deadline, and
// answers its branches.
func (p *parley) sync(ctx context.Context) ([]syncBranch, error) {
	ctx, cancel := withDeadline(ctx, syncTimeout)
	defer cancel()
	var res struct {
		Branches []syncBranch `json:"branches"`
	}
	if _, err := p.call.json(ctx, http.MethodPost, p.url("/sync"), nil, nil, &res); err != nil {
		return nil, err
	}
	return res.Branches, nil
}

// Sync syncs the workspace from origin and answers the branch's result
// and its local head.
func (p *parley) Sync(ctx context.Context, branch string) (SyncResult, error) {
	branches, err := p.sync(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	for _, b := range branches {
		if b.Name == branch {
			return SyncResult{Default: b.Result, Tip: b.LocalSHA}, nil
		}
	}
	return SyncResult{}, fmt.Errorf("branch %s not found", branch)
}

// parleyLandError maps Parley's land_conflict to ErrConflict and its
// policy_blocked to ErrPolicyBlocked, each with Parley's message.
func parleyLandError(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Type {
		case "land_conflict":
			return fmt.Errorf("%w: %s", ErrConflict, se.Message)
		case "policy_blocked":
			return fmt.Errorf("%w: %s", ErrPolicyBlocked, se.Message)
		}
	}
	return err
}

// landState is Parley's answer to a land and to a read of it.
type landState struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	LandedSHA string `json:"landed_sha"`
	Reason    string `json:"reason"`
}

// Land lands the change's version, which Parley refuses when it is no
// longer the change's current one, waiting up to 60 s in the request and
// reading the landing until it ends, all under the land deadline.
func (p *parley) Land(ctx context.Context, l Land) (Landed, error) {
	ctx, cancel := withDeadline(ctx, landTimeout)
	defer cancel()
	var st landState
	path := fmt.Sprintf("/changes/%d/land?wait=60", l.Change)
	if _, err := p.call.json(ctx, http.MethodPost, p.url(path), map[string]any{"expected_version": l.HubVersion}, nil, &st); err != nil {
		return Landed{}, parleyLandError(err)
	}
	for st.State == "running" {
		select {
		case <-ctx.Done():
			return Landed{}, &UnreachableError{Name: p.Name(), Reason: noAnswer(ctx)}
		case <-time.After(landPoll):
		}
		rctx, rcancel := withDeadline(ctx, callTimeout)
		_, err := p.call.json(rctx, http.MethodGet, p.url("/lands/"+url.PathEscape(st.ID)), nil, nil, &st)
		rcancel()
		if err != nil {
			return Landed{}, parleyLandError(err)
		}
	}
	switch st.State {
	case "landed":
		return Landed{SHA: st.LandedSHA}, nil
	case "conflict":
		return Landed{}, fmt.Errorf("%w: %s", ErrConflict, st.Reason)
	case "blocked":
		return Landed{}, fmt.Errorf("%w: %s", ErrPolicyBlocked, st.Reason)
	}
	return Landed{}, fmt.Errorf("the landing ended %s: %s", st.State, st.Reason)
}

// AbandonChange abandons the change: POST .../changes/{number}/abandon.
func (p *parley) AbandonChange(ctx context.Context, change int) error {
	_, err := p.call.do(ctx, http.MethodPost, p.url(fmt.Sprintf("/changes/%d/abandon", change)), nil, nil)
	return err
}

// CommentIssue posts {body} to the issue's comments.
func (p *parley) CommentIssue(ctx context.Context, number int, body string) error {
	_, err := p.call.do(ctx, http.MethodPost, p.url(fmt.Sprintf("/issues/%d/comments", number)), map[string]string{"body": body}, nil)
	return err
}

// CloseIssue closes the issue, its comment carried by the close.
func (p *parley) CloseIssue(ctx context.Context, number int, comment string) error {
	body := map[string]string{}
	if comment != "" {
		body["comment"] = comment
	}
	_, err := p.call.do(ctx, http.MethodPost, p.url(fmt.Sprintf("/issues/%d/close", number)), body, nil)
	return err
}

// ChangeLanded reads the change: the commit its landing made, "" while
// it has not landed.
func (p *parley) ChangeLanded(ctx context.Context, change int) (string, error) {
	var c struct {
		Landed *struct {
			SHA string `json:"sha"`
		} `json:"landed"`
	}
	if _, err := p.call.json(ctx, http.MethodGet, p.url(fmt.Sprintf("/changes/%d", change)), nil, nil, &c); err != nil {
		return "", err
	}
	if c.Landed == nil {
		return "", nil
	}
	return c.Landed.SHA, nil
}

// CloneURL is <hub_url>/git/<org_slug>/<slug>.git, known once Reachable
// succeeded.
func (p *parley) CloneURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.org == "" {
		return ""
	}
	return p.base + "/git/" + p.org + "/" + p.spec.Repo + ".git"
}

// parleyGitUser is the user name of Parley's HTTP Basic credential, which
// Parley ignores.
const parleyGitUser = "x"

// CloneEnv gives git the credential as HTTP Basic with the user x; Parley
// ignores the user name.
func (p *parley) CloneEnv() map[string]string {
	return basicHeaderEnv(parleyGitUser, p.spec.Credential)
}

// document is a policy document as Parley answers it, every member kept as
// sent, so that a write sends back what Outpost does not read.
type document struct {
	revision int
	members  map[string]json.RawMessage
}

// readPolicy reads the policy document of the current revision.
func (p *parley) readPolicy(ctx context.Context) (document, error) {
	a, err := p.call.do(ctx, http.MethodGet, p.url("/policy"), nil, nil)
	if err != nil {
		return document{}, err
	}
	var doc document
	if err := json.Unmarshal(a.body, &doc.members); err != nil || doc.members == nil {
		return document{}, fmt.Errorf("decoding the policy: %v", err)
	}
	if rev, ok := doc.members["revision"]; ok {
		if err := json.Unmarshal(rev, &doc.revision); err != nil {
			return document{}, fmt.Errorf("decoding the policy's revision: %w", err)
		}
	}
	return doc, nil
}

// writePolicy replaces the policy with doc if it is still at doc's
// revision. The members the hub sets itself are left out.
func (p *parley) writePolicy(ctx context.Context, doc document) error {
	body := map[string]json.RawMessage{}
	for k, v := range doc.members {
		switch k {
		case "revision", "updated_at", "updated_by":
		default:
			body[k] = v
		}
	}
	header := http.Header{"If-Match": {strconv.Itoa(doc.revision)}}
	_, err := p.call.do(ctx, http.MethodPut, p.url("/policy"), body, header)
	return err
}

// writeAttempts bounds how often a policy write reads the policy again
// after another writer replaced it.
const writeAttempts = 3

// retryMismatch runs a read-then-write of the policy again, up to
// writeAttempts in all, while the hub answers 412: another writer replaced
// the policy between the read and the write.
func retryMismatch(write func() error) error {
	var err error
	for range writeAttempts {
		err = write()
		var se *StatusError
		if !errors.As(err, &se) || se.Status != http.StatusPreconditionFailed {
			return err
		}
	}
	return err
}

// wireRequirement and wireRule are what Outpost reads of the policy.
type wireRequirement struct {
	Checks      []string `json:"checks"`
	FreshChecks bool     `json:"fresh_checks"`
	Block       bool     `json:"block"`
}

type wireRule struct {
	Name    string          `json:"name"`
	Paths   []string        `json:"paths"`
	Require wireRequirement `json:"require"`
}

// Policy reads the landing policy.
func (p *parley) Policy(ctx context.Context) (Policy, error) {
	var wire struct {
		Revision int             `json:"revision"`
		Default  wireRequirement `json:"default"`
		Rules    []wireRule      `json:"rules"`
	}
	if _, err := p.call.json(ctx, http.MethodGet, p.url("/policy"), nil, nil, &wire); err != nil {
		return Policy{}, err
	}
	pol := Policy{Revision: wire.Revision, Default: Requirement(wire.Default)}
	for _, r := range wire.Rules {
		pol.Rules = append(pol.Rules, Rule{Name: r.Name, Paths: r.Paths, Require: Requirement(r.Require)})
	}
	return pol, nil
}

// AdoptPolicy adds Outpost's checks, after the checks named already, and
// fresh_checks to the default and to every rule that does not block and
// lacks one of them, and writes the policy under the revision it read. A
// policy that requires them already is not written.
func (p *parley) AdoptPolicy(ctx context.Context) error {
	return retryMismatch(func() error { return p.adoptPolicy(ctx) })
}

func (p *parley) adoptPolicy(ctx context.Context) error {
	doc, err := p.readPolicy(ctx)
	if err != nil {
		return err
	}
	changed := false
	if def, ok, err := adoptRequirement(doc.members["default"]); err != nil {
		return fmt.Errorf("decoding the policy's default: %w", err)
	} else if ok {
		doc.members["default"], changed = def, true
	}
	var rules []map[string]json.RawMessage
	if raw := doc.members["rules"]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return fmt.Errorf("decoding the policy's rules: %w", err)
		}
	}
	for _, rule := range rules {
		var req wireRequirement
		_ = json.Unmarshal(rule["require"], &req)
		if req.Block {
			continue
		}
		adopted, ok, err := adoptRequirement(rule["require"])
		if err != nil {
			return fmt.Errorf("decoding a rule of the policy: %w", err)
		}
		if ok {
			rule["require"], changed = adopted, true
		}
	}
	if !changed {
		return nil
	}
	if rules != nil {
		raw, err := json.Marshal(rules)
		if err != nil {
			return err
		}
		doc.members["rules"] = raw
	}
	return p.writePolicy(ctx, doc)
}

// adoptRequirement returns the requirement with the checks it lacks
// appended and fresh_checks set, every other member as it was, and whether
// it lacked any.
func adoptRequirement(raw json.RawMessage) (json.RawMessage, bool, error) {
	members := map[string]json.RawMessage{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &members); err != nil {
			return nil, false, err
		}
	}
	var checks []string
	if c, ok := members["checks"]; ok && string(c) != "null" {
		if err := json.Unmarshal(c, &checks); err != nil {
			return nil, false, err
		}
	}
	if !lacksChecks(Requirement{Checks: checks}) {
		return raw, false, nil
	}
	for _, c := range Checks {
		if !slices.Contains(checks, c) {
			checks = append(checks, c)
		}
	}
	members["checks"], _ = json.Marshal(checks)
	members["fresh_checks"] = json.RawMessage("true")
	out, err := json.Marshal(members)
	return out, true, err
}

// WriteRule writes the rule first among the policy's rules, in place of a
// rule of the same name, under the revision it read.
func (p *parley) WriteRule(ctx context.Context, rule Rule) error {
	return retryMismatch(func() error { return p.writeRule(ctx, rule) })
}

func (p *parley) writeRule(ctx context.Context, rule Rule) error {
	doc, err := p.readPolicy(ctx)
	if err != nil {
		return err
	}
	rules, err := rulesOf(doc)
	if err != nil {
		return err
	}
	checks := rule.Require.Checks
	if checks == nil {
		checks = []string{}
	}
	written, err := json.Marshal(map[string]any{
		"name":  rule.Name,
		"paths": rule.Paths,
		"require": map[string]any{
			"checks": checks, "fresh_checks": rule.Require.FreshChecks, "block": rule.Require.Block,
		},
	})
	if err != nil {
		return err
	}
	kept := []json.RawMessage{written}
	for _, r := range rules {
		if ruleName(r) != rule.Name {
			kept = append(kept, r)
		}
	}
	doc.members["rules"], _ = json.Marshal(kept)
	return p.writePolicy(ctx, doc)
}

// RemoveRule removes the named rule under the revision it read; a policy
// without it is not written.
func (p *parley) RemoveRule(ctx context.Context, name string) error {
	return retryMismatch(func() error { return p.removeRule(ctx, name) })
}

func (p *parley) removeRule(ctx context.Context, name string) error {
	doc, err := p.readPolicy(ctx)
	if err != nil {
		return err
	}
	rules, err := rulesOf(doc)
	if err != nil {
		return err
	}
	kept := []json.RawMessage{}
	for _, r := range rules {
		if ruleName(r) != name {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(rules) {
		return nil
	}
	doc.members["rules"], _ = json.Marshal(kept)
	return p.writePolicy(ctx, doc)
}

func rulesOf(doc document) ([]json.RawMessage, error) {
	var rules []json.RawMessage
	if raw := doc.members["rules"]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, fmt.Errorf("decoding the policy's rules: %w", err)
		}
	}
	return rules, nil
}

func ruleName(raw json.RawMessage) string {
	var r struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.Name
}

// maxPages bounds how many pages a listing reads.
const maxPages = 1000

// Issue reads the issue of the number with its body and state; a 404,
// or a pull request, wraps ErrIssueNotFound.
func (p *parley) Issue(ctx context.Context, number int64) (Issue, error) {
	var is struct {
		Number int64  `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		URL    string `json:"url"`
		IsPR   bool   `json:"is_pr"`
	}
	if _, err := p.call.json(ctx, http.MethodGet, p.url("/issues/"+strconv.FormatInt(number, 10)), nil, nil, &is); err != nil {
		return Issue{}, issueNotFound(number, err)
	}
	if is.IsPR {
		return Issue{}, fmt.Errorf("issue %d is a pull request: %w", number, ErrIssueNotFound)
	}
	return Issue{Number: is.Number, Title: is.Title, URL: is.URL, Body: is.Body, State: is.State}, nil
}

// Issues reads every page of the open issues, leaving out pull requests.
func (p *parley) Issues(ctx context.Context) ([]Issue, error) {
	var out []Issue
	cursor := ""
	for range maxPages {
		q := url.Values{"state": {"open"}, "limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page struct {
			Items []struct {
				Number int64  `json:"number"`
				Title  string `json:"title"`
				State  string `json:"state"`
				URL    string `json:"url"`
				IsPR   bool   `json:"is_pr"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
		}
		if _, err := p.call.json(ctx, http.MethodGet, p.url("/issues")+"?"+q.Encode(), nil, nil, &page); err != nil {
			return nil, err
		}
		for _, is := range page.Items {
			if is.IsPR || (is.State != "" && is.State != "open") {
				continue
			}
			out = append(out, Issue{Number: is.Number, Title: is.Title, URL: is.URL})
		}
		if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == cursor {
			sortIssues(out)
			return out, nil
		}
		cursor = *page.NextCursor
	}
	return nil, fmt.Errorf("the hub's issues ran past %d pages", maxPages)
}

// Capabilities: Parley has issues, CI and forks.
func (p *parley) Capabilities() map[string]Capability {
	return map[string]Capability{
		CapIssues: {Available: true}, CapCI: {Available: true}, CapForks: {Available: true},
	}
}

// Guarantee is GuaranteeParley.
func (p *parley) Guarantee() string { return GuaranteeParley }

// Name is the hub URL.
func (p *parley) Name() string { return p.spec.HubURL }

// sortIssues orders issues by number.
func sortIssues(issues []Issue) {
	slices.SortFunc(issues, func(a, b Issue) int { return cmp.Compare(a.Number, b.Number) })
}

// HasBranch lists the branch with git ls-remote on the workspace's clone
// URL, which it reads first when Reachable has not.
func (p *parley) HasBranch(ctx context.Context, branch string) (bool, error) {
	if p.CloneURL() == "" {
		if err := p.Reachable(ctx); err != nil {
			return false, err
		}
	}
	g := newGit(Spec{Kind: KindGit, Repo: p.CloneURL(), Credential: p.spec.Credential, CredentialUser: parleyGitUser})
	ok, err := g.HasBranch(ctx, branch)
	var ue *UnreachableError
	if errors.As(err, &ue) {
		return false, &UnreachableError{Name: p.Name(), Reason: ue.Reason}
	}
	return ok, err
}

// CreateFork creates the task fork name of the workspace, Parley's
// workspace <slug>--<name>, and returns its clone URL, the fork's hub_url.
// A fork that exists, which Parley answers 409, is read instead.
func (p *parley) CreateFork(ctx context.Context, name string) (string, error) {
	var fork struct {
		HubURL string `json:"hub_url"`
	}
	_, err := p.call.json(ctx, http.MethodPost, p.url("/forks"), map[string]string{"name": name}, nil, &fork)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		existing := p.base + "/api/v1/workspaces/" + url.PathEscape(p.spec.Repo+"--"+name)
		_, err = p.call.json(ctx, http.MethodGet, existing, nil, nil, &fork)
	}
	if err != nil {
		return "", err
	}
	if fork.HubURL == "" {
		return "", fmt.Errorf("the hub answered no clone URL for the fork %s", name)
	}
	return fork.HubURL, nil
}

// OpenDraftChange opens a draft change of the workspace from c.Branch of
// the workspace c.SourceWorkspace, the workspace itself when empty, to
// c.Base, its intent the body.
func (p *parley) OpenDraftChange(ctx context.Context, c DraftChange) (Change, error) {
	source := c.SourceWorkspace
	if source == "" {
		source = p.spec.Repo
	}
	var change struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}
	_, err := p.call.json(ctx, http.MethodPost, p.url("/changes"), map[string]any{
		"source":        map[string]string{"workspace_slug": source, "branch": c.Branch},
		"target_branch": c.Base, "title": c.Title, "intent": c.Body, "draft": true,
	}, nil, &change)
	if err != nil {
		return Change{}, err
	}
	if change.URL == "" {
		change.URL = p.url("/changes/" + strconv.Itoa(change.Number))
	}
	return Change{Number: change.Number, URL: change.URL}, nil
}

// workspaceURL is the URL of the workspace slug's path.
func (p *parley) workspaceURL(slug, path string) string {
	return p.base + "/api/v1/workspaces/" + url.PathEscape(slug) + path
}

// ResolveRef reads the ref object of the branch through GET
// /api/v1/workspaces/{source}/scm/refs/{name}, source being the task fork
// to read, or the workspace itself when empty; 404 ref_not_found wraps
// ErrRefNotFound.
func (p *parley) ResolveRef(ctx context.Context, source, ref string) (string, error) {
	if source == "" {
		source = p.spec.Repo
	}
	var obj struct {
		SHA string `json:"sha"`
	}
	_, err := p.call.json(ctx, http.MethodGet, p.workspaceURL(source, "/scm/refs/"+refPath(ref)), nil, nil, &obj)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	if err != nil {
		return "", err
	}
	if obj.SHA == "" {
		return "", fmt.Errorf("the hub answered no commit for %s", ref)
	}
	return obj.SHA, nil
}

// items reads every page of a Parley list from u into out, following
// next_cursor.
func (p *parley) items(ctx context.Context, u string, each func(raw json.RawMessage) error) error {
	cursor := ""
	for {
		page := u
		if cursor != "" {
			page += "&cursor=" + url.QueryEscape(cursor)
		}
		var list struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor *string           `json:"next_cursor"`
		}
		if _, err := p.call.json(ctx, http.MethodGet, page, nil, nil, &list); err != nil {
			return err
		}
		for _, raw := range list.Items {
			if err := each(raw); err != nil {
				return err
			}
		}
		if list.NextCursor == nil || *list.NextCursor == "" {
			return nil
		}
		cursor = *list.NextCursor
	}
}

// CIStatus finds, among the workspace's draft, open and landed changes
// whose source is in ref.SourceWorkspace, the one whose source branch is
// ref.Ref at ref.SHA, and reads the check results of that version:
// Parley reports checks per change version, not per commit. With no such
// change, or a check still pending, CI is pending; one failed is failed,
// all passed is passed. A check's conclusion is its status.
func (p *parley) CIStatus(ctx context.Context, ref CIRef) (CIResult, error) {
	source := ref.SourceWorkspace
	if source == "" {
		source = p.spec.Repo
	}
	q := url.Values{"source_workspace": {source}, "state": {"draft", "open", "landed"}, "limit": {"200"}}
	number, version := 0, 0
	err := p.items(ctx, p.url("/changes")+"?"+q.Encode(), func(raw json.RawMessage) error {
		var c struct {
			Number int `json:"number"`
			Source struct {
				Branch string `json:"branch"`
			} `json:"source"`
			Version int    `json:"version"`
			HeadSHA string `json:"head_sha"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if number == 0 && c.Source.Branch == ref.Ref && c.HeadSHA == ref.SHA {
			number, version = c.Number, c.Version
		}
		return nil
	})
	if err != nil || number == 0 {
		return CIResult{State: CIPending}, err
	}
	res := CIResult{}
	passed, failed := true, false
	checks := p.url(fmt.Sprintf("/changes/%d/checks", number)) + "?version=" + strconv.Itoa(version) + "&limit=200"
	err = p.items(ctx, checks, func(raw json.RawMessage) error {
		var c struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		res.Checks = append(res.Checks, CICheck{Name: c.Name, Conclusion: c.Status})
		switch c.Status {
		case CIFailed:
			failed = true
		case CIPassed:
		default:
			passed = false
		}
		return nil
	})
	switch {
	case err != nil:
		return CIResult{}, err
	case failed:
		res.State = CIFailed
	case passed && len(res.Checks) > 0:
		res.State = CIPassed
	default:
		res.State = CIPending
	}
	return res, nil
}

// ChangeVersion asks the hub which change and version have the commit
// sha as their head, GET .../changes/by-commit/{sha} answering {change,
// version, landed}; a 404 (change_not_found) is no version, as is an
// answer about another change.
func (p *parley) ChangeVersion(ctx context.Context, change int, sha string) (*int, error) {
	var found struct {
		Change  int  `json:"change"`
		Version int  `json:"version"`
		Landed  bool `json:"landed"`
	}
	_, err := p.call.json(ctx, http.MethodGet, p.url("/changes/by-commit/"+url.PathEscape(sha)), nil, nil, &found)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if found.Change != change || found.Version <= 0 {
		return nil, nil
	}
	return &found.Version, nil
}

// MarkReady makes the draft change open: PATCH .../changes/{number}
// {"state": "open"}.
func (p *parley) MarkReady(ctx context.Context, c Change) error {
	_, err := p.call.do(ctx, http.MethodPatch, p.url("/changes/"+strconv.Itoa(c.Number)), map[string]string{"state": "open"}, nil)
	return err
}

// ReportCheck puts the check's state on the change's version.
func (p *parley) ReportCheck(ctx context.Context, c Check) error {
	_, err := p.call.do(ctx, http.MethodPut, p.url("/changes/"+strconv.Itoa(c.Change)+"/checks/"+url.PathEscape(c.Name)),
		map[string]any{"status": c.Status, "version": c.HubVersion, "summary": c.Summary}, nil)
	return err
}

// Revert opens the change reverting the landed change's landing through
// POST /changes/{n}/revert and answers it with its version and head.
func (p *parley) Revert(ctx context.Context, change int) (Change, error) {
	var c struct {
		Number  int    `json:"number"`
		URL     string `json:"url"`
		Version int    `json:"version"`
		HeadSHA string `json:"head_sha"`
	}
	if _, err := p.call.json(ctx, http.MethodPost, p.url(fmt.Sprintf("/changes/%d/revert", change)), map[string]any{}, nil, &c); err != nil {
		return Change{}, err
	}
	if c.URL == "" {
		c.URL = p.url("/changes/" + strconv.Itoa(c.Number))
	}
	return Change{Number: c.Number, URL: c.URL, HubVersion: c.Version, SHA: c.HeadSHA}, nil
}

// PushDefault pushes the branch to origin through POST
// /branches/{branch}/push, with no force, under syncTimeout: Parley gives
// its push of origin two minutes.
func (p *parley) PushDefault(ctx context.Context, branch string) (string, error) {
	ctx, cancel := withDeadline(ctx, syncTimeout)
	defer cancel()
	var pushed struct {
		Result string `json:"result"`
	}
	if _, err := p.call.json(ctx, http.MethodPost, p.url("/branches/"+url.PathEscape(branch)+"/push"), map[string]any{}, nil, &pushed); err != nil {
		return "", err
	}
	return pushed.Result, nil
}
