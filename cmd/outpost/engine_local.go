//go:build e2e_local

package main

import (
	"os"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

// localEngine returns the local test engine, which runs each container's
// command on the host, when OUTPOST_ENGINE=local; otherwise none, and the
// binary runs containers on Podman. Only a binary built with the tag
// e2e_local, as cmd/outpost's tests build theirs, holds it.
func localEngine() engine.Engine {
	if os.Getenv("OUTPOST_ENGINE") == "local" {
		return enginetest.New()
	}
	return nil
}
