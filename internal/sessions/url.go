package sessions

import "fmt"

// URL is the URL sessions reach the server at: the flag --session-url,
// else OUTPOST_SESSION_URL, else the host as Podman names it from inside a
// container, on the port the server's listener bound.
func URL(flag string, getenv func(string) string, port int) string {
	if flag != "" {
		return flag
	}
	if v := getenv("OUTPOST_SESSION_URL"); v != "" {
		return v
	}
	return fmt.Sprintf("http://host.containers.internal:%d", port)
}
