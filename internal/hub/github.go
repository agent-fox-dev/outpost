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
)

// gitHub is a repository on GitHub, called through GitHub's REST API with
// the credential as a bearer token. GitHub's branch protection is the
// policy, which Outpost reads and never writes.
type gitHub struct {
	spec        Spec
	base        string // the API base URL without a final slash
	owner, name string
	call        caller

	mu            sync.Mutex
	cloneURL      string // the repository's clone_url, once Reachable read it
	defaultBranch string // the repository's default_branch, likewise
}

func newGitHub(spec Spec) *gitHub {
	owner, name, _ := strings.Cut(spec.Repo, "/")
	g := &gitHub{spec: spec, base: strings.TrimRight(spec.HubURL, "/"), owner: owner, name: name}
	g.call = caller{
		name: spec.HubURL,
		header: http.Header{
			"Authorization":        {"Bearer " + string(spec.Credential)},
			"Accept":               {"application/vnd.github+json"},
			"X-Github-Api-Version": {"2022-11-28"},
		},
		message: gitHubMessage,
	}
	return g
}

// gitHubMessage reads the message of GitHub's error body {message,
// documentation_url}.
func gitHubMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	return string(body)
}

func (g *gitHub) url(path string) string {
	return g.base + "/repos/" + url.PathEscape(g.owner) + "/" + url.PathEscape(g.name) + path
}

// Reachable reads the repository, and keeps its clone_url and
// default_branch.
func (g *gitHub) Reachable(ctx context.Context) error {
	return g.readRepo(ctx)
}

func (g *gitHub) readRepo(ctx context.Context) error {
	var repo struct {
		CloneURL      string `json:"clone_url"`
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := g.call.json(ctx, http.MethodGet, g.url(""), nil, nil, &repo); err != nil {
		return err
	}
	g.mu.Lock()
	g.cloneURL, g.defaultBranch = repo.CloneURL, repo.DefaultBranch
	g.mu.Unlock()
	return nil
}

// FollowsOrigin checks that the branch exists: on GitHub the repository is
// origin.
func (g *gitHub) FollowsOrigin(ctx context.Context, branch string) error {
	ok, err := g.HasBranch(ctx, branch)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("branch %s not found", branch)
	}
	return nil
}

// HasBranch reads the branch; GitHub answers 404 for one that does not
// exist.
func (g *gitHub) HasBranch(ctx context.Context, branch string) (bool, error) {
	_, err := g.call.do(ctx, http.MethodGet, g.url("/branches/"+url.PathEscape(branch)), nil, nil)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// Sync reads the branch's head: GitHub follows no origin, so the branch
// is always up to date.
func (g *gitHub) Sync(ctx context.Context, branch string) (SyncResult, error) {
	var b struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if _, err := g.call.json(ctx, http.MethodGet, g.url("/branches/"+url.PathEscape(branch)), nil, nil, &b); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Default: SyncUpToDate, Tip: b.Commit.SHA}, nil
}

// Land merges the pull request l.Change with a merge commit, only while
// its head is l.SHA; a pull request GitHub cannot merge (405) or whose
// head moved (409) is a conflict.
func (g *gitHub) Land(ctx context.Context, l Land) (Landed, error) {
	var res struct {
		SHA string `json:"sha"`
	}
	path := fmt.Sprintf("/pulls/%d/merge", l.Change)
	if _, err := g.call.json(ctx, http.MethodPut, g.url(path), map[string]any{"sha": l.SHA, "merge_method": "merge"}, nil, &res); err != nil {
		// 405: not mergeable; 409: the head is no longer the version.
		var se *StatusError
		if errors.As(err, &se) && (se.Status == http.StatusMethodNotAllowed || se.Status == http.StatusConflict) {
			return Landed{}, fmt.Errorf("%w: %s", ErrConflict, se.Message)
		}
		return Landed{}, err
	}
	return Landed{SHA: res.SHA}, nil
}

// AbandonChange closes the pull request: PATCH .../pulls/{number}
// {state: closed}.
func (g *gitHub) AbandonChange(ctx context.Context, change int) error {
	_, err := g.call.do(ctx, http.MethodPatch, g.url(fmt.Sprintf("/pulls/%d", change)), map[string]string{"state": "closed"}, nil)
	return err
}

