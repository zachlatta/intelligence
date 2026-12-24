package schedule

import (
	"testing"
)

func TestScheduleQueuePrioritySettingRoundTrip(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Default queue priority is "scheduled" (ahead of resumed and normal runs).
	id := f.create(browser, Spec{
		Name:  "Daily maintenance",
		Input: "Run daily maintenance checks.",
		Cron:  "0 6 * * *",
	})
	sc, err := f.svc.Get(f.ctx, f.account, id)
	if err != nil {
		t.Fatal(err)
	}
	if sc.QueuePriority != QueuePriorityScheduled {
		t.Fatalf("default QueuePriority = %q, want %q", sc.QueuePriority, QueuePriorityScheduled)
	}

	// Explicit "normal" puts the schedule back in line by normal age.
	bgID := f.create(browser, Spec{
		Name:          "Background audit",
		Input:         "Run background audit.",
		Cron:          "0 3 * * *",
		QueuePriority: QueuePriorityNormal,
	})
	bg, err := f.svc.Get(f.ctx, f.account, bgID)
	if err != nil {
		t.Fatal(err)
	}
	if bg.QueuePriority != QueuePriorityNormal {
		t.Fatalf("QueuePriority = %q, want %q", bg.QueuePriority, QueuePriorityNormal)
	}

	// Update switches back and forth.
	normal := QueuePriorityNormal
	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{QueuePriority: &normal}); err != nil {
		t.Fatalf("update to normal: %v", err)
	}
	sc, err = f.svc.Get(f.ctx, f.account, id)
	if err != nil {
		t.Fatal(err)
	}
	if sc.QueuePriority != QueuePriorityNormal {
		t.Fatalf("after update QueuePriority = %q, want %q", sc.QueuePriority, QueuePriorityNormal)
	}

	// Invalid value is rejected.
	if _, err := f.svc.Create(f.ctx, f.account, browser, Spec{
		WorkflowID:    f.workflow,
		Name:          "Bad priority",
		Input:         "Check.",
		Cron:          "0 4 * * *",
		QueuePriority: "urgent",
	}); err == nil {
		t.Fatal("expected invalid queuePriority to be rejected")
	}
}
