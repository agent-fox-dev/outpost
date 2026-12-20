package guard

import "strings"

// MatchHost reports whether host is allowed: it equals an allowed name,
// ignoring case, or ends with .<domain> for an allowed *.<domain>.
func MatchHost(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		a = strings.ToLower(a)
		if domain, ok := strings.CutPrefix(a, "*."); ok {
			if strings.HasSuffix(host, "."+domain) {
				return true
			}
		} else if host == a {
			return true
		}
	}
	return false
}
