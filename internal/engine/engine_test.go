package engine_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

func TestUnavailable_EveryCallIsUnreachable(t *testing.T) {
	ctx := context.Background()
	_, runErr := engine.Unavailable.Run(ctx, engine.RunSpec{Image: "img", Cmd: []string{"true"}})
	_, ensureErr := engine.Unavailable.EnsureVolume(ctx, "v")
	_, startErr := engine.Unavailable.Start(ctx, engine.ContainerSpec{Name: "n", Image: "img"})
	_, execErr := engine.Unavailable.Exec(ctx, "c", engine.ExecSpec{Cmd: []string{"true"}})
	for name, err := range map[string]error{
		"Ping":         engine.Unavailable.Ping(ctx),
		"CreateVolume": engine.Unavailable.CreateVolume(ctx, "v"),
		"EnsureVolume": ensureErr,
		"RemoveVolume": engine.Unavailable.RemoveVolume(ctx, "v"),
		"Run":          runErr,
		"Start":        startErr,
		"Exec":         execErr,
		"Stop":         engine.Unavailable.Stop(ctx, "c"),
		"Remove":       engine.Unavailable.Remove(ctx, "c"),
	} {
		if !errors.Is(err, engine.ErrUnreachable) {
			t.Errorf("%s: %v, want an error wrapping ErrUnreachable", name, err)
			continue
		}
		if got, want := err.Error(), "container engine unreachable: no container engine configured"; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestLastLines(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"", 3, ""},
		{"a\nb\nc\n", 3, "a\nb\nc\n"},
		{"a\nb\nc\nd\n", 3, "b\nc\nd\n"},
		{"a\nb\nc\nd", 2, "c\nd"},
		{"one line", 1, "one line"},
		{"a\nb\n", 0, ""},
	}
	for _, tc := range cases {
		if got := engine.LastLines(tc.in, tc.n); got != tc.want {
			t.Errorf("LastLines(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}
