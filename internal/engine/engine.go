// Package engine runs one-shot containers on a container engine: Outpost's
// health checks clone a repository into a volume in one container and run
// the health command on it in another.
package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrUnreachable is wrapped by every error of an engine that does not
// answer. Such an error reads "container engine unreachable: <reason>".
var ErrUnreachable = errors.New("container engine unreachable")

// unreachable is an error wrapping ErrUnreachable with the reason.
func unreachable(reason string) error {
	return fmt.Errorf("%w: %s", ErrUnreachable, reason)
}

// Unreachable returns an error wrapping ErrUnreachable whose text is
// "container engine unreachable: <reason>", for engines outside this
// package.
func Unreachable(reason string) error { return unreachable(reason) }

// OutputLines is how many of a run's last lines of output Result keeps.
const OutputLines = 200

// Engine runs containers to completion.
type Engine interface {
	// Ping checks that the engine answers.
	Ping(ctx context.Context) error
	// CreateVolume creates the named volume.
	CreateVolume(ctx context.Context, name string) error
	// RemoveVolume removes the named volume.
	RemoveVolume(ctx context.Context, name string) error
	// Run pulls the image when the engine lacks it, runs one container to
	// completion or until spec.Timeout, and removes it.
	Run(ctx context.Context, spec RunSpec) (Result, error)
}

// RunSpec is one container to run.
type RunSpec struct {
	// Image is the image reference the container runs.
	Image string
	// Cmd is the command line, run without a shell unless it names one.
	Cmd []string
	// Env is the container's environment.
	Env map[string]string
	// Volumes maps a volume's name to the path it is mounted at.
	Volumes map[string]string
	// Workdir is the working directory; empty keeps the image's.
	Workdir string
	// Timeout ends the run when it passes; zero means no limit.
	Timeout time.Duration
	// CPUs limits the container's processors; zero means no limit.
	CPUs float64
	// MemoryMB limits the container's memory in MiB; zero means no limit.
	MemoryMB int
}

// Result is the outcome of a run.
type Result struct {
	// ExitCode is the command's exit code; it means nothing when TimedOut.
	ExitCode int
	// Output is the last OutputLines lines of the run's standard output and
	// standard error, interleaved as written.
	Output string
	// TimedOut is true when the run was stopped at its Timeout.
	TimedOut bool
}

// LastLines returns the last n lines of s; a final line break does not
// count as the start of a line.
func LastLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	trimmed := strings.TrimSuffix(s, "\n")
	count := 0
	for i := len(trimmed) - 1; i >= 0; i-- {
		if trimmed[i] == '\n' {
			count++
			if count == n {
				return s[i+1:]
			}
		}
	}
	return s
}

// DefaultSocket is the engine socket used when no flag or environment
// variable names one.
const DefaultSocket = "unix:///run/podman/podman.sock"

// ResolveSocket returns the engine socket to use: the flag, else
// OUTPOST_ENGINE_SOCKET, else CONTAINER_HOST, else DefaultSocket. An empty
// value counts as unset.
func ResolveSocket(flag string, getenv func(string) string) string {
	for _, v := range []string{flag, getenv("OUTPOST_ENGINE_SOCKET"), getenv("CONTAINER_HOST")} {
		if v != "" {
			return v
		}
	}
	return DefaultSocket
}

// Unavailable is the engine of a server given none: every call returns an
// error wrapping ErrUnreachable, "no container engine configured".
var Unavailable Engine = unavailable{}

type unavailable struct{}

func errNone() error { return unreachable("no container engine configured") }

func (unavailable) Ping(context.Context) error                 { return errNone() }
func (unavailable) CreateVolume(context.Context, string) error { return errNone() }
func (unavailable) RemoveVolume(context.Context, string) error { return errNone() }
func (unavailable) Run(context.Context, RunSpec) (Result, error) {
	return Result{}, errNone()
}
