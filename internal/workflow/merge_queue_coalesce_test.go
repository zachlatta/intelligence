package workflow

import (
	"testing"
	"time"
)

func TestShouldCoalesceTrain(t *testing.T) {
	t.Parallel()
	def := DefaultCoalesceConfig()
	if def.TargetMinBatch != 3 || def.MaxWait != 20*time.Second {
		t.Fatalf("DefaultCoalesceConfig() = %+v, want TargetMinBatch=3 MaxWait=20s", def)
	}
	for _, tc := range []struct {
		name      string
		ready     int
		age       time.Duration
		soloPrio  bool
		cfg       CoalesceConfig
		wantWait  bool
		wantDelay time.Duration
	}{
		{
			name:      "no ready handovers",
			ready:     0,
			age:       0,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "single fresh handover waits full window",
			ready:     1,
			age:       0,
			wantWait:  true,
			wantDelay: 20 * time.Second,
		},
		{
			name:      "two handovers wait remaining window",
			ready:     2,
			age:       7 * time.Second,
			wantWait:  true,
			wantDelay: 13 * time.Second,
		},
		{
			name:      "target min batch dispatches immediately",
			ready:     3,
			age:       time.Second,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "above target min batch dispatches immediately",
			ready:     5,
			age:       0,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "age at max wait dispatches immediately",
			ready:     1,
			age:       20 * time.Second,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "age past max wait dispatches immediately",
			ready:     2,
			age:       25 * time.Second,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "solo or priority dispatches immediately",
			ready:     1,
			age:       2 * time.Second,
			soloPrio:  true,
			wantWait:  false,
			wantDelay: 0,
		},
		{
			name:      "negative age from clock skew clamps delay to max wait",
			ready:     1,
			age:       -5 * time.Second,
			wantWait:  true,
			wantDelay: 20 * time.Second,
		},
		{
			name:      "custom config",
			ready:     3,
			age:       4 * time.Second,
			cfg:       CoalesceConfig{TargetMinBatch: 4, MaxWait: 10 * time.Second},
			wantWait:  true,
			wantDelay: 6 * time.Second,
		},
		{
			name:      "target min batch of one disables waiting",
			ready:     1,
			age:       0,
			cfg:       CoalesceConfig{TargetMinBatch: 1, MaxWait: 20 * time.Second},
			wantWait:  false,
			wantDelay: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wait, delay := shouldCoalesceTrain(tc.ready, tc.age, tc.soloPrio, tc.cfg)
			if wait != tc.wantWait || delay != tc.wantDelay {
				t.Fatalf("shouldCoalesceTrain(%d, %v, %v, %+v) = (%v, %v), want (%v, %v)",
					tc.ready, tc.age, tc.soloPrio, tc.cfg, wait, delay, tc.wantWait, tc.wantDelay)
			}
		})
	}
}

func TestShouldCoalesceWaitingHandovers(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	// Postgres timestamptz stores microsecond precision.
	baseNow := g.now.Truncate(time.Microsecond)
	g.now = baseNow
	ctx := t.Context()

	check := func(label string, now time.Time, cfg CoalesceConfig, wantWait bool, wantDelay time.Duration) {
		t.Helper()
		g.now = now
		wait, delay, err := g.engine().shouldCoalesceWaitingHandovers(ctx, g.p, g.k, cfg)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", label, err)
		}
		if wait != wantWait || delay != wantDelay {
			t.Fatalf("%s: got (%v, %v), want (%v, %v)", label, wait, delay, wantWait, wantDelay)
		}
	}

	// Empty queue: nothing to wait for.
	check("empty", baseNow, DefaultCoalesceConfig(), false, 0)

	// One fresh waiting handover: waits for remaining coalesce window.
	r1 := g.add("first", "one.txt", "1\n")
	g.hand(r1)
	check("one fresh", baseNow.Add(5*time.Second), DefaultCoalesceConfig(), true, 15*time.Second)

	// Past MaxWait: dispatches immediately even with 1 handover.
	check("one expired", baseNow.Add(20*time.Second), DefaultCoalesceConfig(), false, 0)

	// Priority rank on waiting handover: dispatches immediately.
	g.exec(`INSERT INTO repo_queue_items (run_id, account_id, repo, priority_rank, updated_at) VALUES ($1, 1, $2, 1, $3)`, r1, g.k.repo, baseNow)
	check("priority", baseNow.Add(5*time.Second), DefaultCoalesceConfig(), false, 0)
	g.exec(`UPDATE repo_queue_items SET priority_rank = NULL WHERE run_id = $1`, r1)

	// Owner solo_why on waiting handover: dispatches immediately.
	g.exec(`UPDATE repo_queue_items SET solo_why = 'needs own train' WHERE run_id = $1`, r1)
	check("solo_why", baseNow.Add(5*time.Second), DefaultCoalesceConfig(), false, 0)
	g.exec(`UPDATE repo_queue_items SET solo_why = '' WHERE run_id = $1`, r1)

	// Planner alone_why on waiting handover: dispatches immediately.
	g.exec(`UPDATE repo_queue_items SET alone_why = 'solo path' WHERE run_id = $1`, r1)
	check("alone_why", baseNow.Add(5*time.Second), DefaultCoalesceConfig(), false, 0)
	g.exec(`UPDATE repo_queue_items SET alone_why = '' WHERE run_id = $1`, r1)

	// Second waiting handover arriving 4s later still uses oldest handover's age.
	g.now = baseNow.Add(4 * time.Second)
	r2 := g.add("first", "two.txt", "2\n")
	g.hand(r2)
	check("two waiting", baseNow.Add(8*time.Second), DefaultCoalesceConfig(), true, 12*time.Second)

	// Handover with soloWhy inside the handover JSON itself dispatches immediately.
	g.exec(`UPDATE repo_land_requests SET handover = jsonb_set(handover, '{Item,soloWhy}', '"owner requested"', true) WHERE run_id = $1`, r2)
	check("handover json soloWhy", baseNow.Add(8*time.Second), DefaultCoalesceConfig(), false, 0)
	g.exec(`UPDATE repo_land_requests SET handover = handover #- '{Item,soloWhy}' WHERE run_id = $1`, r2)
	check("two waiting again", baseNow.Add(8*time.Second), DefaultCoalesceConfig(), true, 12*time.Second)

	// Third waiting handover meets TargetMinBatch -> dispatches immediately.
	g.now = baseNow.Add(6 * time.Second)
	r3 := g.add("first", "three.txt", "3\n")
	g.hand(r3)
	check("three waiting", baseNow.Add(8*time.Second), DefaultCoalesceConfig(), false, 0)

	// Already-assigned handovers (train_id IS NOT NULL) are excluded from waiting count.
	g.exec(`UPDATE repo_land_requests SET train_id = gen_random_uuid() WHERE run_id = $1`, r3)
	check("two unassigned after one assigned", baseNow.Add(8*time.Second), DefaultCoalesceConfig(), true, 12*time.Second)
}

