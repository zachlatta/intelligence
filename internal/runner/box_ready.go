package runner

import (
	"context"
	"errors"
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
				return errors.New("personal guest startup failed")
			}
		}
		if running, err := h.m.cfg.Engine.Running(ctx, p.r.st.Container); err != nil || !running {
			return errors.New("personal guest exited before readiness")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
