package grimm

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// cancelAt cancels a reconcile's context as its at-th statement starts.
type cancelAt struct {
	mu     sync.Mutex
	n, at  int
	cancel context.CancelFunc
}

func (c *cancelAt) arm(at int, cancel context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n, c.at, c.cancel = 0, at, cancel
}

func (c *cancelAt) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.n++
	hit := c.n == c.at
	c.mu.Unlock()
	if hit {
		c.cancel()
	}
	return ctx
}

func (*cancelAt) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// failEachStatement runs step on a copy of r's service whose pool cancels the context as the
// n-th statement starts, for n = 1, 2, ... until a run gets through, which it returns the error of.
// Every canceled run must fail and leave the queued commands as they were.
func failEachStatement(t *testing.T, r *rig, step func(context.Context, *Service) error) error {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(r.d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &cancelAt{}
	cfg.ConnConfig.Tracer = tracer
	p, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	s := *r.s
	s.DB = p
	before := len(r.commands())
	for at := 1; at <= 1000; at++ {
		ctx, cancel := context.WithCancel(t.Context())
		tracer.arm(at, cancel)
		err := step(ctx, &s)
		canceled := ctx.Err() != nil
		cancel()
		if !canceled {
			if at == 1 {
				t.Fatal("the step ran no statement")
			}
			return err
		}
		if err == nil {
			t.Fatalf("canceling statement %d: the step reported success", at)
		}
		if n := len(r.commands()); n != before {
			t.Fatalf("canceling statement %d: %d queued commands, want the %d from before", at, n, before)
		}
	}
	t.Fatal("the step never got through")
	return nil
}

// A reconcile that fails part way, at any of its statements, returns that failure and changes
// nothing: the next one finds the session as it was and does the whole job, here delivering a
// queued workflow run's wakeup to the manager.
func TestAReconcileFailingAtAnyStatementReturnsItsErrorAndChangesNothing(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	runID := requestAndApproveRun(t, r, wf, sid, "Queued task")
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: memory 80% used now, about 86% with this one (queues at 80%)' WHERE id = $1`, runID)
	r.reconcile(sid) // records the wakeup; the one after the debounce delivers it
	r.later(5 * time.Second)
	if err := failEachStatement(t, r, func(ctx context.Context, s *Service) error { return s.Reconcile(ctx, sid) }); err != nil {
		t.Fatalf("reconcile with nothing canceled: %v", err)
	}
	var texts []string
	for _, c := range r.commands() {
		if c.Kind == "send_message" && c.Args["agentId"] == "mgr" {
			text, _ := c.Args["text"].(string)
			texts = append(texts, text)
		}
	}
	if len(texts) != 1 {
		t.Fatalf("the reconcile that got through sent the manager %d messages, want its one wakeup", len(texts))
	}
}