// CommentIssue posts {body} to the issue's comments.
func (g *gitHub) CommentIssue(ctx context.Context, number int, body string) error {
	_, err := g.call.do(ctx, http.MethodPost, g.url(fmt.Sprintf("/issues/%d/comments", number)), map[string]string{"body": body}, nil)
	return err
}

// CloseIssue posts the comment, when there is one, then sets the issue's
// state to closed.
func (g *gitHub) CloseIssue(ctx context.Context, number int, comment string) error {
	if comment != "" {
		if err := g.CommentIssue(ctx, number, comment); err != nil {
			return err
		}
	}
	_, err := g.call.do(ctx, http.MethodPatch, g.url(fmt.Sprintf("/issues/%d", number)), map[string]string{"state": "closed"}, nil)
	return err
}

// ChangeLanded reads the pull request: its merge commit once merged, ""
// before.
func (g *gitHub) ChangeLanded(ctx context.Context, change int) (string, error) {
	var pr struct {
		Merged   bool   `json:"merged"`
		MergeSHA string `json:"merge_commit_sha"`
	}
	if _, err := g.call.json(ctx, http.MethodGet, g.url(fmt.Sprintf("/pulls/%d", change)), nil, nil, &pr); err != nil {
		return "", err
	}
	if !pr.Merged {
		return "", nil
	}
	return pr.MergeSHA, nil
}

// CreateFork fails with ErrNoForks: Outpost makes no forks on GitHub, and
// a task works on a branch of the repository.
func (g *gitHub) CreateFork(context.Context, string) (string, error) { return "", ErrNoForks }

// OpenDraftChange opens a draft pull request from c.Branch to c.Base.
func (g *gitHub) OpenDraftChange(ctx context.Context, c DraftChange) (Change, error) {
	var pull struct {
		Number  int    `json:"number"`
		NodeID  string `json:"node_id"`
		HTMLURL string `json:"html_url"`
	}
	_, err := g.call.json(ctx, http.MethodPost, g.url("/pulls"), map[string]any{
		"title": c.Title, "head": c.Branch, "base": c.Base, "body": c.Body, "draft": true,
	}, nil, &pull)
	if err != nil {
		return Change{}, err
	}
	return Change{Number: pull.Number, URL: pull.HTMLURL, NodeID: pull.NodeID}, nil
}

// CloneURL is the repository's clone_url, once Reachable read it; before,
// on github.com, https://github.com/<owner>/<name>.git.
func (g *gitHub) CloneURL() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cloneURL == "" && g.base == DefaultGitHubURL {
		return "https://github.com/" + g.owner + "/" + g.name + ".git"
	}
	return g.cloneURL
}

// CloneEnv gives git the credential as HTTP Basic with the user
// x-access-token.
func (g *gitHub) CloneEnv() map[string]string {
	return basicHeaderEnv("x-access-token", g.spec.Credential)
}

// Policy reads the checks the branch protection of the default branch
// requires, from both contexts and checks[].context, as the default
// requirement. An unprotected branch, which GitHub answers 404, requires
// none.
func (g *gitHub) Policy(ctx context.Context) (Policy, error) {
	branch := g.spec.DefaultBranch
	if branch == "" {
		g.mu.Lock()
		branch = g.defaultBranch
		g.mu.Unlock()
	}
	if branch == "" {
		if err := g.readRepo(ctx); err != nil {
			return Policy{}, err
		}
		g.mu.Lock()
		branch = g.defaultBranch
		g.mu.Unlock()
	}
	var required struct {
		Contexts []string `json:"contexts"`
		Checks   []struct {
			Context string `json:"context"`
		} `json:"checks"`
	}
	_, err := g.call.json(ctx, http.MethodGet, g.url("/branches/"+url.PathEscape(branch)+"/protection/required_status_checks"), nil, nil, &required)
	var se *StatusError
	switch {
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		return Policy{}, nil
	case errors.As(err, &se) && se.Status >= 500:
		// GitHub could not answer: what the protection requires is not
		// known, and nothing is to be concluded from it.
		return Policy{}, &UnreachableError{Name: g.Name(), Reason: se.Error()}
	case err != nil:
		return Policy{}, err
	}
	var checks []string
	add := func(c string) {
		if !slices.Contains(checks, c) {
			checks = append(checks, c)
		}
	}
	for _, c := range required.Contexts {
		add(c)
	}
	for _, c := range required.Checks {
		add(c.Context)
	}
	return Policy{Default: Requirement{Checks: checks}}, nil
}

