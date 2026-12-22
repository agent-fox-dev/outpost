// Package hub talks to the hubs that hold workspaces' repositories: Parley,
// GitHub, GitLab and plain Git. A Hub answers whether the repository is reachable
// with its credential, whether a branch follows origin, the landing policy
// and its changes, the open issues, and what the hub can and cannot do.
package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The kinds of hub.
const (
	KindParley = "parley"
	KindGitHub = "github"
	KindGit    = "git"
)

// DefaultGitHubURL is a GitHub hub's API base URL when it names none.
const DefaultGitHubURL = "https://api.github.com"

// The capabilities every hub reports.
const (
	CapIssues = "issues"
	CapCI     = "ci"
	CapForks  = "forks"
)

// The reasons of the capabilities a hub lacks.
const (
	ReasonNoForks  = "this hub has no forks; task branches are used"
	ReasonNoIssues = "plain Git has no issues"
	ReasonNoCI     = "plain Git reports no CI"
)

// The guarantee of each kind of hub: who can land a change without
// Outpost's checks.
const (
	GuaranteeParley = "nobody can bypass the policy"
	GuaranteeGitHub = "people with admin rights can bypass it"
	GuaranteeGit    = "anyone with push rights can bypass it"
)

// Checks are Outpost's checks, which a landing policy must require.
var Checks = []string{"outpost-gate", "outpost-review", "outpost-release"}

// DefaultRequirement is the name the policy's default requirement goes by
// in Policy.Missing.
const DefaultRequirement = "default"

// The deadlines of calls to a hub: every call, over HTTP or git, has
// Timeout, but Parley's sync, which has SyncTimeout because Parley gives
// its own fetch of origin two minutes.
const (
	Timeout     = 10 * time.Second
	SyncTimeout = 150 * time.Second
)

// callTimeout and syncTimeout are the deadlines in use; tests shorten them.
var (
	callTimeout = Timeout
	syncTimeout = SyncTimeout
	landTimeout = LandTimeout
	// landPoll is how often a running landing on Parley is read.
	landPoll = time.Second
)

// ErrUnreachable is wrapped by the error of every call to a hub that could
// not connect or did not answer in time.
var ErrUnreachable = errors.New("hub unreachable")

// UnreachableError is a call to a hub that could not connect or did not
// answer in time. Its text is "hub <name> unreachable: <reason>".
type UnreachableError struct {
	// Name is the hub's Name().
	Name   string
	Reason string
}

func (e *UnreachableError) Error() string {
	return "hub " + e.Name + " unreachable: " + e.Reason
}

// Is makes errors.Is(err, ErrUnreachable) hold.
func (e *UnreachableError) Is(target error) bool { return target == ErrUnreachable }

// StatusError is an answer of a hub with an error status. Its text is
// "hub answered <status>: <the hub's error message>".
type StatusError struct {
	Status  int
	Message string
	// Type is the name of the error where the hub gives one (Parley's
	// error_type), "" otherwise.
	Type string
}

func (e *StatusError) Error() string {
	return "hub answered " + strconv.Itoa(e.Status) + ": " + e.Message
}

// ErrCapability is wrapped by the error of a call that needs a capability
// the hub lacks.
var ErrCapability = errors.New("capability unavailable")

// CapabilityError is a call that needs a capability the hub lacks. Its text
// is "capability <name> unavailable: <reason>".
type CapabilityError struct {
	Name   string
	Reason string
}

func (e *CapabilityError) Error() string {
	return "capability " + e.Name + " unavailable: " + e.Reason
}

// Is makes errors.Is(err, ErrCapability) hold.
func (e *CapabilityError) Is(target error) bool { return target == ErrCapability }

// Capability is whether a hub offers a capability, and why not.
type Capability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

// DraftChange is a draft change to open: from the branch Branch, on
// Parley of the workspace SourceWorkspace, to the branch Base, with its
// title and body.
type DraftChange struct {
	SourceWorkspace string
	Branch          string
	Base            string
	Title           string
	Body            string
}

// Change is a change the hub opened: its number, its URL and, on GitHub,
// its node id; a revert change on Parley also gives its version and head.
type Change struct {
	Number     int
	URL        string
	NodeID     string
	HubVersion int
	SHA        string
}

// CapChanges is the capability of draft changes.
const CapChanges = "changes"

// Issue is an open issue of the hub.
type Issue struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	// URL is the issue's web page.
	URL string `json:"url"`
	// Body and State are read by Issue alone.
	Body  string `json:"-"`
	State string `json:"-"`
}

