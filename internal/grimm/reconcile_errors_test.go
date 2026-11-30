package grimm

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// failAt fails a step's statements from the at-th on, as if the database went away there: it runs
// each with a context already canceled, so it fails before it is sent. The step's own context stays
// live and ROLLBACK still runs, so the transaction unwinds and the connection, with its warm
// plans, stays in the pool (canceling the step's context made pgx close it every time).
type failAt struct {
	mu        sync.Mutex
	n, at     int
	triggered bool
}

func (f *failAt) arm(at int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n, f.at, f.triggered = 0, at, false
}

func (f *failAt) fired() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.triggered
}

func (f *failAt) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(strings.TrimSpace(data.SQL), "rollback") {
		return ctx
	}
	f.mu.Lock()
	f.n++
	hit := f.n >= f.at
	if hit {
		f.triggered = true
	}
	f.mu.Unlock()
	if !hit {
		return ctx
	}
	failed, cancel := context.WithCancel(ctx)
	cancel()
	return failed
}

func (*failAt) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// failEachStatement runs step on a copy of r's service whose pool fails the n-th statement, for
// n = 1, 2, ... until a run gets through, which it returns the error of. Every run with a failed
// statement must fail and leave the queued commands as they were.
func failEachStatement(t *testing.T, r *rig, step func(context.Context, *Service) error) error {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(r.d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &failAt{}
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
		tracer.arm(at)
		err := step(t.Context(), &s)
		if !tracer.fired() {
			if at == 1 {
				t.Fatal("the step ran no statement")
			}
			return err
		}
		if err == nil {
			t.Fatalf("failing statement %d: the step reported success", at)
		}
		if n := len(r.commands()); n != before {
			t.Fatalf("failing statement %d: %d queued commands, want the %d from before", at, n, before)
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
