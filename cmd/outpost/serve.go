package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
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
	var adminEmail, teamName, engineSocket string
	cmd := &cobra.Command{
		Use:         "serve",
		Short:       "Start the Outpost server",
		Annotations: map[string]string{"auth": "none"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng := localEngine()
			if eng == nil {
				eng = engine.NewPodman(engine.ResolveSocket(engineSocket, os.Getenv))
			}
			s, err := server.New(cmd.Context(), server.Options{
				AdminEmail: firstSet(adminEmail, os.Getenv("OUTPOST_ADMIN_EMAIL")),
				TeamName:   firstSet(teamName, os.Getenv("OUTPOST_TEAM_NAME"), "team"),
				Stdout:     cmd.OutOrStdout(),
				Engine:     eng,
			})
			if err != nil {
				return err
			}
			go pingEngine(eng)
			return s.Start()
		},
	}
	cmd.Flags().StringVar(&adminEmail, "admin-email", "", "bootstrap admin email, required on the first start (env OUTPOST_ADMIN_EMAIL)")
	cmd.Flags().StringVar(&teamName, "team-name", "", "name of the team created on the first start (env OUTPOST_TEAM_NAME, default \"team\")")
	cmd.Flags().StringVar(&engineSocket, "engine-socket", "", "the container engine's socket, unix:///path or tcp://host:port (env OUTPOST_ENGINE_SOCKET, else CONTAINER_HOST, default "+engine.DefaultSocket+")")
	return cmd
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