// ErrIssueNotFound is wrapped by Issue's error for an issue the hub does
// not hold, a pull request included.
var ErrIssueNotFound = errors.New("issue not found")

// issueNotFound maps a 404 of the hub to ErrIssueNotFound.
func issueNotFound(number int64, err error) error {
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return fmt.Errorf("issue %d: %w", number, ErrIssueNotFound)
	}
	return err
}

// Requirement is what the policy's default, or a rule, demands of a
// change, as far as Outpost reads it.
type Requirement struct {
	Checks      []string
	FreshChecks bool
	Block       bool
}

// Rule is one rule of a landing policy.
type Rule struct {
	Name    string
	Paths   []string
	Require Requirement
}

// Policy is a hub's landing policy as Outpost reads it: the default
// requirement, the rules in order, and the revision a write must name.
type Policy struct {
	Revision int
	Default  Requirement
	Rules    []Rule
	// ItemsReason is why the hub allows no work items whatever the policy
	// requires: on GitLab a project that does not merge with merge
	// commits; "" on every other hub.
	ItemsReason string
}

// Missing names the requirements that lack one of Outpost's checks: the
// default first, as DefaultRequirement, then each rule that does not
// block, in order. A rule that blocks lets nothing land, so its checks do
// not matter. An empty result means the policy requires the three checks.
func (p Policy) Missing() []string {
	var names []string
	if lacksChecks(p.Default) {
		names = append(names, DefaultRequirement)
	}
	for _, r := range p.Rules {
		if !r.Require.Block && lacksChecks(r.Require) {
			names = append(names, r.Name)
		}
	}
	return names
}

// MissingCheck names the first of Outpost's checks the policy no longer
// requires: of the default first, then of each rule that does not block,
// in order; "" when it requires the three.
func (p Policy) MissingCheck() string {
	reqs := []Requirement{p.Default}
	for _, r := range p.Rules {
		if !r.Require.Block {
			reqs = append(reqs, r.Require)
		}
	}
	for _, req := range reqs {
		for _, c := range Checks {
			if !slices.Contains(req.Checks, c) {
				return c
			}
		}
	}
	return ""
}

func lacksChecks(req Requirement) bool {
	for _, c := range Checks {
		if !slices.Contains(req.Checks, c) {
			return true
		}
	}
	return false
}

// Spec names a workspace's repository on its hub.
type Spec struct {
	// Kind is KindParley, KindGitHub or KindGit.
	Kind string
	// Repo is the repository: a Parley workspace slug, a GitHub
	// owner/name, or a Git clone URL.
	Repo string
	// HubURL is the hub's URL: Parley's base URL, required; GitHub's API
	// base URL, DefaultGitHubURL when empty; unused for Git.
	HubURL string
	// Credential is the token the hub is called with; optional for Git.
	Credential []byte
	// CredentialUser is the user name of Git's HTTP Basic credential;
	// DefaultCredentialUser when empty.
	CredentialUser string
	// DefaultBranch is the branch whose protection a GitHub Policy reads;
	// empty means the repository's default branch.
	DefaultBranch string
}

