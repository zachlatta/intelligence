package devbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const gib = int64(1) << 30

// machine is a machine of the account's that has reported nothing yet.
func (f *fixture) machine(name string) {
	f.t.Helper()
	f.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, $2)`, name, t0)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'key-' || $1::text, $3)`, name, f.accountID, t0)
}

// reading is host's minute at: memory used of 100 GiB, CPU percent, and the load of its 8 CPUs.
func (f *fixture) reading(host string, at time.Time, memPct, cpuPct int, load float64) {
	f.t.Helper()
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ($1, $2, 1, 8, $3, $4, $5, $6)`, host, at, cpuPct, load, 100*gib, int64(100-memPct)*gib)
}

// storedReason is the trigger_reason in the database, where every reader finds it.
func (f *fixture) storedReason(id string) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT trigger_reason FROM devbox_proposal_status WHERE id = $1`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func reasonDetector(t *testing.T) (*fixture, *devbox.FakeProvider, *devbox.Detector) {
	t.Helper()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	return f, fake, det
}

func TestTriggerReasonWithWorkWaiting(t *testing.T) {
	t.Parallel()
	const machines = "1 run queued on seed-host (oldest 12m), while host-alpha was unknown (no reading) and " +
		"seed-host was at 40% memory and 25% CPU (read 1m earlier)."
	for name, tc := range map[string]struct {
		propose func(*fixture, *devbox.Detector) (devbox.Proposal, error)
		want    string
	}{
		"by hand, no reason typed": {func(f *fixture, det *devbox.Detector) (devbox.Proposal, error) {
			return det.Propose(context.Background(), f.accountID, "Alex", "")
		}, "Proposed by Alex with " + machines},
		"by hand, with a reason": {func(f *fixture, det *devbox.Detector) (devbox.Proposal, error) {
			return det.Propose(context.Background(), f.accountID, "Alex", "clear the queue")
		}, `Proposed by Alex for "clear the queue" with ` + machines},
		"automatic": {func(_ *fixture, det *devbox.Detector) (devbox.Proposal, error) {
			ps, err := det.Detect(context.Background())
			if err != nil || len(ps) != 1 {
				return devbox.Proposal{}, errors.Join(err, errors.New("want one proposal"))
			}
			return ps[0], nil
		}, machines},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, det := reasonDetector(t)
			f.machine("host-alpha")
			f.queueForBox(t0.Add(-12 * time.Minute))
			f.reading("seed-host", t0.Add(-5*time.Minute), 95, 99, 1)
			f.reading("seed-host", t0.Add(-time.Minute), 40, 25, 1)
			p, err := tc.propose(f, det)
			if err != nil {
				t.Fatal(err)
			}
			if p.TriggerReason != tc.want || f.storedReason(p.ID) != tc.want {
				t.Errorf("trigger_reason = %q, stored %q, want %q", p.TriggerReason, f.storedReason(p.ID), tc.want)
			}
		})
	}
}

// A machine at one of the queue's own limits is full, so no reason is asked for.
func TestProposeByHandWithAFullMachineNeedsNoReason(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mem, cpu int
		load     float64
		override string
		limits   *workflow.Limits
		want     string
	}{
		"memory": {mem: 80, cpu: 10, load: 1, want: "full at 80% memory and 10% CPU"},
		"CPU":    {mem: 20, cpu: 85, load: 1, want: "full at 20% memory and 85% CPU"},
		"load":   {mem: 20, cpu: 10, load: 12, want: "full at 20% memory, 10% CPU and load 1.5 per CPU"},
		"the machine's own limit": {mem: 60, cpu: 10, load: 1, want: "full at 60% memory and 10% CPU",
			override: `INSERT INTO host_admission_overrides (host, mem_pct) VALUES ('seed-host', 50)`},
		"the server's limit": {mem: 60, cpu: 10, load: 1, want: "full at 60% memory and 10% CPU",
			limits: &workflow.Limits{MemPct: 55, Fresh: 3 * time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, det := reasonDetector(t)
			det.QueueLimits = tc.limits
			if tc.override != "" {
				f.exec(tc.override)
			}
			f.reading("seed-host", t0.Add(-2*time.Minute), tc.mem, tc.cpu, tc.load)
			p, err := det.Propose(context.Background(), f.accountID, "Alex", "")
			if err != nil {
				t.Fatal(err)
			}
			want := "Proposed by Alex with nothing waiting that a box could take, while seed-host was " + tc.want + " (read 2m earlier)."
			if p.TriggerReason != want {
				t.Errorf("trigger_reason = %q, want %q", p.TriggerReason, want)
			}
		})
	}
}

