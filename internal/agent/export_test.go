package agent

import "time"

// SetLingerTimeout sets how long a Codex turn waits for the last turn's
// exec to end before it kills it, until the test ends.
func SetLingerTimeout(d time.Duration) (restore func()) {
	old := lingerTimeout
	lingerTimeout = d
	return func() { lingerTimeout = old }
}
