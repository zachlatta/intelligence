package devbox_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

func (f *fixture) boxesOf(proposal string) (states []string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT coalesce(array_agg(state ORDER BY created_at), '{}') FROM devbox_instances WHERE proposal_id = $1`, proposal).Scan(&states); err != nil {
		f.t.Fatal(err)
	}
	return states
}

// Hetzner refuses every listing while the account has as many servers as it may. The approved box is ordered again by
// itself, one listing at a time and less and less often, until an order goes through; it is one box, on one approval.
func TestARefusedBoxIsOrderedAgainByItself(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := testNow
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
	full := map[int]int{}
	for id := range 5 {
		full[900001+id] = 412
	}
	robot.orderErr = full
	push := &fakePush{}
	_, det := newTestDetector(f, newRobotProvider(t, robot, box), push, &now)
	prop, err := det.Propose(ctx, f.accountID, "owner", "a test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := det.ApproveProposal(ctx, f.accountID, prop.ID, "owner", devbox.ApprovalOpts{}); err != nil {
		t.Fatal(err)
	}
	det.Wait()
	first := len(robot.orderIDs())
	pushes := len(push.records())
	// passes runs the step every minute until after the approval, as the detector does.
	passes := func(until time.Duration) {
		t.Helper()
		for ; now.Before(testNow.Add(until)); now = now.Add(time.Minute) {
			if err := det.OrderAgain(ctx); err != nil {
				t.Fatal(err)
			}
			det.Wait()
		}
	}
	passes(14 * time.Minute)
	if n := len(robot.orderIDs()); n != first {
		t.Fatalf("%d orders in the first 14 minutes", n-first)
	}
	passes(17 * time.Minute)
	if got := robot.orderIDs()[first:]; !slices.Equal(got, []string{"900001"}) {
		t.Fatalf("after 15 minutes it ordered %v, want the approved listing alone", got)
	}
	passes(48 * time.Minute)
	if n := len(robot.orderIDs()) - first; n != 2 {
		t.Fatalf("%d more orders by 48 minutes, want 2", n)
	}
	f.checkRefusals("900001", "900002", "900003", "900004") // the later ones count against nothing
	if n := len(push.records()); n != pushes {
		t.Errorf("%d pushes about orders that are placed again", n-pushes)
	}

	robot.sellAll() // a server was canceled
	passes(2 * time.Hour)
	if got := f.boxesOf(prop.ID); !slices.Equal(got, []string{"failed", "failed", "failed", "bootstrapping"}) {
		t.Fatalf("its boxes are %v", got)
	}
	var state string
	if err := f.d.Owner.QueryRow(ctx, `SELECT i.state FROM devbox_proposals p JOIN devbox_instances i ON i.id = p.devbox_id WHERE p.id = $1 AND i.spend_cap_usd = p.spend_cap_usd`, prop.ID).Scan(&state); err != nil || state != "bootstrapping" {
		t.Errorf("the proposal's box is %q, %v", state, err)
	}
	orders := len(robot.orderIDs())
	passes(4 * time.Hour)
	if n := len(robot.orderIDs()); n != orders {
		t.Errorf("%d orders after it was bought", n-orders)
	}
}

// Only a box that a person approved, that bought nothing and that the limits still allow is ordered again, and not for ever.
func TestWhatIsNotOrderedAgain(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err    error
		change string
		wait   time.Duration
		boxes  int
	}{
		"refused":                          {refusal("900001"), "", 16 * time.Minute, 2},
		"sold out":                         {devbox.ErrSoldOut, "", 16 * time.Minute, 2},
		"the order may have been placed":   {fmt.Errorf("%w: connection reset", devbox.ErrMaybeOrdered), "", 16 * time.Minute, 1},
		"another failure":                  {context.DeadlineExceeded, "", 16 * time.Minute, 1},
		"three hours later":                {refusal("900001"), "", 3*time.Hour + time.Minute, 1},
		"the server approved it by itself": {refusal("900001"), `UPDATE devbox_proposals SET auto_approved = true`, 16 * time.Minute, 1},
		"as many boxes as are allowed": {refusal("900001"), `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, hard_expires_at)
			SELECT account_id, 'devbox-other-' || n, provider, 0.18, 'ready', created_at, hard_expires_at FROM devbox_instances, generate_series(1, 50) n`, 16 * time.Minute, 1},
		"the owner approved another since": {refusal("900001"), `INSERT INTO devbox_proposals (account_id, status, provider, spec_json, hourly_usd, est_hours, est_total_usd, idle_timeout_min,
				hard_lifetime_min, spend_cap_usd, trigger_reason, queued_run_ids, created_at, expires_at, decided_at, decided_by, repos, runtime, pool)
			SELECT account_id, status, provider, spec_json, hourly_usd, est_hours, est_total_usd, idle_timeout_min, hard_lifetime_min, spend_cap_usd, trigger_reason, queued_run_ids,
				created_at, expires_at, decided_at + interval '5 minutes', decided_by, repos, runtime, pool FROM devbox_proposals`, 16 * time.Minute, 1},
		"the owner stopped it": {refusal("900001"), "stop", 16 * time.Minute, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			ctx := context.Background()
			now := t0
			fake := devbox.NewFakeProvider("hetzner_auction")
			fake.CreateErr = c.err
			rec, det := newTestDetector(f, fake, &fakePush{}, &now)
			prop, err := det.Propose(ctx, f.accountID, "owner", "a test")
			if err != nil {
				t.Fatal(err)
			}
			inst, err := det.ApproveProposal(ctx, f.accountID, prop.ID, "owner", devbox.ApprovalOpts{})
			if err != nil {
				t.Fatal(err)
			}
			det.Wait()
			if c.change == "stop" {
				for range 2 { // asked again, it changes nothing
					if _, err := rec.RequestEnd(ctx, f.accountID, "owner", inst.ID); err != nil {
						t.Fatal(err)
					}
				}
			} else if c.change != "" {
				f.exec(c.change)
			}
			now = now.Add(c.wait)
			for range 2 {
				if err := det.OrderAgain(ctx); err != nil {
					t.Fatal(err)
				}
				det.Wait()
			}
			if got := f.boxesOf(prop.ID); len(got) != c.boxes {
				t.Errorf("its boxes are %v, want %d", got, c.boxes)
			}
		})
	}
}

// sellAll has every listing for sale to the account again.
func (f *fakeRobot) sellAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orderErr = nil
}
