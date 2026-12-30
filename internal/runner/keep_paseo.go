package runner

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"time"
)

// paseoCheckEvery is how often keepPaseo looks for the daemon. Its supervisor brings a daemon that died back
// within seconds by itself, so keepPaseo acts only after paseoMissed checks in a row.
const (
	paseoCheckEvery = 10 * time.Second
	paseoMissed     = 3
	// paseoAnswerWithin is how long the daemon has to take connections once it said where.
	paseoAnswerWithin = 30 * time.Second
	// maxPaseoRestarts is how often within paseoRestartsIn it starts the daemon again: one that ends more often than that
	// has too little memory for what the run does, and would only use up more.
	maxPaseoRestarts = 5
	paseoRestartsIn  = time.Hour
)

// keepPaseo starts the run's Paseo daemon in home again when nothing answers there any longer, until ctx ends. When
// the daemon's supervisor is killed, as when the container's memory runs out, the daemon and every agent end
// with it, and nothing brought them back: the run could only be canceled and its work done again. Its agents are saved
// in home, so the next message to one has it go on. st, the runner's status, says how often, and that it gave up: the host
// tells the server (usageReport).
func (c *Config) keepPaseo(ctx context.Context, home string, env []string, st *Status) {
	every := c.PaseoCheckEvery
	if every <= 0 {
		every = paseoCheckEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	missed := 0
	var starts []time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if paseoAnswers(ctx, home) {
			missed = 0
			continue
		}
		if missed++; missed < paseoMissed || ctx.Err() != nil {
			continue
		}
		missed = 0
		starts = slices.DeleteFunc(starts, func(at time.Time) bool { return c.now().Sub(at) >= paseoRestartsIn })
		if len(starts) >= maxPaseoRestarts {
			c.logf("the Paseo daemon is gone, after %d new starts within %s: it is not started again", len(starts), paseoRestartsIn)
			st.DaemonGone = true
			c.report(*st)
			return
		}
		starts = append(starts, c.now())
		c.logf("the Paseo daemon is gone: starting it again")
		if err := c.servePaseo(ctx, home, env); err != nil {
			c.logf("starting the Paseo daemon again: %v", err)
			continue
		}
		st.DaemonRestarts++
		c.report(*st)
	}
}

// paseoAnswers says whether a daemon in home takes a connection.
func paseoAnswers(ctx context.Context, home string) bool {
	network, addr, err := paseoUpstream(home)
	if err != nil {
		return false
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// servePaseo starts the daemon in home and leaves the host what it needs to reach it.
func (c *Config) servePaseo(ctx context.Context, home string, env []string) error {
	if err := c.startPaseo(ctx, home, env); err != nil {
		return fmt.Errorf("starting the Paseo daemon: %w", err)
	}
	cred, err := waitPaseo(ctx, home, 2*time.Minute)
	if err != nil {
		return fmt.Errorf("the Paseo daemon published neither an owner socket nor a local credential: %w", err)
	}
	// On a busy host it can say where it listens a moment before it takes a connection.
	for deadline := time.Now().Add(paseoAnswerWithin); !paseoAnswers(ctx, home); {
		if time.Now().After(deadline) {
			return fmt.Errorf("the Paseo daemon took no connection within %s", paseoAnswerWithin)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return writeFileAtomic(filepath.Join(c.IO, PaseoCredName), []byte(cred), 0o600)
}
