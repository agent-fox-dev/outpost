package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
)

// implement is the fake af-impl: it takes the next entry of the queue in
// HOME, waiting for one while the queue is used up, and reports its
// outcome.
func implement() string {
	entry, err := nextAfImpl()
	if err != nil {
		return "af-impl: " + err.Error()
	}
	time.Sleep(time.Duration(entry.Sleep * float64(time.Second)))
	outcome := entry.Outcome
	if outcome == "" {
		outcome = "complete"
	}
	return "af-impl: " + outcome
}

// nextAfImpl takes the next entry of the fake implementer's queue,
// counting the entries taken in a file beside it, and waits up to
// agenttest.AfImplWait for one when the queue is used up.
func nextAfImpl() (agenttest.AfImpl, error) {
	path := filepath.Join(home(), agenttest.AfImplFile)
	deadline := time.Now().Add(agenttest.AfImplWait)
	for {
		var entries []agenttest.AfImpl
		if data, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(data, &entries); err != nil {
				return agenttest.AfImpl{}, fmt.Errorf("the queue is not JSON: %w", err)
			}
		}
		used := 0
		if data, err := os.ReadFile(path + ".used"); err == nil {
			fmt.Sscan(strings.TrimSpace(string(data)), &used)
		}
		if used < len(entries) {
			if err := os.WriteFile(path+".used", []byte(fmt.Sprint(used+1)), 0o644); err != nil {
				return agenttest.AfImpl{}, err
			}
			return entries[used], nil
		}
		if time.Now().After(deadline) {
			return agenttest.AfImpl{}, fmt.Errorf("no entry in %s", agenttest.AfImplFile)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
