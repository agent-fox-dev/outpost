package engine_test

import (
	"testing"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

func TestResolveSocket(t *testing.T) {
	const (
		u1 = "unix:///tmp/flag/podman.sock"
		u2 = "unix:///tmp/outpost/podman.sock"
		u3 = "tcp://127.0.0.1:8888"
	)
	cases := []struct {
		name string
		flag string
		env  map[string]string
		want string
	}{
		{"the flag wins over the environment", u1, map[string]string{"OUTPOST_ENGINE_SOCKET": u2, "CONTAINER_HOST": u3}, u1},
		{"OUTPOST_ENGINE_SOCKET wins over CONTAINER_HOST", "", map[string]string{"OUTPOST_ENGINE_SOCKET": u2, "CONTAINER_HOST": u3}, u2},
		{"CONTAINER_HOST alone", "", map[string]string{"CONTAINER_HOST": u3}, u3},
		{"nothing set", "", nil, "unix:///run/podman/podman.sock"},
		{"empty values count as unset", "", map[string]string{"OUTPOST_ENGINE_SOCKET": "", "CONTAINER_HOST": ""}, "unix:///run/podman/podman.sock"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			if got := engine.ResolveSocket(tc.flag, getenv); got != tc.want {
				t.Fatalf("ResolveSocket(%q, env %v) = %q, want %q", tc.flag, tc.env, got, tc.want)
			}
		})
	}
}
