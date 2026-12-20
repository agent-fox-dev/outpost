package servertest

import (
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/server"
)

// Clock is a clock a test moves by hand. It starts at the real time, to
// the millisecond, when made and stands still until Advance or Set moves
// it.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a clock standing at the real time.
func NewClock() *Clock { return &Clock{now: time.Now().UTC().Truncate(time.Millisecond)} }

// Now answers the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock on by d and answers its new time.
func (c *Clock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// WithClock has the server read the time of its task rules (sleep,
// check-ins, CI waits, tickets) from the clock, through Options.Now.
func WithClock(c *Clock) Option {
	return WithOptions(func(o *server.Options) { o.Now = c.Now })
}
