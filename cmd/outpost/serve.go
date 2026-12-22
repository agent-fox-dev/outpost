package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/server"
)

// enginePingTimeout bounds the ping of the container engine at start-up.
const enginePingTimeout = 5 * time.Second

// newServeCmd returns `outpost serve`, which starts the server. It carries
// the annotation auth=none so that apikit's credential resolution, which
// every client command runs, does not run for it.
func newServeCmd() *cobra.Command {
	var adminEmail, teamName, engineSocket, sessionURL, taskNetwork, notifyCommand, egressAddr string
	var taskCPUs float64
	var taskMemoryMB, maxAwake, spawnsPerDay int
	cmd := &cobra.Command{
		Use:         "serve",
		Short:       "Start the Outpost server",
		Annotations: map[string]string{"auth": "none"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := serveOptions(cmd, os.Getenv)
			if err != nil {
				return &server.StartError{Err: err}
			}
			eng := localEngine()
			if eng == nil {
				eng = engine.NewPodman(engine.ResolveSocket(engineSocket, os.Getenv))
			}
			opts.Engine = eng
			testOptions(&opts)
			s, err := server.New(cmd.Context(), opts)
			if err != nil {
				return err
			}
			go pingEngine(eng)
			return s.Start()
		},
	}
	cmd.Flags().StringVar(&sessionURL, "session-url", "", "the URL task sessions reach the server at (env OUTPOST_SESSION_URL, default http://host.containers.internal:<port>)")
	cmd.Flags().StringVar(&adminEmail, "admin-email", "", "bootstrap admin email, required on the first start (env OUTPOST_ADMIN_EMAIL)")
	cmd.Flags().StringVar(&teamName, "team-name", "", "name of the team created on the first start (env OUTPOST_TEAM_NAME, default \"team\")")
	cmd.Flags().Float64Var(&taskCPUs, "task-cpus", 0, "CPUs of each task's container (env OUTPOST_TASK_CPUS, default 2)")
	cmd.Flags().IntVar(&taskMemoryMB, "task-memory-mb", 0, "memory of each task's container in MiB (env OUTPOST_TASK_MEMORY_MB, default 4096)")
	cmd.Flags().IntVar(&maxAwake, "max-awake", 0, "how many tasks may have a running container at once (env OUTPOST_MAX_AWAKE, default 40)")
	cmd.Flags().IntVar(&spawnsPerDay, "spawns-per-day", 0, "how many children the team's tasks may spawn in a UTC day (env OUTPOST_SPAWNS_PER_DAY, default 50)")
	cmd.Flags().StringVar(&notifyCommand, "notify-command", "", "a command run with sh -c for each workspace turning red or held and each decision, the event as JSON on its standard input (env OUTPOST_NOTIFY_COMMAND)")
	cmd.Flags().StringVar(&taskNetwork, "task-network", "", "the container network task containers join, on which the server reaches their services (env OUTPOST_TASK_NETWORK, default outpost)")
	cmd.Flags().StringVar(&egressAddr, "egress-addr", "", "the address of the egress proxy the auto sessions' programs reach the network through (env OUTPOST_EGRESS_ADDR, default "+server.DefaultEgressAddr+")")
	cmd.Flags().StringArray("proxy-gitlab-host", nil, "a self-managed GitLab host the egress proxy gives GITLAB_TOKEN to besides gitlab.com, repeatable (env OUTPOST_PROXY_GITLAB_HOSTS, comma-separated)")
	cmd.Flags().StringVar(&engineSocket, "engine-socket", "", "the container engine's socket, unix:///path or tcp://host:port (env OUTPOST_ENGINE_SOCKET, else CONTAINER_HOST, default "+engine.DefaultSocket+")")
	return cmd
}

