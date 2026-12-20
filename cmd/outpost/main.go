// Command outpost is the Outpost server (`outpost serve`) and its CLI.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/server"
)

func main() {
	root := cli.NewRootCommand()
	root.AddCommand(newServeCmd())
	// SIGINT and SIGTERM cancel the command's context: a command that
	// follows a stream ends cleanly. The server handles them itself too.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := exitCode(root.ExecuteContext(ctx))
	stop()
	os.Exit(code)
}

// exitCode reports err and returns the process's exit code: a start failure
// of `outpost serve` is its message alone on stderr and exit code 1; every
// other error keeps apikit's output and exit codes.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *cli.ExitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	var startErr *server.StartError
	if errors.As(err, &startErr) {
		fmt.Fprintln(os.Stderr, startErr.Error())
		return 1
	}
	apikit.CLIPrintError(err)
	return apikit.CLIExitCode(err)
}