// AdoptPolicy writes nothing: branch protection is the repository
// owner's to change.
func (g *gitHub) AdoptPolicy(context.Context) error { return nil }

// WriteRule writes nothing: a protected path is enforced by Outpost alone.
func (g *gitHub) WriteRule(context.Context, Rule) error { return nil }

// RemoveRule writes nothing, as WriteRule.
func (g *gitHub) RemoveRule(context.Context, string) error { return nil }

// Issue reads the issue of the number with its body and state; a 404,
// or a pull request, wraps ErrIssueNotFound.
func (g *gitHub) Issue(ctx context.Context, number int64) (Issue, error) {
	var is struct {
		Number      int64           `json:"number"`
		Title       string          `json:"title"`
		Body        *string         `json:"body"`
		State       string          `json:"state"`
		HTMLURL     string          `json:"html_url"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if _, err := g.call.json(ctx, http.MethodGet, g.url("/issues/"+strconv.FormatInt(number, 10)), nil, nil, &is); err != nil {
		return Issue{}, issueNotFound(number, err)
	}
	if len(is.PullRequest) > 0 && string(is.PullRequest) != "null" {
		return Issue{}, fmt.Errorf("issue %d is a pull request: %w", number, ErrIssueNotFound)
	}
	out := Issue{Number: is.Number, Title: is.Title, URL: is.HTMLURL, State: is.State}
	if is.Body != nil {
		out.Body = *is.Body
	}
	return out, nil
}

// Issues reads every page of the open issues, following the Link header's
// rel="next", and leaves out the pull requests among them.
func (g *gitHub) Issues(ctx context.Context) ([]Issue, error) {
	next := g.url("/issues") + "?state=open&per_page=100"
	var out []Issue
	for range maxPages {
		var items []struct {
			Number      int64           `json:"number"`
			Title       string          `json:"title"`
			State       string          `json:"state"`
			HTMLURL     string          `json:"html_url"`
			PullRequest json.RawMessage `json:"pull_request"`
		}
		a, err := g.call.json(ctx, http.MethodGet, next, nil, nil, &items)
		if err != nil {
			return nil, err
		}
		for _, is := range items {
			if (len(is.PullRequest) > 0 && string(is.PullRequest) != "null") || (is.State != "" && is.State != "open") {
				continue
			}
			out = append(out, Issue{Number: is.Number, Title: is.Title, URL: is.HTMLURL})
		}
		link := nextLink(a.header.Get("Link"))
		if link == "" {
			sortIssues(out)
			return out, nil
		}
		// The credential goes only where the API is.
		if !strings.HasPrefix(link, g.base+"/") {
			return nil, fmt.Errorf("the hub's next page %s is not under %s", link, g.base)
		}
		next = link
	}
	return nil, fmt.Errorf("the hub's issues ran past %d pages", maxPages)
}

// nextLink is the URL of a Link header's rel="next", or "".
func nextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
		if !ok {
			continue
		}
		for param := range strings.SplitSeq(params, ";") {
			if strings.TrimSpace(param) == `rel="next"` {
				return strings.Trim(strings.TrimSpace(target), "<>")
			}
		}
	}
	return ""
}

// Capabilities: GitHub has issues and CI, and Outpost uses no forks there.
func (g *gitHub) Capabilities() map[string]Capability {
	return map[string]Capability{
		CapIssues: {Available: true}, CapCI: {Available: true},
		CapForks: {Available: false, Reason: ReasonNoForks},
	}
}

// Guarantee is GuaranteeGitHub.
func (g *gitHub) Guarantee() string { return GuaranteeGitHub }

// Name is the API base URL.
func (g *gitHub) Name() string { return g.spec.HubURL }

// ResolveRef reads the commit of the branch through GET
// /repos/{o}/{r}/commits/{ref}; GitHub answers an unknown ref 422 (or
// 404), which wraps ErrRefNotFound. source is Parley's alone.
func (g *gitHub) ResolveRef(ctx context.Context, _ string, ref string) (string, error) {
	var commit struct {
		SHA string `json:"sha"`
	}
	_, err := g.call.json(ctx, http.MethodGet, g.url("/commits/"+refPath(ref)), nil, nil, &commit)
	var se *StatusError
	if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusUnprocessableEntity) {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	if err != nil {
		return "", err
	}
	if commit.SHA == "" {
		return "", fmt.Errorf("the hub answered no commit for %s", ref)
	}
	return commit.SHA, nil
}

// CIStatus reads every page of the commit's check runs through GET
// /repos/{o}/{r}/commits/{sha}/check-runs, following the Link header's
// rel="next": pending while there is none or one has not completed;
// once all completed, passed when each concluded success, neutral or
// skipped and one success, else failed.
func (g *gitHub) CIStatus(ctx context.Context, ref CIRef) (CIResult, error) {
	next := g.url("/commits/"+url.PathEscape(ref.SHA)+"/check-runs") + "?per_page=100"
	var res CIResult
	completed, success, other := true, false, false
	for next != "" {
		var page struct {
			CheckRuns []struct {
				Name       string  `json:"name"`
				Status     string  `json:"status"`
				Conclusion *string `json:"conclusion"`
			} `json:"check_runs"`
		}
		a, err := g.call.json(ctx, http.MethodGet, next, nil, nil, &page)
		if err != nil {
			return CIResult{}, err
		}
		for _, run := range page.CheckRuns {
			conclusion := ""
			if run.Conclusion != nil {
				conclusion = *run.Conclusion
			}
			res.Checks = append(res.Checks, CICheck{Name: run.Name, Conclusion: conclusion})
			switch {
			case run.Status != "completed":
				completed = false
			case conclusion == "success":
				success = true
			case conclusion != "neutral" && conclusion != "skipped":
				other = true
			}
		}
		link := nextLink(a.header.Get("Link"))
		if link != "" && !strings.HasPrefix(link, g.base+"/") {
			return CIResult{}, fmt.Errorf("the hub's next page %s is not under %s", link, g.base)
		}
		next = link
	}
	switch {
	case len(res.Checks) == 0 || !completed:
		res.State = CIPending
	case success && !other:
		res.State = CIPassed
	default:
		res.State = CIFailed
	}
	return res, nil
}

// ChangeVersion answers nil: a pull request has no versions.
func (g *gitHub) ChangeVersion(context.Context, int, string) (*int, error) { return nil, nil }

// markReadyMutation marks the pull request of the node id $id ready for
// review.
const markReadyMutation = "mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft}}}"

// graphQLURL is where GitHub takes GraphQL: <API base>/graphql, or, on
// GitHub Enterprise, whose REST API base ends in /api/v3, <host>/api/graphql.
func (g *gitHub) graphQLURL() string {
	if host, ok := strings.CutSuffix(g.base, "/api/v3"); ok {
		return host + "/api/graphql"
	}
	return g.base + "/graphql"
}

// MarkReady marks the draft pull request of c.NodeID ready for review
// through GraphQL. GitHub answers a mutation it refuses with status 200
// and an errors array: that is a failure with the first error's message.
func (g *gitHub) MarkReady(ctx context.Context, c Change) error {
	var answer struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_, err := g.call.json(ctx, http.MethodPost, g.graphQLURL(), map[string]any{
		"query": markReadyMutation, "variables": map[string]string{"id": c.NodeID},
	}, nil, &answer)
	if err != nil {
		return err
	}
	if len(answer.Errors) > 0 {
		msg := oneLine(answer.Errors[0].Message)
		if msg == "" {
			msg = "the mutation failed"
		}
		return errors.New(msg)
	}
	return nil
}

// statusStates are the commit status states of a check's states.
var statusStates = map[string]string{CheckPending: "pending", CheckPassed: "success", CheckFailed: "failure"}

// ReportCheck creates a commit status of c.SHA whose context is the
// check's name and whose description is the summary's last
// MaxStatusDescription characters: GitHub refuses a longer one.
func (g *gitHub) ReportCheck(ctx context.Context, c Check) error {
	state, ok := statusStates[c.Status]
	if !ok {
		return fmt.Errorf("no commit status state for the check state %q", c.Status)
	}
	_, err := g.call.json(ctx, http.MethodPost, g.url("/statuses/"+url.PathEscape(c.SHA)), map[string]string{
		"state": state, "context": c.Name, "description": lastRunes(c.Summary, MaxStatusDescription),
	}, nil, nil)
	return err
}

// Revert answers ErrRevertHere: Outpost makes the revert commit itself.
func (g *gitHub) Revert(context.Context, int) (Change, error) { return Change{}, ErrRevertHere }

// PushDefault answers PushNotNeeded: the repository is origin.
func (*gitHub) PushDefault(context.Context, string) (string, error) { return PushNotNeeded, nil }