// serveOptions builds the server's options from serve's flags, each else
// its environment variable as getenv gives it.
func serveOptions(cmd *cobra.Command, getenv func(string) string) (server.Options, error) {
	flags := cmd.Flags()
	str := func(name string) string { v, _ := flags.GetString(name); return v }
	cpus, _ := flags.GetFloat64("task-cpus")
	memoryMB, _ := flags.GetInt("task-memory-mb")
	maxAwake, _ := flags.GetInt("max-awake")
	limits, err := taskLimits(cmd, cpus, memoryMB, maxAwake, getenv)
	if err != nil {
		return server.Options{}, err
	}
	gitlab, _ := flags.GetStringArray("proxy-gitlab-host")
	if len(gitlab) == 0 {
		gitlab = splitHosts(getenv("OUTPOST_PROXY_GITLAB_HOSTS"))
	}
	return server.Options{
		AdminEmail:       firstSet(str("admin-email"), getenv("OUTPOST_ADMIN_EMAIL")),
		TeamName:         firstSet(str("team-name"), getenv("OUTPOST_TEAM_NAME"), "team"),
		Stdout:           cmd.OutOrStdout(),
		TaskCPUs:         limits.cpus,
		TaskMemoryMB:     limits.memoryMB,
		MaxAwake:         limits.maxAwake,
		SpawnsPerDay:     limits.spawnsPerDay,
		SessionURL:       str("session-url"),
		TaskNetwork:      firstSet(str("task-network"), getenv("OUTPOST_TASK_NETWORK"), "outpost"),
		NotifyCommand:    firstSet(str("notify-command"), getenv("OUTPOST_NOTIFY_COMMAND")),
		EgressAddr:       firstSet(str("egress-addr"), getenv("OUTPOST_EGRESS_ADDR"), server.DefaultEgressAddr),
		ProxyGitLabHosts: gitlab,
	}, nil
}

// splitHosts splits a comma-separated list of hosts, dropping the spaces
// around each and the empty ones.
func splitHosts(list string) []string {
	var hosts []string
	for _, h := range strings.Split(list, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// pingEngine pings the container engine and logs a warning when it does not
// answer. It runs beside the start, which it does not hold: a server whose
// engine is away keeps serving, and only the calls that need the engine
// fail.
func pingEngine(eng engine.Engine) {
	ctx, cancel := context.WithTimeout(context.Background(), enginePingTimeout)
	defer cancel()
	err := eng.Ping(ctx)
	if err == nil {
		return
	}
	// An engine that answers its ping with an error is no engine Outpost
	// can use either.
	if !errors.Is(err, engine.ErrUnreachable) {
		err = engine.Unreachable(err.Error())
	}
	slog.Warn(err.Error())
}

// firstSet returns the first value that is not empty: an empty flag or
// environment variable counts as unset.
func firstSet(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// limits are the task settings `outpost serve` passes to the server; zero
// leaves the server's default.
type limits struct {
	cpus     float64
	memoryMB int
	maxAwake int
	// spawnsPerDay is the team's day limit of spawned children.
	spawnsPerDay int
}

// taskLimits reads the task settings: each flag when given, else its
// environment variable when set, else zero. A value that is not a number
// is an error.
func taskLimits(cmd *cobra.Command, cpus float64, memoryMB, maxAwake int, getenv func(string) string) (limits, error) {
	l := limits{cpus: cpus, memoryMB: memoryMB, maxAwake: maxAwake}
	l.spawnsPerDay, _ = cmd.Flags().GetInt("spawns-per-day")
	if v := getenv("OUTPOST_TASK_CPUS"); v != "" && !cmd.Flags().Changed("task-cpus") {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return l, fmt.Errorf("OUTPOST_TASK_CPUS must be a number, not %q", v)
		}
		l.cpus = f
	}
	for _, s := range []struct {
		flag, env string
		dst       *int
	}{
		{"task-memory-mb", "OUTPOST_TASK_MEMORY_MB", &l.memoryMB},
		{"max-awake", "OUTPOST_MAX_AWAKE", &l.maxAwake},
		{"spawns-per-day", "OUTPOST_SPAWNS_PER_DAY", &l.spawnsPerDay},
	} {
		if v := getenv(s.env); v != "" && !cmd.Flags().Changed(s.flag) {
			n, err := strconv.Atoi(v)
			if err != nil {
				return l, fmt.Errorf("%s must be a whole number, not %q", s.env, v)
			}
			*s.dst = n
		}
	}
	if l.spawnsPerDay < 0 {
		return l, fmt.Errorf("spawns-per-day must be 0 (the default, 50) or more, not %d", l.spawnsPerDay)
	}
	return l, nil
}