func TestProposeByHandWithNothingFullNeedsAReason(t *testing.T) {
	t.Parallel()
	f, fake, det := reasonDetector(t)
	f.reading("seed-host", t0.Add(-time.Minute), 79, 84, 11)
	for _, blank := range []string{"", "  \n\t", "\u200b\x00", "..."} {
		_, err := det.Propose(context.Background(), f.accountID, "Alex", blank)
		if !errors.Is(err, devbox.ErrReasonRequired) || !strings.Contains(err.Error(), "short reason") {
			t.Errorf("Propose with reason %q = %v, want ErrReasonRequired asking for a short reason", blank, err)
		}
	}
	if n := len(fake.QuoteReqs()); n != 0 {
		t.Errorf("%d quotes for a request with no reason, want 0", n)
	}
	p, err := det.Propose(context.Background(), f.accountID, "Alex", "big work planned.")
	if err != nil {
		t.Fatalf("Propose with a reason: %v", err)
	}
	want := `Proposed by Alex for "big work planned" with nothing waiting that a box could take, while seed-host was at 79% memory and 84% CPU (read 1m earlier).`
	if p.TriggerReason != want || f.storedReason(p.ID) != want {
		t.Errorf("trigger_reason = %q, want %q", p.TriggerReason, want)
	}
}

