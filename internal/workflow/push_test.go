package workflow

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/webpush"
)

type spyPushSender struct {
	mu   sync.Mutex
	msgs []webpush.Message
}

func (s *spyPushSender) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return 1, 0, nil
}

func TestCollectPushesNestedSavepointRollbackDiscardsPhantomPush(t *testing.T) {
	t.Parallel()
	spy := &spyPushSender{}
	e := &Engine{Push: spy}

	outerCtx, flushOuter := e.CollectPushes(context.Background())

	// Savepoint 1: queues a push, then rolls back (commitSP1 is NOT called).
	sp1Ctx, _ := e.CollectPushes(outerCtx)
	addPush(sp1Ctx, failPush(1, "run-rolled-back", "Ghost", "rolled back"))

	// Savepoint 2: queues a push and commits into outer.
	sp2Ctx, commitSP2 := e.CollectPushes(outerCtx)
	addPush(sp2Ctx, failPush(1, "run-committed", "Real", "provider disabled"))
	commitSP2()

	// Nothing sent before outer commit.
	if len(spy.msgs) != 0 {
		t.Fatalf("sent before outer commit: %+v", spy.msgs)
	}

	flushOuter()
	if len(spy.msgs) != 1 || spy.msgs[0].Tag != "run-failed-run-committed" {
		t.Fatalf("sent = %+v, want only run-failed-run-committed", spy.msgs)
	}
}

func TestAskAndFailPushDefaultSuppressAndroidBrowserFalse(t *testing.T) {
	t.Parallel()
	if p := askPush(1, "run-1", "Label", "Question?"); p.msg.SuppressAndroidBrowserIfSSE {
		t.Fatalf("askPush defaulted SuppressAndroidBrowserIfSSE=true; must stay false until stream event emission succeeds")
	}
	if p := failPush(1, "run-1", "Label", "boom"); p.msg.SuppressAndroidBrowserIfSSE {
		t.Fatalf("failPush defaulted SuppressAndroidBrowserIfSSE=true; must stay false until stream event emission succeeds")
	}
}

type ctxCheckingPushSender struct {
	mu   sync.Mutex
	errs []error
}

func (s *ctxCheckingPushSender) SendAccount(ctx context.Context, _ int64, _ webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs = append(s.errs, ctx.Err())
	return 1, 0, nil
}

// A move's pushes go out after its answer (Engine.Deferred), when the request that made it may
// have ended: its context's cancellation must not drop them, since the change they announce has
// committed.
func TestCollectedPushesSendAfterTheCallerHasGone(t *testing.T) {
	t.Parallel()
	spy := &ctxCheckingPushSender{}
	e := &Engine{Push: spy}
	reqCtx, cancel := context.WithCancel(context.Background())
	ctx, flush := e.CollectPushes(reqCtx)
	addPush(ctx, failPush(1, "run-1", "Label", "boom"))
	cancel()
	flush()
	if len(spy.errs) != 1 || spy.errs[0] != nil {
		t.Fatalf("push sends = %v, want one with a live context", spy.errs)
	}
}

// Deferred receives what follows a committed change; without it, the work runs before the call
// returns.
func TestAfterCommitRunsInlineOrThroughDeferred(t *testing.T) {
	t.Parallel()
	ran := 0
	e := &Engine{}
	e.afterCommit(context.Background(), func(context.Context) { ran++ })
	if ran != 1 {
		t.Fatalf("inline: ran %d times, want 1", ran)
	}
	var held []func(context.Context)
	e.Deferred = func(w func(context.Context)) { held = append(held, w) }
	e.afterCommit(context.Background(), func(context.Context) { ran++ })
	if ran != 1 || len(held) != 1 {
		t.Fatalf("deferred: ran %d, held %d; want 1 and 1", ran, len(held))
	}
	held[0](context.Background())
	if ran != 2 {
		t.Fatalf("after running the held work: ran %d, want 2", ran)
	}
}

func TestRunPushBuildersProducePlainTextTitlesAndBodies(t *testing.T) {
	t.Parallel()
	label := "Fix **deploy** for `service` see https://example.com/org/repo/pull/42"
	md := "**Blocked** on `deploy`, see [logs](https://example.com/org/repo/actions/runs/123456789/job/987) and https://docs.example.com/team/runbook/step-4"

	cases := map[string]pendingPush{
		"ask":        askPush(1, "run-1", label, md),
		"fail":       failPush(1, "run-1", label, md),
		"nothingRan": nothingRanPush(1, "run-1", label, md),
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			for _, field := range []string{p.msg.Title, p.msg.Body} {
				if strings.ContainsAny(field, "`*") || strings.Contains(field, "https://") || strings.Contains(field, "](http") {
					t.Errorf("%s notice is not plain text: title=%q body=%q", name, p.msg.Title, p.msg.Body)
				}
			}
			if !strings.Contains(p.msg.Title, "Fix deploy for service") {
				t.Errorf("%s title=%q missing cleaned label", name, p.msg.Title)
			}
		})
	}
}
