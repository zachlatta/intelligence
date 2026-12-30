package runner

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"time"
)

// paseoCheckEvery is how often keepPaseo looks for the daemon. Its supervisor brings a daemon that died back
// within seconds by itself, so keepPaseo acts only after paseoMissed checks in a row.
const (
	paseoCheckEvery = 10 * time.Second
	paseoMissed     = 3
)

// keepPaseo starts the run's Paseo daemon in home again when nothing answers there any longer, until ctx ends. When
// the daemon's supervisor is killed, as when the container's memory runs out, the daemon and every agent end
// with it, and nothing brought them back: the run could only be canceled and its work done again. Its agents are saved
// in home, so the next message to one has it go on.
func (c *Config) keepPaseo(ctx context.Context, home string, env []string) {
	every := c.PaseoCheckEvery
	if every <= 0 {
		every = paseoCheckEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	missed := 0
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
		c.logf("the Paseo daemon is gone: starting it again")
		if err := c.servePaseo(ctx, home, env); err != nil {
			c.logf("starting the Paseo daemon again: %v", err)
		}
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
	return writeFileAtomic(filepath.Join(c.IO, PaseoCredName), []byte(cred), 0o600)
}
