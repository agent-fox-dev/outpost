//go:build !e2e_local

package main

import (
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/server"
)

// localEngine returns no engine: the binary every build ships runs
// containers on Podman.
func localEngine() engine.Engine { return nil }

// testOptions changes nothing: the binary every build ships keeps the
// task rules' own timers.
func testOptions(*server.Options) {}
