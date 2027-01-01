package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

// WaitReady waits for the supervised guest and its private daemon to start.
func (h *PersonalHost) WaitReady(ctx context.Context, a boxwire.Assignment) error {
	ctx, cancel := context.WithTimeout(ctx, h.m.cfg.ReadyTimeout)
	defer cancel()
	for {
		p := h.instance(a.ID)
		if p == nil || p.r.st.Generation != a.Generation || p.r.st.personal != a.Session {
			return ErrNoRun
		}
		dir := filepath.Join(p.r.dir, "io")
		st, err := ReadStatus(dir)
		if err == nil {
			switch st.Phase {
			case PhaseReady:
				c, err := dialBoxPaseo(ctx, dir)
				if err != nil {
					return err
				}
				c.Close()
				return nil
			case PhaseFailed:
				return fmt.Errorf("guest startup failed: %w", ErrNoRun)
			}
		}
		if running, err := h.m.cfg.Engine.Running(ctx, p.r.st.Container); err != nil {
			return err
		} else if !running {
			return fmt.Errorf("guest exited before readiness: %w", ErrNoRun)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