// An old reading, or none, says nothing about how full a machine is now, whatever it last said.
func TestAStaleOrMissingReadingIsNotAFullMachine(t *testing.T) {
	t.Parallel()
	f, _, det := reasonDetector(t)
	f.machine("host-alpha")
	f.machine("host-beta")
	f.reading("host-alpha", t0.Add(-3*time.Minute-time.Second), 99, 99, 40)
	f.reading("host-beta", t0.Add(-50*time.Hour), 99, 99, 40)
	// Neither a box, an archived machine nor another account's is one of the owner's machines.
	f.machine("box-one")
	f.machine("host-old")
	f.exec(`UPDATE hosts SET ephemeral = true WHERE name = 'box-one'`)
	f.exec(`UPDATE hosts SET archived_at = $1 WHERE name = 'host-old'`, t0)
	f.exec(`INSERT INTO accounts (id, username, password_hash, role_name, created_at) VALUES (900, 'blair', 'x', 'reader_blair', $1)`, t0)
	f.exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-theirs', $1)`, t0)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-theirs', 900, 'key-theirs', $1)`, t0)
	for _, host := range []string{"box-one", "host-old", "host-theirs"} {
		f.reading(host, t0.Add(-time.Minute), 99, 99, 40)
	}

	if _, err := det.Propose(context.Background(), f.accountID, "Alex", ""); !errors.Is(err, devbox.ErrReasonRequired) {
		t.Fatalf("Propose with only stale and missing readings = %v, want ErrReasonRequired", err)
	}
	p, err := det.Propose(context.Background(), f.accountID, "Alex", "a test")
	if err != nil {
		t.Fatal(err)
	}
	want := `Proposed by Alex for "a test" with nothing waiting that a box could take, while host-alpha was unknown (last read 3m earlier), ` +
		`host-beta was unknown (last read 2d earlier) and seed-host was unknown (no reading).`
	if p.TriggerReason != want {
		t.Errorf("trigger_reason = %q, want %q", p.TriggerReason, want)
	}
}

// A minute with a failed reading measures nothing (fleet.CompleteMinute): the newest complete one
// counts while it is fresh, as for the workflow queue, else the machine is unknown.
func TestAnIncompleteMinuteIsNotAReading(t *testing.T) {
	t.Parallel()
	// Available memory that could not be read is stored as 0.
	unread := func(f *fixture, ago time.Duration) {
		f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
			VALUES ('seed-host', $1, 1, 8, 99, 40, $2, 0)`, t0.Add(-ago), 100*gib)
	}
	nothingRead := func(f *fixture, ago time.Duration) {
		f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, load1, mem_total, mem_available_min)
			VALUES ('seed-host', $1, 1, 0, 0, 0, 0)`, t0.Add(-ago))
	}
	for name, tc := range map[string]struct {
		report func(*fixture)
		full   bool
		want   string
	}{
		"no complete minute at all": {func(f *fixture) {
			nothingRead(f, 2*time.Minute)
			unread(f, time.Minute)
		}, false, "unknown (no complete reading)"},
		"after a fresh full one": {func(f *fixture) {
			f.reading("seed-host", t0.Add(-3*time.Minute), 20, 20, 1)
			f.reading("seed-host", t0.Add(-2*time.Minute), 97, 96, 1)
			nothingRead(f, time.Minute)
		}, true, "full at 97% memory and 96% CPU (read 2m earlier)"},
		"after a fresh one with room": {func(f *fixture) {
			f.reading("seed-host", t0.Add(-2*time.Minute), 20, 30, 1)
			unread(f, time.Minute)
		}, false, "at 20% memory and 30% CPU (read 2m earlier)"},
		"after a stale full one": {func(f *fixture) {
			f.reading("seed-host", t0.Add(-9*time.Minute), 97, 96, 1)
			unread(f, time.Minute)
		}, false, "unknown (last read 9m earlier)"},
		// No memory left beside a memory pressure reading is real, though the CPUs went unread.
		"out of memory": {func(f *fixture) {
			f.reading("seed-host", t0.Add(-2*time.Minute), 20, 20, 1)
			f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, load1, mem_total, mem_available_min, psi_mem_some)
				VALUES ('seed-host', $1, 1, 0, 0, $2, 0, 60)`, t0.Add(-time.Minute), 100*gib)
		}, true, "full at 100% memory (read 1m earlier)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, det := reasonDetector(t)
			tc.report(f)
			p, err := det.Propose(context.Background(), f.accountID, "Alex", "")
			if tc.full != (err == nil) || err != nil && !errors.Is(err, devbox.ErrReasonRequired) {
				t.Errorf("Propose with no reason = %q, %v; want it accepted only for a full machine (%v)", p.TriggerReason, err, tc.full)
			}
			if err == nil {
				if err := det.DenyProposal(context.Background(), f.accountID, p.ID, "Alex"); err != nil {
					t.Fatal(err)
				}
			}
			if p, err = det.Propose(context.Background(), f.accountID, "Alex", "a test"); err != nil {
				t.Fatal(err)
			}
			want := `Proposed by Alex for "a test" with nothing waiting that a box could take, while seed-host was ` + tc.want + "."
			if p.TriggerReason != want {
				t.Errorf("trigger_reason = %q, want %q", p.TriggerReason, want)
			}
		})
	}
}

// hookedQuote runs arrive while the provider is quoting: after the request, before it is recorded.
type hookedQuote struct {
	*devbox.FakeProvider
	arrive func()
}

func (p hookedQuote) Quote(ctx context.Context, req devbox.QuoteRequest) (devbox.Spec, error) {
	p.arrive()
	return p.FakeProvider.Quote(ctx, req)
}

