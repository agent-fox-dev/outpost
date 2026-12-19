package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/agent-fox-dev/outpost/internal/server"
)

// newServeCmd returns `outpost serve`, which starts the server. It carries
// the annotation auth=none so that apikit's credential resolution, which
// every client command runs, does not run for it.
func newServeCmd() *cobra.Command {
	var adminEmail, teamName string
	cmd := &cobra.Command{
		Use:         "serve",
		Short:       "Start the Outpost server",
		Annotations: map[string]string{"auth": "none"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := server.New(cmd.Context(), server.Options{
				AdminEmail: firstSet(adminEmail, os.Getenv("OUTPOST_ADMIN_EMAIL")),
				TeamName:   firstSet(teamName, os.Getenv("OUTPOST_TEAM_NAME"), "team"),
				Stdout:     cmd.OutOrStdout(),
			})
			if err != nil {
				return err
			}
			return s.Start()
		},
	}
	cmd.Flags().StringVar(&adminEmail, "admin-email", "", "bootstrap admin email, required on the first start (env OUTPOST_ADMIN_EMAIL)")
	cmd.Flags().StringVar(&teamName, "team-name", "", "name of the team created on the first start (env OUTPOST_TEAM_NAME, default \"team\")")
	return cmd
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