// Hub is a repository on its hub. Every call to the hub, over HTTP or git,
// runs under Timeout (Parley's sync under SyncTimeout); one that cannot
// connect or does not answer in time returns an *UnreachableError, and an
// error status of the hub a *StatusError.
type Hub interface {
	// Reachable checks that the credential reads the repository.
	Reachable(ctx context.Context) error
	// FollowsOrigin checks that branch exists and follows origin; its
	// error says why not: "branch <b> not found", "<b> diverged from
	// origin" or "<b> has a name conflict on the hub".
	FollowsOrigin(ctx context.Context, branch string) error
	// CloneURL is the URL git clones the repository from; on Parley and
	// GitHub it is known once Reachable succeeded.
	CloneURL() string
	// CloneEnv is the environment that gives git the credential as an
	// http.extraHeader through GIT_CONFIG_COUNT; empty without one.
	CloneEnv() map[string]string
	// Policy reads the landing policy.
	Policy(ctx context.Context) (Policy, error)
	// AdoptPolicy adds Outpost's checks, with fresh_checks, to the policy's
	// default and every rule that does not block, where the hub keeps a
	// policy Outpost may write.
	AdoptPolicy(ctx context.Context) error
	// WriteRule writes the rule first among the policy's rules, replacing
	// one of the same name, where the hub keeps a policy Outpost may write.
	WriteRule(ctx context.Context, rule Rule) error
	// RemoveRule removes the named rule from the policy, where the hub
	// keeps a policy Outpost may write; a rule it does not hold is no
	// error.
	RemoveRule(ctx context.Context, name string) error
	// Issues lists the open issues, pull requests left out, ordered by
	// number.
	Issues(ctx context.Context) ([]Issue, error)
	// Issue reads the issue of the number, its body and state included;
	// one the hub does not hold, or a pull request, wraps
	// ErrIssueNotFound. A hub without issues answers a *CapabilityError.
	Issue(ctx context.Context, number int64) (Issue, error)
	// Capabilities reports CapIssues, CapCI and CapForks.
	Capabilities() map[string]Capability
	// Guarantee is who can land a change without Outpost's checks.
	Guarantee() string
	// Name names the hub in messages: the hub URL on Parley and GitHub,
	// the repository URL on Git.
	Name() string
	// HasBranch reports whether the repository has the branch.
	HasBranch(ctx context.Context, branch string) (bool, error)
	// CreateFork creates the fork name of the repository, or finds the one
	// that exists, and returns its clone URL; ErrNoForks on a hub without
	// forks.
	CreateFork(ctx context.Context, name string) (cloneURL string, err error)
	// OpenDraftChange opens a draft change from a branch to the base
	// branch: a draft change on Parley, from the source workspace (a
	// fork), a draft pull request on GitHub. Plain Git has none and
	// answers a *CapabilityError.
	OpenDraftChange(ctx context.Context, c DraftChange) (Change, error)
	// ResolveRef answers the commit ref, a branch, points at in the
	// repository, or, on Parley with source given, in the workspace source
	// (a task fork); a ref the hub does not know wraps ErrRefNotFound. A
	// hub without CI answers a *CapabilityError.
	ResolveRef(ctx context.Context, source, ref string) (sha string, err error)
	// CIStatus answers the CI result of the commit ref.SHA of the branch
	// ref.Ref: pending until every check completed, then passed or failed,
	// with each check's name and conclusion. A hub without CI answers a
	// *CapabilityError.
	CIStatus(ctx context.Context, ref CIRef) (CIResult, error)
	// ChangeVersion answers the version of the change whose head is the
	// commit sha: on Parley the version the hub gave it, nil when no
	// version of a change has that head; nil on GitHub and Git, whose
	// changes have no versions.
	ChangeVersion(ctx context.Context, change int, sha string) (*int, error)
	// MarkReady marks the draft change c ready for review: on Parley its
	// state becomes open, on GitHub the pull request of c.NodeID is
	// marked ready through GraphQL, which REST cannot do. Git has no
	// changes and does nothing.
	MarkReady(ctx context.Context, c Change) error
	// ReportCheck reports an Outpost check's state on a version: on
	// Parley on the change's version c.HubVersion, on GitHub as a commit
	// status of c.SHA whose context is the check's name and whose
	// description is the summary's last MaxStatusDescription characters.
	// Git has no checks and records nothing.
	ReportCheck(ctx context.Context, c Check) error
	// Sync brings the repository's branch up to date with origin where
	// the hub keeps a copy of it, and answers the result and the
	// branch's head after it: on Parley the sync's result of the branch,
	// on GitHub and Git, which follow nothing, SyncUpToDate.
	Sync(ctx context.Context, branch string) (SyncResult, error)
	// Land merges the change's version into the default branch, as the
	// hub's policy allows: on Parley the change's land, waiting for it
	// under LandTimeout, on GitHub the pull request's merge of exactly
	// l.SHA. Git has no hub to land through and answers ErrLandHere.
	Land(ctx context.Context, l Land) (Landed, error)
	// Revert opens the change that reverts the landing of the landed
	// change: on Parley the hub's revert, answering the revert change
	// with its version and head. GitHub and Git have none and answer
	// ErrRevertHere.
	Revert(ctx context.Context, change int) (Change, error)
	// PushDefault pushes the branch, without force, to origin where the
	// hub keeps a copy of it: on Parley POST /branches/{branch}/push
	// under SyncTimeout, answering its result (pushed, forced or
	// up_to_date); a refusal is its error. GitHub and Git, which are
	// origin, answer PushNotNeeded.
	PushDefault(ctx context.Context, branch string) (string, error)
	// ChangeLanded answers the commit the landing of the change made, ""
	// while it has not landed: Parley's change, GitHub's pull request; on
	// Git, where Outpost merges itself, always "".
	ChangeLanded(ctx context.Context, change int) (string, error)
	// AbandonChange drops a change that has not landed: Parley's abandon,
	// GitHub's pull request closed; Git has no changes and does nothing.
	AbandonChange(ctx context.Context, change int) error
	// CommentIssue comments on the issue of the number. A hub without
	// issues answers a *CapabilityError.
	CommentIssue(ctx context.Context, number int, body string) error
	// CloseIssue closes the issue of the number, commenting first when
	// comment is not "". A hub without issues answers a *CapabilityError.
	CloseIssue(ctx context.Context, number int, comment string) error
}