// What the request saw stays, though work arrives and a machine fills up while the box is quoted,
// approved and set up.
func TestTriggerReasonKeepsTheMomentOfTheRequest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, auto := range map[string]bool{"by hand": false, "automatic": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, fake, det := reasonDetector(t)
			f.reading("seed-host", t0.Add(-2*time.Minute), 30, 10, 1)
			want := `Proposed by Alex for "big work planned" with nothing waiting that a box could take, while seed-host was at 30% memory and 10% CPU (read 2m earlier).`
			if auto {
				f.queueForBox(t0.Add(-10 * time.Minute))
				want = "1 run queued on seed-host (oldest 10m), while seed-host was at 30% memory and 10% CPU (read 2m earlier)."
			}
			var late string
			det.Reconciler.Providers[fake.Name()] = hookedQuote{fake, func() {
				late = f.queueForBox(t0)
				f.reading("seed-host", t0.Add(-time.Minute), 97, 96, 30)
			}}
			var p devbox.Proposal
			var err error
			if auto {
				var ps []devbox.Proposal
				if ps, err = det.Detect(ctx); len(ps) == 1 {
					p = ps[0]
				}
			} else {
				p, err = det.Propose(ctx, f.accountID, "Alex", "big work planned")
			}
			if err != nil || p.ID == "" {
				t.Fatalf("propose = %+v, %v", p, err)
			}
			if got := f.storedReason(p.ID); got != want {
				t.Errorf("after the quote: trigger_reason = %q, want %q", got, want)
			}
			// The late run still counts for what the box is for.
			if len(p.QueuedRunIDs) == 0 || p.QueuedRunIDs[len(p.QueuedRunIDs)-1] != late {
				t.Errorf("queued_run_ids = %v, want the late run %s too", p.QueuedRunIDs, late)
			}
			release := make(chan struct{})
			fake.SetCreateHook(func(context.Context, devbox.CreateReq) error { <-release; return nil })
			_, err = det.ApproveProposal(ctx, f.accountID, p.ID, "Alex", devbox.ApprovalOpts{})
			if err == nil {
				f.queueForBox(t0)
			}
			close(release)
			det.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if got := f.storedReason(p.ID); got != want {
				t.Errorf("after setup: trigger_reason = %q, want %q", got, want)
			}
		})
	}
}

// A typed reason is untrusted: one line, bounded, and unable to close its own quotes.
func TestTypedReasonIsCleanedAndBounded(t *testing.T) {
	t.Parallel()
	f, fake, det := reasonDetector(t)
	long := strings.Repeat("é", devbox.MaxReasonLen)
	if _, err := det.Propose(context.Background(), f.accountID, "Alex", long+"é"); !errors.Is(err, devbox.ErrInvalidReason) || !strings.Contains(err.Error(), "140") {
		t.Errorf("Propose with a reason too long = %v, want ErrInvalidReason naming 140", err)
	}
	if n := len(fake.QuoteReqs()); n != 0 {
		t.Errorf("%d quotes for a refused reason, want 0", n)
	}
	for typed, want := range map[string]string{
		long: long,
		" big\r\n\twork\u2028planned \x00\x1b\u202e\u200b": "big work planned",
		`a "test" of <script>alert(1)</script>`:            `a 'test' of <script>alert(1)</script>`,
	} {
		p, err := det.Propose(context.Background(), f.accountID, "Alex", typed)
		if err != nil {
			t.Fatalf("Propose with %q: %v", typed, err)
		}
		if got := f.storedReason(p.ID); !strings.HasPrefix(got, `Proposed by Alex for "`+want+`" with `) {
			t.Errorf("trigger_reason for %q = %q, want the reason as %q", typed, got, want)
		}
		if err := det.DenyProposal(context.Background(), f.accountID, p.ID, "Alex"); err != nil {
			t.Fatal(err)
		}
	}
}

// Proposals made before keep their words: no later request or approval writes over them.
func TestOldTriggerReasonsStay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, _, det := reasonDetector(t)
	old := map[string]string{}
	for _, reason := range []string{"", "Proposed by Alex", "2 runs queued on host-alpha (oldest 7m)"} {
		var id string
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO devbox_proposals (account_id, status, provider, spec_json, hourly_usd, est_hours, est_total_usd,
				idle_timeout_min, hard_lifetime_min, spend_cap_usd, trigger_reason, created_at, expires_at)
			VALUES ($1, 'denied', 'hetzner_auction', '{}', 0.2, 2, 0.4, 60, 480, 2.5, $2, $3, $3) RETURNING id::text`,
			f.accountID, reason, t0.Add(-48*time.Hour)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		old[id] = reason
	}
	p, err := det.Propose(ctx, f.accountID, "Alex", "a test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "Alex", devbox.ApprovalOpts{}); err != nil {
		t.Fatal(err)
	}
	det.Wait()
	for id, want := range old {
		if got := f.storedReason(id); got != want {
			t.Errorf("old trigger_reason %q became %q", want, got)
		}
	}
	if got := f.storedReason(p.ID); !strings.Contains(got, `"a test"`) {
		t.Errorf("new trigger_reason = %q, want the typed reason", got)
	}
}
