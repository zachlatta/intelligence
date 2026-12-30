package webtest

import (
	"sync"
	"time"
)

// Clock is a thread-safe controllable wall clock for deterministic time-based tests.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

func NewClock(start time.Time) *Clock {
	return &Clock{t: start}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *Clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func OnlineClock() *Clock {
	return NewClock(time.Now().UTC().Truncate(time.Minute).Add(time.Hour))
}