// PushNotNeeded is PushDefault's result on a hub that is origin.
const PushNotNeeded = "not_needed"

// ErrRevertHere is Revert's error on a hub that reverts nothing: Outpost
// makes the revert commit itself.
var ErrRevertHere = errors.New("the hub does not revert; revert here")

// The results of a sync of a branch.
const (
	SyncCreated     = "created"
	SyncUpToDate    = "up_to_date"
	SyncFastForward = "fast_forward"
	SyncAhead       = "ahead"
	SyncDiverged    = "diverged"
)

// SyncResult is what a sync did to the default branch, one of the Sync
// results or what else the hub answered, and the branch's head after it.
type SyncResult struct {
	Default string
	Tip     string
}

// Land is a version to land: the change and its version on Parley, the
// pull request's number and its head SHA on GitHub, the branch and its
// commit SHA on Git.
type Land struct {
	Change     int
	HubVersion int
	SHA        string
	Branch     string
}

// Landed is a landing: the commit the default branch points at after it.
type Landed struct {
	SHA string
}

// LandTimeout is how long a landing on Parley is waited for, its polls
// included.
const LandTimeout = 75 * time.Second

// ErrConflict is wrapped by Land's error for a version that does not
// merge into the default branch, with the hub's message.
var ErrConflict = errors.New("landing conflicts with the default branch")

// ErrPolicyBlocked is wrapped by Land's error for a landing the hub's
// policy refuses, with the hub's message.
var ErrPolicyBlocked = errors.New("the policy blocks the landing")

// ErrLandHere is Land's error on a hub that lands nothing: Outpost merges
// and pushes the version itself.
var ErrLandHere = errors.New("the hub does not land; merge and push here")

// The states of a check Outpost reports.
const (
	CheckPending = "pending"
	CheckPassed  = "passed"
	CheckFailed  = "failed"
)

// Check is the state of an Outpost check on a version: the change and
// its version on Parley, the version's head, the check's name (one of
// Checks), its state (CheckPending, CheckPassed or CheckFailed) and a
// summary.
type Check struct {
	Change     int
	HubVersion int
	SHA        string
	Name       string
	Status     string
	Summary    string
}

// MaxStatusDescription is the longest description GitHub takes on a
// commit status, in characters.
const MaxStatusDescription = 140

// lastRunes is the last n characters of s, cut on a character boundary.
func lastRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// ErrRefNotFound is wrapped by ResolveRef's error for a ref the hub does
// not know.
var ErrRefNotFound = errors.New("ref not found")

// The states of a CI result.
const (
	CIPending = "pending"
	CIPassed  = "passed"
	CIFailed  = "failed"
)

// CIRef is a commit whose CI is asked: the commit SHA of the branch Ref,
// in the workspace SourceWorkspace on Parley (a task fork; the hub's own
// workspace when empty).
type CIRef struct {
	SourceWorkspace string
	Ref             string
	SHA             string
}

// CIResult is the CI of a commit: its State and its checks.
type CIResult struct {
	State  string
	Checks []CICheck
}

// CICheck is one check of a commit's CI and its conclusion, as the hub
// gives it.
type CICheck struct {
	Name       string
	Conclusion string
}

