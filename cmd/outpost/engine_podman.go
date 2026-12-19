//go:build !e2e_local

package main

import "github.com/agent-fox-dev/outpost/internal/engine"

// localEngine returns no engine: the binary every build ships runs
// containers on Podman.
func localEngine() engine.Engine { return nil }
