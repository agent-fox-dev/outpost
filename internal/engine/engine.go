// Package engine runs containers on a container engine: one-shot runs, as
// Outpost's health checks clone a repository into a volume in one container
// and run the health command on it in another, and long-lived containers
// whose main process only waits, in which a task's scripts and agent run as
// execs.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// Engine runs containers: to completion with Run, or kept running with
// Start, with commands run in them by Exec.
type Engine interface {
	// Ping checks that the engine answers.
	Ping(ctx context.Context) error
	// CreateVolume creates the named volume.
	CreateVolume(ctx context.Context, name string) error
	// EnsureVolume creates the named volume unless it exists, which it
	// keeps as it is; created tells which.
	EnsureVolume(ctx context.Context, name string) (created bool, err error)
	// RemoveVolume removes the named volume.
	RemoveVolume(ctx context.Context, name string) error
	// Run pulls the image when the engine lacks it, runs one container to
	// completion or until spec.Timeout, and removes it.
	Run(ctx context.Context, spec RunSpec) (Result, error)
	// Start pulls the image when the engine lacks it, failing with the
	// pull's message, and creates and starts the container of spec, whose
	// main process waits forever (sleep infinity). It returns the
	// container's id.
	Start(ctx context.Context, spec ContainerSpec) (id string, err error)
	// Exec starts spec.Cmd in the running container id, in a process group
	// of its own, with its standard streams attached. ctx bounds starting
	// the exec, not the exec itself, which runs until it exits, is killed
	// or its container stops.
	Exec(ctx context.Context, id string, spec ExecSpec) (Proc, error)
	// Stop stops the container id and every exec in it; the container and
	// its volumes remain.
	Stop(ctx context.Context, id string) error
	// Remove removes the container id with force, stopping it first; a
	// container that does not exist is no error. Its volumes remain.
	Remove(ctx context.Context, id string) error
	// Address answers the host:port at which the server reaches port of
	// the running container id.
	Address(ctx context.Context, id string, port int) (string, error)
}

// ContainerSpec is a long-lived container to start.
type ContainerSpec struct {
	// Name is the container's name, unique among the engine's containers.
	Name string
	// Image is the image reference the container runs.
	Image string
	// Volumes maps a volume's name to the path it is mounted at.
	Volumes map[string]string
	// CPUs limits the container's processors; zero means no limit.
	CPUs float64
	// MemoryMB limits the container's memory in MiB; zero means no limit.
	MemoryMB int
	// Network is the network the container joins; empty is the engine's
	// default.
	Network string
}

// ExecSpec is one command to run in a running container.
type ExecSpec struct {
	// Cmd is the command line, run without a shell unless it names one.
	Cmd []string
	// Env is the exec's environment, on top of the image's.
	Env map[string]string
	// Workdir is the working directory; empty keeps the image's.
	Workdir string
	// User is the user to run as, "uid:gid" or a name; empty is the
	// image's user.
	User string
	// MergeStderr sends standard error to Stdout, interleaved as written;
	// Proc.Stderr is then nil.
	MergeStderr bool
	// TTY runs the exec on a terminal, its standard streams all on it:
	// Stdout carries everything it writes, Stderr is nil, and Proc.Resize
	// sets its size.
	TTY bool
}

// Proc is a running exec. The caller reads Stdout and Stderr to their end,
// since an exec whose output nobody reads may block on writing it, and
// closes Stdin when it has no more input.
type Proc interface {
	// Stdin is the exec's standard input.
	Stdin() io.WriteCloser
	// Stdout is the exec's standard output, with standard error when the
	// spec merged it; it ends when the exec does.
	Stdout() io.Reader
	// Stderr is the exec's standard error, nil when merged into Stdout.
	Stderr() io.Reader
	// Wait waits for the exec to end and returns its exit code, 128 plus
	// the signal's number for an exec ended by a signal.
	Wait() (exitCode int, err error)
	// Kill ends the exec's process group.
	Kill() error
	// Resize sets the size of the exec's terminal; an exec without one
	// answers an error.
	Resize(cols, rows int) error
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

func (unavailable) EnsureVolume(context.Context, string) (bool, error)   { return false, errNone() }
func (unavailable) Start(context.Context, ContainerSpec) (string, error) { return "", errNone() }
func (unavailable) Exec(context.Context, string, ExecSpec) (Proc, error) { return nil, errNone() }
func (unavailable) Stop(context.Context, string) error                   { return errNone() }
func (unavailable) Remove(context.Context, string) error                 { return errNone() }
func (unavailable) Address(context.Context, string, int) (string, error) { return "", errNone() }
