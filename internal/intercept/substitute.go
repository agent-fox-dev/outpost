package intercept

import (
	"encoding/base64"
	"net/http"
	"strings"
)

// Prefix begins every placeholder: outpost:credential:<NAME>.
const Prefix = "outpost:credential:"

// Placeholder is the placeholder of the variable name.
func Placeholder(name string) string { return Prefix + name }

// RefusedError refuses a placeholder that may not be sent to the host: a
// credential bound elsewhere, or one the task does not have.
type RefusedError struct{ Name, Host string }

func (e *RefusedError) Error() string { return "credential " + e.Name + " is not for " + e.Host }

// Substitute replaces, in h, the placeholders of the credentials bound to
// host (the CONNECT's target) with the values lookup gives. It reads every
// header some binding reads a credential from: in Authorization, the whole
// credential of the Bearer or token scheme and the whole password of Basic
// (encoded again); in the others, the whole value. A placeholder there of
// a credential not bound to host in that header, or one lookup does not
// give, refuses the request with a *RefusedError and changes nothing. A
// placeholder anywhere else, or inside a longer value, is left as it is.
func Substitute(h http.Header, host string, b Bindings, lookup func(name string) (string, bool)) error {
	type change struct {
		header string
		i      int
		value  string
	}
	var changes []change
	for _, header := range b.every {
		for i, v := range h.Values(header) {
			name, rebuild, ok := placeholderIn(header, v)
			if !ok {
				continue
			}
			value, given := "", false
			if b.at(name, host, header) {
				value, given = lookup(name)
			}
			if !given {
				return &RefusedError{Name: name, Host: strings.ToLower(host)}
			}
			changes = append(changes, change{header, i, rebuild(value)})
		}
	}
	for _, c := range changes {
		h[http.CanonicalHeaderKey(c.header)][c.i] = c.value
	}
	return nil
}

// placeholderIn finds the placeholder that is the whole credential of the
// header's value v, and answers its name and the value with the
// credential put in its place.
func placeholderIn(header, v string) (string, func(string) string, bool) {
	if header != authorization {
		name, ok := strings.CutPrefix(v, Prefix)
		return name, func(value string) string { return value }, ok && name != ""
	}
	scheme, cred, ok := strings.Cut(v, " ")
	if !ok {
		return "", nil, false
	}
	switch strings.ToLower(scheme) {
	case "bearer", "token":
		name, ok := strings.CutPrefix(cred, Prefix)
		return name, func(value string) string { return scheme + " " + value }, ok && name != ""
	case "basic":
		decoded, err := base64.StdEncoding.DecodeString(cred)
		if err != nil {
			return "", nil, false
		}
		user, password, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return "", nil, false
		}
		name, ok := strings.CutPrefix(password, Prefix)
		return name, func(value string) string {
			return scheme + " " + base64.StdEncoding.EncodeToString([]byte(user+":"+value))
		}, ok && name != ""
	}
	return "", nil, false
}
