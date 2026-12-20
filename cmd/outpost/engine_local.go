//go:build e2e_local

package main

import (
	"os"
	"path/filepath"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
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
