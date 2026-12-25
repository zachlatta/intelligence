package bot

import (
	"testing"
	"time"
)

// What a normal answer costs on a quiet host, from its agent's idle to its post, on the test's clock and the engine's
// own wakes. It uses nothing newer than turn_end_test.go, so the same file measures an older commit:
//
//	go test -run TestIdleToPostOnAQuietHost -v ./internal/bot
func TestIdleToPostOnAQuietHost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		writing time.Duration // from the answer's first word to the idle
		wordIn  time.Duration // from the report of the idle to the end of the transcript, and the host's word for it
		most    time.Duration
	}{
		"a short answer, all at once": {40 * time.Millisecond, 0, 1100 * time.Millisecond},
		"its last batch a bit later":  {40 * time.Millisecond, 300 * time.Millisecond, 1400 * time.Millisecond},
		"a long answer":               {20 * time.Second, 300 * time.Millisecond, 1400 * time.Millisecond}, // 30 seconds before the host's word
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			began := f.clock.Now()
			f.entry("agent-1", 2, began, said(whole))
			f.clock.Add(tc.writing)
			idle := f.clock.Now()
			f.report("agent-1", "idle", &idle)
			f.silence(0)
			f.clock.Add(tc.wordIn)
			f.entry("agent-1", 2, began, said(whole))
			var has bool
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'transcripts' AND column_name = 'whole_at')`).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				f.exec(`UPDATE transcripts SET whole_at = $1 WHERE agent_id = 'agent-1'`, idle)
			}
			f.silence(0) // a batch wakes the engine
			for range 100 {
				if turn, _ := f.turn(f.turnID); turn.Status != TurnRunning {
					break
				}
				d, ok := f.e.nextWake()
				if !ok {
					t.Fatal("the engine asked for no further look")
				}
				f.silence(max(d, time.Millisecond))
			}
			f.ended("after the idle", whole)
			turn, _ := f.turn(f.turnID)
			took := turn.FinishedAt.Sub(idle)
			t.Logf("idle to post: %s", took)
			if took > tc.most {
				t.Errorf("idle to post took %s, want at most %s", took, tc.most)
			}
		})
	}
}
