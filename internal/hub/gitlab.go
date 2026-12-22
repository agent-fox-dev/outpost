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

	mu       sync.Mutex
	cloneURL string // the project's http_url_to_repo, once Reachable read it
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
// joined by "; "; else error_description; else error; else the body's
// first maxMessage bytes trimmed of space.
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
	if len(body) > maxMessage {
		body = body[:maxMessage]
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

// Reachable reads the project, and refuses one whose http_url_to_repo is
// not the clone URL derived from the hub URL: every package that opens the
// hub clones from that.
func (g *GitLab) Reachable(ctx context.Context) error {
	p, err := g.readProject(ctx)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.cloneURL = p.HTTPURLToRepo
	g.mu.Unlock()
	if want := g.CloneURL(); p.HTTPURLToRepo != want {
		return fmt.Errorf("GitLab clone URL %s differs from %s; set hub_url to the instance's /api/v4", p.HTTPURLToRepo, want)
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
