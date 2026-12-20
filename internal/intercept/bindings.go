package intercept

import (
	"net/textproto"
	"slices"
	"strings"
)

// The header a credential is read from besides its own: Authorization,
// whose Bearer and token credential and Basic password are replaced.
const authorization = "Authorization"

// binding is one provider's row of the binding table.
type binding struct {
	hosts  []string
	vars   []string
	places []string
}

// table is the binding table: each provider's hosts, the variables bound
// to them and the headers each variable is read from. The reviewer's two
// variables are bound like the agent's.
var table = []binding{
	{[]string{"api.anthropic.com"},
		[]string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "REVIEWER_ANTHROPIC_API_KEY", "REVIEWER_CLAUDE_CODE_OAUTH_TOKEN"},
		[]string{"X-Api-Key", authorization}},
	{[]string{"api.openai.com", "chatgpt.com"}, []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"}, []string{authorization}},
	{[]string{"generativelanguage.googleapis.com"}, []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}, []string{"X-Goog-Api-Key", authorization}},
	{[]string{"openrouter.ai"}, []string{"OPENROUTER_API_KEY"}, []string{authorization}},
	{[]string{"github.com", "api.github.com", "uploads.github.com"}, []string{"GH_TOKEN", "GITHUB_TOKEN"}, []string{authorization}},
	{[]string{"gitlab.com"}, []string{"GITLAB_TOKEN"}, []string{"Private-Token", authorization}},
}

// Bindings binds each variable to its provider's hosts, port 443, and to
// the headers its provider reads it from.
type Bindings struct {
	hosts  map[string][]string // variable -> hosts
	places map[string][]string // variable -> canonical header names
	bound  map[string]bool     // host -> bound
	every  []string            // every header any variable is read from
}

// NewBindings is the binding table, with GITLAB_TOKEN bound to the hosts
// of self-managed GitLab instances besides gitlab.com.
func NewBindings(gitlabHosts []string) Bindings {
	b := Bindings{hosts: map[string][]string{}, places: map[string][]string{}, bound: map[string]bool{}}
	for _, row := range table {
		hosts := slices.Clone(row.hosts)
		if slices.Contains(row.vars, "GITLAB_TOKEN") {
			hosts = append(hosts, gitlabHosts...)
		}
		for i, h := range hosts {
			hosts[i] = strings.ToLower(strings.TrimSpace(h))
			b.bound[hosts[i]] = true
		}
		for _, v := range row.vars {
			b.hosts[v] = hosts
			b.places[v] = row.places
		}
		for _, p := range row.places {
			if !slices.Contains(b.every, p) {
				b.every = append(b.every, p)
			}
		}
	}
	return b
}

// Bound reports whether a CONNECT to host:port is intercepted: a host some
// variable is bound to, on port 443 only.
func (b Bindings) Bound(host string, port int) bool {
	return port == 443 && b.bound[strings.ToLower(host)]
}

// Places are the headers the variable is read from, in canonical form.
func (b Bindings) Places(name string) []string { return slices.Clone(b.places[name]) }

// Hosts are the hosts the variable is bound to.
func (b Bindings) Hosts(name string) []string { return slices.Clone(b.hosts[name]) }

// at reports whether the variable may be sent to host in header.
func (b Bindings) at(name, host, header string) bool {
	return slices.Contains(b.hosts[name], strings.ToLower(host)) &&
		slices.Contains(b.places[name], textproto.CanonicalMIMEHeaderKey(header))
}
