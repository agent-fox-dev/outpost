package hub

import (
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

// KindGitLab is a GitLab hub.
const KindGitLab = "gitlab"

// DefaultGitLabURL is a GitLab hub's API base URL when it names none.
const DefaultGitLabURL = "https://gitlab.com/api/v4"

// GuaranteeGitLab is GitLab's guarantee: as on GitHub, people with admin
// rights can bypass it.
const GuaranteeGitLab = GuaranteeGitHub

// ReasonNoMergeCommits is a GitLab Policy's ItemsReason for a project that
// does not merge with merge commits, which a revert needs.
const ReasonNoMergeCommits = "GitLab project must use merge commits"

// GitLab is a project on GitLab, called through GitLab's REST API v4 with
// the credential in PRIVATE-TOKEN. The project is addressed by its path,
// URL-encoded as one segment. GitLab has no policy Outpost can require its
// checks in outside GitLab Ultimate, so its policy is always weak.
type GitLab struct {
	spec Spec
	base string // the API base URL without a final slash
	call caller

	mu sync.Mutex
	// landEvery and landMax are the landing's wait for a pipeline; zero
	// means GitLabLandPoll and GitLabLandWait.
	landEvery, landMax time.Duration
}

// NewGitLab returns the GitLab hub of spec, DefaultGitLabURL when it names
// no hub URL. It makes no call to GitLab.
func NewGitLab(spec Spec) *GitLab {
	if spec.HubURL == "" {
		spec.HubURL = DefaultGitLabURL
	}
	g := &GitLab{spec: spec, base: strings.TrimRight(spec.HubURL, "/")}
	g.call = caller{
		name:    spec.HubURL,
		header:  http.Header{"Private-Token": {string(spec.Credential)}},
		message: gitLabMessage,
	}
	return g
}

// gitLabMessage reads the message of GitLab's error body: message, a
// string, an array of strings joined by "; ", or an object of fields
// flattened as "<field>: <values joined by ', '>", fields sorted and
// joined by "; "; else error_description; else error; else the body,
// which the caller's oneLine cuts to its first line of at most
// maxMessage bytes.
func gitLabMessage(body []byte) string {
	var e struct {
		Message          json.RawMessage `json:"message"`
		ErrorDescription string          `json:"error_description"`
		Error            string          `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		if msg := flatten(e.Message); msg != "" {
			return msg
		}
		if e.ErrorDescription != "" {
			return e.ErrorDescription
		}
		if e.Error != "" {
			return e.Error
		}
	}
	return strings.TrimSpace(string(body))
}

// flatten reads GitLab's message field in any of its three forms.
func flatten(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return strings.Join(list, "; ")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range fields {
			if !yield(k) {
				return
			}
		}
	})
	entries := make([]string, 0, len(keys))
	for _, k := range keys {
		var values []string
		if json.Unmarshal(fields[k], &values) != nil {
			var one string
			if json.Unmarshal(fields[k], &one) != nil {
				one = string(fields[k])
			}
			values = []string{one}
		}
		entries = append(entries, k+": "+strings.Join(values, ", "))
	}
	return strings.Join(entries, "; ")
}

// url is the API URL of path under the project, the project's path
// escaped as one segment.
func (g *GitLab) url(path string) string {
	return g.base + "/projects/" + url.PathEscape(g.spec.Repo) + path
}

// project is what Outpost reads of a GitLab project.
type gitLabProject struct {
	HTTPURLToRepo string `json:"http_url_to_repo"`
	DefaultBranch string `json:"default_branch"`
	MergeMethod   string `json:"merge_method"`
}

func (g *GitLab) readProject(ctx context.Context) (gitLabProject, error) {
	var p gitLabProject
	_, err := g.call.json(ctx, http.MethodGet, g.url(""), nil, nil, &p)
	return p, err
}

// CloneURLError is Reachable's error for a project whose http_url_to_repo
// is not the clone URL Outpost derives from the hub URL. Its text is
// "GitLab clone URL <got> differs from <want>; set hub_url to the
// instance's /api/v4".
type CloneURLError struct {
	Got, Want string
}

func (e *CloneURLError) Error() string {
	return "GitLab clone URL " + e.Got + " differs from " + e.Want + "; set hub_url to the instance's /api/v4"
}

// Reachable reads the project, and refuses one whose http_url_to_repo is
// not the clone URL derived from the hub URL with a *CloneURLError: every
// package that opens the hub clones from that.
func (g *GitLab) Reachable(ctx context.Context) error {
	p, err := g.readProject(ctx)
	if err != nil {
		return err
	}
	if want := g.CloneURL(); p.HTTPURLToRepo != want {
		return &CloneURLError{Got: p.HTTPURLToRepo, Want: want}
	}
	return nil
}

// CloneURL is the hub URL without its trailing /api/v4, plus
// /<repo>.git. It makes no call to GitLab.
func (g *GitLab) CloneURL() string {
	return strings.TrimSuffix(g.base, "/api/v4") + "/" + g.spec.Repo + ".git"
}

// CloneEnv gives git the token as HTTP Basic with the user oauth2.
func (g *GitLab) CloneEnv() map[string]string {
	return basicHeaderEnv("oauth2", g.spec.Credential)
}

// FollowsOrigin checks that the branch exists: on GitLab the project is
// origin.
func (g *GitLab) FollowsOrigin(ctx context.Context, branch string) error {
	ok, err := g.HasBranch(ctx, branch)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("branch %s not found", branch)
	}
	return nil
}

// HasBranch reads the branch; GitLab answers 404 for one that does not
// exist.
func (g *GitLab) HasBranch(ctx context.Context, branch string) (bool, error) {
	_, err := g.call.do(ctx, http.MethodGet, g.url("/repository/branches/"+url.PathEscape(branch)), nil, nil)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// Policy reads the project: GitLab requires no named statuses outside
// GitLab Ultimate, so the policy requires none of Outpost's checks, and a
// project that does not merge with merge commits gives ItemsReason
// ReasonNoMergeCommits. A 5xx is GitLab not answering.
func (g *GitLab) Policy(ctx context.Context) (Policy, error) {
	p, err := g.readProject(ctx)
	var se *StatusError
	if errors.As(err, &se) && se.Status >= 500 {
		return Policy{}, &UnreachableError{Name: g.Name(), Reason: se.Error()}
	}
	if err != nil {
		return Policy{}, err
	}
	var policy Policy
	if p.MergeMethod != "merge" {
		policy.ItemsReason = ReasonNoMergeCommits
	}
	return policy, nil
}

// errNoGitLabPolicy is AdoptPolicy's error: registration refuses
// adopt_policy on GitLab before it is ever called.
var errNoGitLabPolicy = errors.New("GitLab keeps no policy Outpost may write")

// AdoptPolicy is refused: GitLab keeps no policy Outpost may write.
func (g *GitLab) AdoptPolicy(context.Context) error { return errNoGitLabPolicy }

// WriteRule writes nothing: a protected path is enforced by Outpost alone.
func (g *GitLab) WriteRule(context.Context, Rule) error { return nil }

// RemoveRule writes nothing, as WriteRule.
func (g *GitLab) RemoveRule(context.Context, string) error { return nil }

// Capabilities: GitLab has issues and CI, and Outpost uses no forks there.
func (g *GitLab) Capabilities() map[string]Capability {
	return map[string]Capability{
		CapIssues: {Available: true}, CapCI: {Available: true},
		CapForks: {Available: false, Reason: ReasonNoForks},
	}
}

// Guarantee is GuaranteeGitLab.
func (g *GitLab) Guarantee() string { return GuaranteeGitLab }

// Name is the API base URL.
func (g *GitLab) Name() string { return g.spec.HubURL }

// pages reads every page of the list at path with the query, following
// X-Next-Page until it is empty, and passes each page's body to read.
func (g *GitLab) pages(ctx context.Context, path, query string, read func(body []byte) error) error {
	page := "1"
	for range maxPages {
		a, err := g.call.do(ctx, http.MethodGet, g.url(path)+"?"+query+"&page="+page, nil, nil)
		if err != nil {
			return err
		}
		if err := read(a.body); err != nil {
			return err
		}
		next := strings.TrimSpace(a.header.Get("X-Next-Page"))
		if next == "" {
			return nil
		}
		if _, err := strconv.Atoi(next); err != nil {
			return fmt.Errorf("the hub's next page %q is not a number", next)
		}
		page = next
	}
	return fmt.Errorf("the hub's list %s ran past %d pages", path, maxPages)
}

type gitLabIssue struct {
	IID         int64   `json:"iid"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	State       string  `json:"state"`
	WebURL      string  `json:"web_url"`
}

// Issues reads every page of the open issues, ordered by iid.
func (g *GitLab) Issues(ctx context.Context) ([]Issue, error) {
	var out []Issue
	err := g.pages(ctx, "/issues", "state=opened&per_page=100", func(body []byte) error {
		var items []gitLabIssue
		if err := json.Unmarshal(body, &items); err != nil {
			return fmt.Errorf("decoding the hub's issues: %w", err)
		}
		for _, is := range items {
			if is.State == "opened" {
				out = append(out, Issue{Number: is.IID, Title: is.Title, URL: is.WebURL})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortIssues(out)
	return out, nil
}

// Issue reads the issue of the iid with its description and state; a 404
// wraps ErrIssueNotFound.
func (g *GitLab) Issue(ctx context.Context, number int64) (Issue, error) {
	var is gitLabIssue
	if _, err := g.call.json(ctx, http.MethodGet, g.url("/issues/"+strconv.FormatInt(number, 10)), nil, nil, &is); err != nil {
		return Issue{}, issueNotFound(number, err)
	}
	out := Issue{Number: is.IID, Title: is.Title, URL: is.WebURL, State: is.State}
	if is.Description != nil {
		out.Body = *is.Description
	}
	return out, nil
}

// ResolveRef reads the commit the ref points at; GitLab answers an unknown
// ref 404, which wraps ErrRefNotFound. source is Parley's alone.
func (g *GitLab) ResolveRef(ctx context.Context, _ string, ref string) (string, error) {
	var commit struct {
		ID string `json:"id"`
	}
	_, err := g.call.json(ctx, http.MethodGet, g.url("/repository/commits/"+url.PathEscape(ref)), nil, nil, &commit)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	if err != nil {
		return "", err
	}
	if commit.ID == "" {
		return "", fmt.Errorf("the hub answered no commit for %s", ref)
	}
	return commit.ID, nil
}

// CIStatus reads every page of the commit's statuses, Outpost's own three
// left out: pending while there is none, or while one is not finished
// (any status but success, skipped, failed and canceled), even beside a
// failed one; then failed when one failed or was canceled; then passed
// when one succeeded; all skipped is failed, as on GitHub.
func (g *GitLab) CIStatus(ctx context.Context, ref CIRef) (CIResult, error) {
	var res CIResult
	unfinished, failed, success := false, false, false
	err := g.pages(ctx, "/repository/commits/"+url.PathEscape(ref.SHA)+"/statuses", "per_page=100", func(body []byte) error {
		var statuses []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(body, &statuses); err != nil {
			return fmt.Errorf("decoding the hub's statuses: %w", err)
		}
		for _, s := range statuses {
			if slices.Contains(Checks, s.Name) {
				continue
			}
			res.Checks = append(res.Checks, CICheck{Name: s.Name, Conclusion: s.Status})
			switch s.Status {
			case "success":
				success = true
			case "skipped":
			case "failed", "canceled":
				failed = true
			default:
				unfinished = true
			}
		}
		return nil
	})
	if err != nil {
		return CIResult{}, err
	}
	switch {
	case len(res.Checks) == 0 || unfinished:
		res.State = CIPending
	case failed || !success:
		res.State = CIFailed
	default:
		res.State = CIPassed
	}
	return res, nil
}

// The landing's wait for a running pipeline: how often the merge request
// is read again, and for how long.
const (
	GitLabLandPoll = 5 * time.Second
	GitLabLandWait = 60 * time.Second
)

// SetLandWait sets how often a merge GitLab refuses while the pipeline
// runs is tried again, and for how long, for tests.
func (g *GitLab) SetLandWait(every, max time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.landEvery, g.landMax = every, max
}

func (g *GitLab) landWait() (every, max time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.landEvery == 0 {
		return GitLabLandPoll, GitLabLandWait
	}
	return g.landEvery, g.landMax
}

func (g *GitLab) mrURL(iid int, rest string) string {
	return g.url("/merge_requests/" + strconv.Itoa(iid) + rest)
}

// gitLabMR is what Outpost reads of a merge request.
type gitLabMR struct {
	IID                 int     `json:"iid"`
	Title               string  `json:"title"`
	State               string  `json:"state"`
	WebURL              string  `json:"web_url"`
	MergeCommitSHA      *string `json:"merge_commit_sha"`
	SquashCommitSHA     *string `json:"squash_commit_sha"`
	SHA                 string  `json:"sha"`
	DetailedMergeStatus string  `json:"detailed_merge_status"`
}

func (g *GitLab) readMR(ctx context.Context, iid int) (gitLabMR, error) {
	var mr gitLabMR
	_, err := g.call.json(ctx, http.MethodGet, g.mrURL(iid, ""), nil, nil, &mr)
	return mr, err
}

// draftPrefix begins the title of a draft merge request.
const draftPrefix = "Draft: "

// OpenDraftChange opens a merge request from c.Branch to c.Base, a draft
// by its title "Draft: <title>". Its iid is the change's number; it has no
// node id.
func (g *GitLab) OpenDraftChange(ctx context.Context, c DraftChange) (Change, error) {
	var mr gitLabMR
	_, err := g.call.json(ctx, http.MethodPost, g.url("/merge_requests"), map[string]string{
		"source_branch": c.Branch, "target_branch": c.Base, "title": draftPrefix + c.Title, "description": c.Body,
	}, nil, &mr)
	if err != nil {
		return Change{}, err
	}
	return Change{Number: mr.IID, URL: mr.WebURL}, nil
}

// MarkReady reads the merge request and sets its title without the
// leading "Draft: ", which makes it ready.
func (g *GitLab) MarkReady(ctx context.Context, c Change) error {
	mr, err := g.readMR(ctx, c.Number)
	if err != nil {
		return err
	}
	title := strings.TrimPrefix(mr.Title, draftPrefix)
	if title == mr.Title {
		title = strings.TrimSpace(strings.TrimPrefix(mr.Title, "Draft:"))
	}
	_, err = g.call.do(ctx, http.MethodPut, g.mrURL(c.Number, ""), map[string]string{"title": title}, nil)
	return err
}

// AbandonChange closes the merge request.
func (g *GitLab) AbandonChange(ctx context.Context, change int) error {
	_, err := g.call.do(ctx, http.MethodPut, g.mrURL(change, ""), map[string]string{"state_event": "close"}, nil)
	return err
}

// gitLabStates are the commit status states of a check's states.
var gitLabStates = map[string]string{CheckPending: "pending", CheckPassed: "success", CheckFailed: "failed"}

// ReportCheck creates a commit status of c.SHA named after the check,
// whose description is the summary's last MaxStatusDescription
// characters, as on GitHub.
func (g *GitLab) ReportCheck(ctx context.Context, c Check) error {
	state, ok := gitLabStates[c.Status]
	if !ok {
		return fmt.Errorf("no commit status state for the check state %q", c.Status)
	}
	_, err := g.call.do(ctx, http.MethodPost, g.url("/statuses/"+url.PathEscape(c.SHA)), map[string]string{
		"state": state, "name": c.Name, "description": lastRunes(c.Summary, MaxStatusDescription),
	}, nil)
	return err
}

// blockedError is a merge GitLab refused for its policy: its text is the
// hub's answer, and it wraps ErrPolicyBlocked.
type blockedError struct{ *StatusError }

func (e blockedError) Is(target error) bool { return target == ErrPolicyBlocked }
func (e blockedError) Unwrap() error        { return e.StatusError }

// errPipelineRunning is Land's error once the pipeline ran past the wait.
var errPipelineRunning = errors.New("pipeline still running")

// Land merges the merge request l.Change at exactly l.SHA, keeping its
// source branch, and answers the merge commit. GitLab's refusals: 422, 406
// and 409, and 405 for a merge request whose detailed_merge_status is
// conflict or need_rebase, are conflicts; 405 while its pipeline runs is
// tried again every GitLabLandPoll for up to GitLabLandWait; 401, 403 and
// any other 405 are the policy blocking it.
func (g *GitLab) Land(ctx context.Context, l Land) (Landed, error) {
	every, max := g.landWait()
	deadline := time.Now().Add(max)
	for {
		var res struct {
			MergeCommitSHA *string `json:"merge_commit_sha"`
		}
		_, err := g.call.json(ctx, http.MethodPut, g.mrURL(l.Change, "/merge"),
			map[string]any{"sha": l.SHA, "should_remove_source_branch": false}, nil, &res)
		if err == nil {
			if res.MergeCommitSHA == nil || *res.MergeCommitSHA == "" {
				return Landed{}, errors.New("GitLab did not merge with a merge commit")
			}
			return Landed{SHA: *res.MergeCommitSHA}, nil
		}
		var se *StatusError
		if !errors.As(err, &se) {
			return Landed{}, err
		}
		switch se.Status {
		case http.StatusUnprocessableEntity, http.StatusNotAcceptable, http.StatusConflict:
			return Landed{}, fmt.Errorf("%w: %s", ErrConflict, se.Message)
		case http.StatusUnauthorized, http.StatusForbidden:
			return Landed{}, blockedError{se}
		case http.StatusMethodNotAllowed:
		default:
			return Landed{}, err
		}
		mr, rerr := g.readMR(ctx, l.Change)
		if rerr != nil {
			return Landed{}, rerr
		}
		switch mr.DetailedMergeStatus {
		case "conflict", "need_rebase":
			return Landed{}, fmt.Errorf("%w: %s", ErrConflict, mr.DetailedMergeStatus)
		case "ci_still_running", "ci_must_pass":
		default:
			return Landed{}, blockedError{se}
		}
		// The pipeline runs: wait for the merge request to become
		// mergeable, then merge again.
		for mr.DetailedMergeStatus == "ci_still_running" || mr.DetailedMergeStatus == "ci_must_pass" {
			if !time.Now().Before(deadline) {
				return Landed{}, errPipelineRunning
			}
			select {
			case <-ctx.Done():
				return Landed{}, ctx.Err()
			case <-time.After(every):
			}
			if mr, rerr = g.readMR(ctx, l.Change); rerr != nil {
				return Landed{}, rerr
			}
		}
	}
}

// ChangeLanded reads the merge request: "" before it is merged; once
// merged, its merge commit, else its squash commit, else its head, which
// a fast-forward made the target's. A project switched away from merge
// commits after its policy was read still merges: Land's error then
// leaves the landing to this answer.
func (g *GitLab) ChangeLanded(ctx context.Context, change int) (string, error) {
	mr, err := g.readMR(ctx, change)
	if err != nil || mr.State != "merged" {
		return "", err
	}
	for _, sha := range []*string{mr.MergeCommitSHA, mr.SquashCommitSHA} {
		if sha != nil && *sha != "" {
			return *sha, nil
		}
	}
	return mr.SHA, nil
}

// ChangeVersion answers nil: a merge request has no versions Outpost
// tracks.
func (g *GitLab) ChangeVersion(context.Context, int, string) (*int, error) { return nil, nil }

// CreateFork fails with ErrNoForks: a task works on a branch of the
// project.
func (g *GitLab) CreateFork(context.Context, string) (string, error) { return "", ErrNoForks }

// Revert answers ErrRevertHere: Outpost makes the revert commit itself.
func (g *GitLab) Revert(context.Context, int) (Change, error) { return Change{}, ErrRevertHere }

// Sync reads the branch's head: GitLab follows no origin.
func (g *GitLab) Sync(ctx context.Context, branch string) (SyncResult, error) {
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if _, err := g.call.json(ctx, http.MethodGet, g.url("/repository/branches/"+url.PathEscape(branch)), nil, nil, &b); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Default: SyncUpToDate, Tip: b.Commit.ID}, nil
}

// PushDefault answers PushNotNeeded: the project is origin.
func (*GitLab) PushDefault(context.Context, string) (string, error) { return PushNotNeeded, nil }

func (g *GitLab) issueURL(number int, rest string) string {
	return g.url("/issues/" + strconv.Itoa(number) + rest)
}

// CommentIssue posts the body as a note on the issue.
func (g *GitLab) CommentIssue(ctx context.Context, number int, body string) error {
	_, err := g.call.do(ctx, http.MethodPost, g.issueURL(number, "/notes"), map[string]string{"body": body}, nil)
	return err
}

// CloseIssue posts the comment as a note, when there is one, then closes
// the issue.
func (g *GitLab) CloseIssue(ctx context.Context, number int, comment string) error {
	if comment != "" {
		if err := g.CommentIssue(ctx, number, comment); err != nil {
			return err
		}
	}
	_, err := g.call.do(ctx, http.MethodPut, g.issueURL(number, ""), map[string]string{"state_event": "close"}, nil)
	return err
}