func TestAdvanceTrainsCoalescesWaitingHandovers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("holds below target batch until max wait elapses", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "true")
		g.confirm()
		baseNow := g.now.Truncate(time.Microsecond)
		g.now = baseNow
		cfg := DefaultCoalesceConfig()

		r1 := g.add("first", "one.txt", "1\n")
		g.hand(r1)

		// 1 fresh handover at +5s: advanceTrains holds without creating a train.
		g.now = baseNow.Add(5 * time.Second)
		e := g.engine()
		e.TrainCoalesce = &cfg
		if err := e.advanceTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("advanceTrains (+5s, 1 handover): %v", err)
		}
		if got := g.one(`SELECT count(*)::text FROM repo_merge_trains WHERE account_id=1 AND repo=$1`, g.k.repo); got != "0" {
			t.Fatalf("expected 0 trains while coalescing 1 fresh handover, got %s", got)
		}

		// 2 fresh handovers at +10s: still below TargetMinBatch (3), still holds.
		r2 := g.add("first", "two.txt", "2\n")
		g.hand(r2)
		g.now = baseNow.Add(10 * time.Second)
		e = g.engine()
		e.TrainCoalesce = &cfg
		if err := e.advanceTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("advanceTrains (+10s, 2 handovers): %v", err)
		}
		if got := g.one(`SELECT count(*)::text FROM repo_merge_trains WHERE account_id=1 AND repo=$1`, g.k.repo); got != "0" {
			t.Fatalf("expected 0 trains while coalescing 2 fresh handovers, got %s", got)
		}

		// Once oldest handover reaches MaxWait (20s): dispatches immediately.
		g.now = baseNow.Add(cfg.MaxWait)
		e = g.engine()
		e.TrainCoalesce = &cfg
		if err := e.advanceTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("advanceTrains (+MaxWait): %v", err)
		}
		if got := g.one(`SELECT release_phase FROM repo_merge_trains WHERE account_id=1 AND repo=$1`, g.k.repo); got != "assembling" {
			t.Fatalf("expected assembling train after MaxWait, got %q", got)
		}
	})

	t.Run("dispatches immediately once target batch size arrives", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "true")
		g.confirm()
		baseNow := g.now.Truncate(time.Microsecond)
		g.now = baseNow
		cfg := DefaultCoalesceConfig()

		g.hand(g.add("first", "a.txt", "a\n"))
		g.hand(g.add("first", "b.txt", "b\n"))
		g.hand(g.add("first", "c.txt", "c\n"))

		g.now = baseNow.Add(2 * time.Second)
		e := g.engine()
		e.TrainCoalesce = &cfg
		if err := e.advanceTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("advanceTrains (3 handovers): %v", err)
		}
		if got := g.one(`SELECT release_phase FROM repo_merge_trains WHERE account_id=1 AND repo=$1`, g.k.repo); got != "assembling" {
			t.Fatalf("expected assembling train at target min batch, got %q", got)
		}
	})

	t.Run("dispatches immediately for solo or priority handover", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "true")
		g.confirm()
		baseNow := g.now.Truncate(time.Microsecond)
		g.now = baseNow
		cfg := DefaultCoalesceConfig()

		r1 := g.add("first", "urgent.txt", "u\n")
		g.hand(r1)
		g.exec(`INSERT INTO repo_queue_items (run_id, account_id, repo, priority_rank, updated_at) VALUES ($1, 1, $2, 1, $3)`, r1, g.k.repo, baseNow)

		g.now = baseNow.Add(1 * time.Second)
		e := g.engine()
		e.TrainCoalesce = &cfg
		if err := e.advanceTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("advanceTrains (priority): %v", err)
		}
		if got := g.one(`SELECT release_phase FROM repo_merge_trains WHERE account_id=1 AND repo=$1`, g.k.repo); got != "assembling" {
			t.Fatalf("expected assembling train for prioritized handover, got %q", got)
		}
	})
}