// refPath escapes each segment of a ref for a URL path, keeping its
// slashes.
func refPath(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// ErrNoForks is CreateFork's error on a hub that has no forks.
var ErrNoForks = errors.New(ReasonNoForks)

// Open returns the hub of spec. It makes no call to the hub.
func Open(spec Spec) (Hub, error) {
	switch spec.Kind {
	case KindParley:
		if spec.HubURL == "" {
			return nil, errors.New("hub_url is required for parley")
		}
		if spec.Repo == "" {
			return nil, errors.New("repo is required")
		}
		return newParley(spec), nil
	case KindGitHub:
		if spec.HubURL == "" {
			spec.HubURL = DefaultGitHubURL
		}
		if owner, name, ok := strings.Cut(spec.Repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("repo %q is not owner/name", spec.Repo)
		}
		return newGitHub(spec), nil
	case KindGit:
		if spec.Repo == "" {
			return nil, errors.New("repo is required")
		}
		return newGit(spec), nil
	case KindGitLab:
		if parts := strings.Split(spec.Repo, "/"); len(parts) < 2 || slices.Contains(parts, "") {
			return nil, fmt.Errorf("repo %q is not group/project", spec.Repo)
		}
		return NewGitLab(spec), nil
	}
	return nil, errors.New("hub must be parley, github, gitlab or git")
}

// basicHeaderEnv is the environment giving git an Authorization: Basic
// header for user and credential as its http.extraHeader.
func basicHeaderEnv(user string, credential []byte) map[string]string {
	if len(credential) == 0 {
		return map[string]string{}
	}
	token := base64.StdEncoding.EncodeToString(append([]byte(user+":"), credential...))
	return map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "http.extraHeader",
		"GIT_CONFIG_VALUE_0": "Authorization: Basic " + token,
	}
}

// httpClient sends every HTTP call to a hub.
var httpClient = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}

// maxBody bounds how much of an answer is read.
const maxBody = 16 << 20

// caller sends a hub's HTTP requests and turns their failures into the
// package's errors.
type caller struct {
	// name is the hub's Name(), for an *UnreachableError.
	name string
	// header is set on every request.
	header http.Header
	// message reads the hub's error message from an error answer's body.
	message func(body []byte) string
	// errorType reads the name of the error from an error answer's body;
	// nil where the hub names none.
	errorType func(body []byte) string
}

// answer is a hub's answer with a status below 400.
type answer struct {
	header http.Header
	body   []byte
}

// do sends one request with body, JSON when not nil, and returns the answer
// when its status is below 400. A request that cannot connect, or that
// ctx's deadline ends, is an *UnreachableError; an error status a
// *StatusError.
func (c caller) do(ctx context.Context, method, url string, body any, header http.Header) (answer, error) {
	// Each call has its own deadline: callTimeout, or the one the caller's
	// withDeadline named (Parley's sync).
	d := callTimeout
	if v, ok := ctx.Value(deadlineKey{}).(time.Duration); ok {
		d = v
	}
	ctx, cancel := withDeadline(ctx, d)
	defer cancel()
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return answer{}, err
	}
	for k, v := range c.header {
		req.Header[k] = v
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return answer{}, c.unreachable(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return answer{}, c.unreachable(ctx, err)
	}
	if resp.StatusCode >= 400 {
		msg := oneLine(c.message(data))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		se := &StatusError{Status: resp.StatusCode, Message: msg}
		if c.errorType != nil {
			se.Type = c.errorType(data)
		}
		return answer{}, se
	}
	return answer{header: resp.Header, body: data}, nil
}

// json sends a request and decodes the answer's JSON body into out.
func (c caller) json(ctx context.Context, method, url string, body any, header http.Header, out any) (answer, error) {
	a, err := c.do(ctx, method, url, body, header)
	if err != nil {
		return a, err
	}
	if out != nil {
		if err := json.Unmarshal(a.body, out); err != nil {
			return a, fmt.Errorf("decoding the answer of %s %s: %w", method, url, err)
		}
	}
	return a, nil
}

// maxMessage bounds the hub's error message Outpost repeats.
const maxMessage = 200

// oneLine is the first line of a hub's error message that is not blank, cut
// to maxMessage bytes: a page of HTML is not an answer to repeat.
func oneLine(msg string) string {
	for line := range strings.Lines(msg) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > maxMessage {
			cut := maxMessage
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut] + "…"
		}
		return line
	}
	return ""
}

// unreachable is the error of a call that got no answer: the deadline that
// ended it, or why it could not connect. A call its caller cancelled is
// not the hub's fault: its error is the context's.
func (c caller) unreachable(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &UnreachableError{Name: c.name, Reason: noAnswer(ctx)}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &UnreachableError{Name: c.name, Reason: err.Error()}
}

type deadlineKey struct{}

// withDeadline is ctx with the deadline d from now, which noAnswer names.
func withDeadline(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(ctx, deadlineKey{}, d), d)
}

// noAnswer is the reason of a call its deadline ended: "no answer within
// <the deadline>".
func noAnswer(ctx context.Context) string {
	if d, ok := ctx.Value(deadlineKey{}).(time.Duration); ok {
		return "no answer within " + d.String()
	}
	return "no answer in time"
}
