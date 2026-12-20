// Package mcp serves the Model Context Protocol at POST /api/v1/mcp. Each
// tool stands for one REST operation: a call runs that request through the
// server's own router with the caller's credential, so a tool can do
// exactly what the credential can do through the API and nothing more.
package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// The types a tool's property may declare.
const (
	Integer = "integer"
	String  = "string"
	Boolean = "boolean"
	// Strings is an array of strings.
	Strings = "array of strings"
)

// MsgDecisions refuses a tool on a decision route: decisions are answered
// by people.
const MsgDecisions = "decisions are answered by people, not through MCP"

// MsgAnswers refuses a tool on any answer route: requests and decisions
// are answered by people.
const MsgAnswers = "answers come from people, not through MCP"

// Property is one argument of a tool.
type Property struct {
	Type        string
	Description string
	Required    bool
}

// Object is the JSON Schema object of the properties: each property's
// type, its description, and the names required, sorted.
func Object(props map[string]Property) map[string]any {
	properties := map[string]any{}
	required := []string{}
	for name, p := range props {
		s := map[string]any{"type": p.Type}
		if p.Type == Strings {
			s = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		}
		if p.Description != "" {
			s["description"] = p.Description
		}
		properties[name] = s
		if p.Required {
			required = append(required, name)
		}
	}
	slices.Sort(required)
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

// Tool is one tool: its name, description and input schema, and the REST
// operation it runs, Method and Path, a template relative to /api/v1 whose
// {name} segments the arguments of those names fill.
type Tool struct {
	Name        string
	Description string
	// InputSchema is a JSON Schema object whose properties each declare
	// type integer, string or boolean, or an array of strings.
	InputSchema map[string]any
	Method      string
	Path        string
	// Build makes the request's path, query and body from the arguments;
	// nil fills Path's segments and sends the other arguments as the
	// query of a GET or DELETE, else as the JSON body (none when there
	// are none).
	Build func(args map[string]any) (path string, query url.Values, body map[string]any)
}

// schema is the part of an input schema the arguments are checked against.
type schema struct {
	Required   []string `json:"required"`
	Properties map[string]struct {
		Type  string `json:"type"`
		Items *struct {
			Type string `json:"type"`
		} `json:"items"`
	} `json:"properties"`
}

type entry struct {
	tool   Tool
	schema schema
}

// Registry holds tools by name.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]entry
}

// NewRegistry is an empty registry.
func NewRegistry() *Registry { return &Registry{tools: map[string]entry{}} }

// Default is the registry the server serves. Packages register their
// tools into it from init, through MustRegister.
var Default = NewRegistry()

// Register adds the tool. A path with a segment decisions is refused with
// MsgDecisions, and a name already registered with "tool <name> exists".
func (r *Registry) Register(t Tool) error {
	if slices.Contains(strings.Split(t.Path, "/"), "decisions") {
		return errors.New(MsgDecisions)
	}
	if strings.HasSuffix(t.Path, "/answer") {
		return errors.New(MsgAnswers)
	}
	raw, err := json.Marshal(t.InputSchema)
	if err != nil {
		return fmt.Errorf("tool %s: input schema: %w", t.Name, err)
	}
	var s schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("tool %s: input schema: %w", t.Name, err)
	}
	if t.Build == nil {
		t.Build = fromTemplate(t.Method, t.Path)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tools[t.Name]; ok {
		return fmt.Errorf("tool %s exists", t.Name)
	}
	r.tools[t.Name] = entry{tool: t, schema: s}
	return nil
}

// MustRegister registers the tool into Default and panics when it is
// refused, so that a binary with a refused tool does not start.
func MustRegister(t Tool) {
	if err := Default.Register(t); err != nil {
		panic(err)
	}
}

// Tools answers the registered tools, sorted by name.
func (r *Registry) Tools() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.tools))
	for _, e := range r.tools {
		out = append(out, e.tool)
	}
	slices.SortFunc(out, func(a, b Tool) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (r *Registry) lookup(name string) (entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.tools[name]
	return e, ok
}

// check checks the arguments against the schema: the required names, then
// each property's type, in name order.
func (s schema) check(args map[string]any) error {
	for _, name := range s.Required {
		if _, ok := args[name]; !ok {
			return fmt.Errorf("missing argument %s", name)
		}
	}
	names := make([]string, 0, len(args))
	for name := range args {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		p, ok := s.Properties[name]
		if !ok {
			continue
		}
		v := args[name]
		switch {
		case p.Type == Integer:
			n, ok := v.(json.Number)
			if _, err := n.Int64(); !ok || err != nil {
				return fmt.Errorf("argument %s must be an integer", name)
			}
		case p.Type == String:
			if _, ok := v.(string); !ok {
				return fmt.Errorf("argument %s must be a string", name)
			}
		case p.Type == Boolean:
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("argument %s must be a boolean", name)
			}
		case p.Type == "array" && p.Items != nil && p.Items.Type == String:
			list, ok := v.([]any)
			for _, item := range list {
				if _, isString := item.(string); !isString {
					ok = false
				}
			}
			if !ok {
				return fmt.Errorf("argument %s must be an array of strings", name)
			}
		}
	}
	return nil
}

// fromTemplate builds requests of the method on the path template.
func fromTemplate(method, path string) func(map[string]any) (string, url.Values, map[string]any) {
	return func(args map[string]any) (string, url.Values, map[string]any) {
		segments := strings.Split(path, "/")
		used := map[string]bool{}
		for i, seg := range segments {
			if name, ok := strings.CutPrefix(seg, "{"); ok && strings.HasSuffix(name, "}") {
				name = strings.TrimSuffix(name, "}")
				segments[i] = url.PathEscape(fmt.Sprint(args[name]))
				used[name] = true
			}
		}
		rest := map[string]any{}
		for name, v := range args {
			if !used[name] {
				rest[name] = v
			}
		}
		if method == http.MethodGet || method == http.MethodDelete {
			q := url.Values{}
			for name, v := range rest {
				q.Set(name, fmt.Sprint(v))
			}
			return strings.Join(segments, "/"), q, nil
		}
		if len(rest) == 0 {
			rest = nil
		}
		return strings.Join(segments, "/"), nil, rest
	}
}
