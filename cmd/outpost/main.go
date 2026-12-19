// Command outpost is the Outpost server (`outpost serve`) and its CLI.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/cli"
	"github.com/agent-fox-dev/outpost/internal/server"
)

func main() {
	root := cli.NewRootCommand()
	root.AddCommand(newServeCmd())
	os.Exit(exitCode(root.Execute()))
}

// exitCode reports err and returns the process's exit code: a start failure
// of `outpost serve` is its message alone on stderr and exit code 1; every
// other error keeps apikit's output and exit codes.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var startErr *server.StartError
	if errors.As(err, &startErr) {
		fmt.Fprintln(os.Stderr, startErr.Error())
		return 1
	}
	apikit.CLIPrintError(err)
	return apikit.CLIExitCode(err)
}
