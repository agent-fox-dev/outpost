//go:build e2e_local

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/server"
)

// localEngine returns the local test engine, which runs each container's
// command on the host, when OUTPOST_ENGINE=local; otherwise none, and the
// binary runs containers on Podman. Only a binary built with the tag
// e2e_local, as cmd/outpost's tests build theirs, holds it. The
// directories of OUTPOST_LOCAL_ENGINE_PATH, a PATH-style list, go to the
// front of every exec's PATH, so that a test can put a fake agent there;
// with OUTPOST_LOCAL_VOLUME_ROOT set, the volumes are its directories
// named as the volumes.
func localEngine() engine.Engine {
	if os.Getenv("OUTPOST_ENGINE") != "local" {
		return nil
	}
	var opts []enginetest.Option
	if root := os.Getenv("OUTPOST_LOCAL_VOLUME_ROOT"); root != "" {
		opts = append(opts, enginetest.WithVolumeRoot(root))
	}
	local := enginetest.New(opts...)
	if v := os.Getenv("OUTPOST_LOCAL_ENGINE_PATH"); v != "" {
		local.PathDirs(filepath.SplitList(v)...)
	}
	return local
}

// testOptions sets the server's timers of the task rules from the
// environment, so that the end-to-end tests run them fast:
// OUTPOST_IDLE_SCALE (a decimal multiplying the idle timeout, the 15
// minutes without a client and the 60 minutes of a CI wait),
// OUTPOST_SLEEP_CHECK_EVERY, OUTPOST_CHECKIN_TICK, OUTPOST_CI_POLL_EVERY
// OUTPOST_ITEM_TICK and OUTPOST_ISSUE_TICK (Go durations). A value that does not parse is
// left out.
func testOptions(o *server.Options) {
	if v, err := strconv.ParseFloat(os.Getenv("OUTPOST_IDLE_SCALE"), 64); err == nil && v > 0 {
		o.IdleScale = v
	}
	for name, field := range map[string]*time.Duration{
		"OUTPOST_SLEEP_CHECK_EVERY": &o.SleepCheckEvery,
		"OUTPOST_CHECKIN_TICK":      &o.CheckinTick,
		"OUTPOST_CI_POLL_EVERY":     &o.CIPollEvery,
		"OUTPOST_ITEM_TICK":         &o.ItemTick,
		"OUTPOST_ISSUE_TICK":        &o.IssueTick,
	} {
		if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d > 0 {
			*field = d
		}
	}
}
