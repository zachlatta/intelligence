package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// TestSignedPushExpiry: a push receipt must arrive strictly before expiry. Even an otherwise valid late
// answer replaces an expiry with a failure, never with a receipt.
func TestSignedPushExpiry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		offset time.Duration
	}{
		{"just before", -time.Microsecond},
		{"at deadline", 0},
		{"after expiry", time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSignedRig(t, 0)
			s.tested(s.built(), false)
			c, arg := s.next("push")
			if c.ExpiresAt.Sub(c.CreatedAt) != 45*time.Second {
				t.Fatal("wrong push budget")
			}
			p := runner.TrainPushReceipt{Target: arg.Target, CommandID: c.ID, Lease: arg.Lease, Request: arg.Digest(), Result: "unknown"}
			p.Digest = runner.TrainDigest(p)
			raw, err := json.Marshal(hostclient.CommandResult{Train: &hostclient.TrainResult{CommandID: c.ID, RequestDigest: p.Request, Push: &p}})
			if err != nil {
				t.Fatal("could not encode receipt")
			}
			if _, err := hostclient.DecodeTrainResult(raw, c.ID, arg); err != nil {
				t.Fatal("invalid control receipt")
			}
			reg := s.e.reg
			read := func() fleet.Command {
				t.Helper()
				got, err := reg.Command(s.ctx, c.ID)
				if err != nil {
					t.Fatalf("cannot read push %s", c.ID)
				}
				return got
			}
			expire := func(at time.Time) {
				t.Helper()
				if err := reg.ExpireCommands(s.ctx, []string{c.ID}, at); err != nil {
					t.Fatalf("cannot expire push %s", c.ID)
				}
			}
			expire(c.ExpiresAt.Add(-time.Microsecond))
			if got := read(); got.Status != hostclient.CommandSent || !got.FinishedAt.IsZero() || got.Result != nil {
				t.Fatalf("push %s expired early", c.ID)
			}
			if tc.offset > 0 {
				expire(c.ExpiresAt)
				if got := read(); got.Status != hostclient.CommandExpired || !got.FinishedAt.Equal(c.ExpiresAt) || got.Result != nil {
					t.Fatalf("push %s was not expired without a result at its deadline", c.ID)
				}
			}
			at := c.ExpiresAt.Add(tc.offset)
			u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: raw}
			if err := reg.UpdateCommand(s.ctx, c.Host, u, at); err != nil {
				t.Fatalf("cannot report push %s", c.ID)
			}
			expire(c.ExpiresAt.Add(time.Second))
			got := read()
			if !got.FinishedAt.Equal(at) {
				t.Errorf("push %s finished at %v, want %v", c.ID, got.FinishedAt, at)
			}
			if tc.offset < 0 {
				r, err := hostclient.DecodeTrainResult(got.Result, c.ID, arg)
				if got.Status != hostclient.CommandSucceeded || got.Error != "" || err != nil || r.Push == nil || *r.Push != p {
					t.Fatal("lost timely push receipt")
				}
			} else if got.Status != hostclient.CommandFailed || got.Error != "release_invalid" || got.Result != nil {
				t.Fatal("late push did not fail with release_invalid and a NULL result")
			}
		})
	}
}

// after moves the engine's clock on, and has it look again.
func (s *signedRig) after(d time.Duration) {
	s.t.Helper()
	s.elapsed.Add(int64(d))
	s.pass()
}

// next has the engine look until it has asked the host for op.
func (s *signedRig) next(op string) (fleet.Command, hostclient.TrainArgs) {
	s.t.Helper()
	for range 8 {
		s.pass()
		if s.one("SELECT count(*)::text FROM commands WHERE status IN ('queued','sent') AND args->>'op'=$1 AND expires_at>$2", op, s.e.Now()) != "0" {
			return s.command(op)
		}
	}
	s.t.Fatalf("no %s: releases %s; requests %s", op, s.one("SELECT string_agg(release_phase||': '||why, '; ' ORDER BY created_at) FROM repo_merge_trains"),
		s.one("SELECT string_agg(status||': '||detail, '; ' ORDER BY id) FROM repo_land_requests"))
	return fleet.Command{}, hostclient.TrainArgs{}
}

// expire lets c run out of its time with no result from the host.
func (s *signedRig) expire(c fleet.Command) {
	s.t.Helper()
	s.after(c.ExpiresAt.Sub(s.e.Now()) + time.Second)
}

// built answers the next assembly with what the host makes of it.
func (s *signedRig) built() runner.TrainBuild {
	s.t.Helper()
	c, arg := s.next("assemble")
	b, err := s.local.Assemble(s.ctx, arg.Items)
	if err != nil {
		s.t.Fatal(err)
	}
	b.Remote, b.Checkout = s.pin.Repo, strings.Repeat("a", 64)
	plan := runner.PlanResult{Base: s.base, Mode: runner.QueueLand, Trains: []runner.PlannedTrain{b.Train}, Out: b.Out}
	s.reply(c, arg, hostclient.TrainResult{Plan: &plan, Build: &b})
	return b
}

// tested answers the next test, whose last check fails when fail is set.
func (s *signedRig) tested(b runner.TrainBuild, fail bool) {
	s.t.Helper()
	c, arg := s.next("test")
	p := runner.TrainProof{Head: b.Train.Tip, Base: b.Train.Base, Host: b.Host, Checkout: b.Checkout}
	for _, check := range b.Checks {
		p.Outcomes = append(p.Outcomes, runner.GateOutcome{Name: check.Name, Run: check.Run, Result: runner.GatePass})
	}
	if fail {
		last := &p.Outcomes[len(p.Outcomes)-1]
		last.Result, last.ExitCode, p.Failed = runner.GateFail, 1, last.Name
	}
	s.reply(c, arg, hostclient.TrainResult{Proof: &p})
}

// wantStop wants the queue stopped with parts in its reason, and both changes refused with that reason,
// in their requests and in what their runs are told.
func (s *signedRig) wantStop(parts ...string) {
	s.t.Helper()
	s.pass() // it tells the runs
	why := s.one("SELECT stopped_reason FROM repo_queue_settings WHERE stopped")
	for _, part := range parts {
		if !strings.Contains(why, part) {
			s.t.Errorf("no %q in the reason %q", part, why)
		}
	}
	for _, id := range []string{s.first, s.second} {
		if got := s.one("SELECT status||': '||detail FROM repo_land_requests WHERE run_id=$1", id); got != landCanceled+": "+why {
			s.t.Errorf("the request says %q, want %q", got, why)
		}
		s.wantTold(id, 0, "left your change out", why)
	}
	if s.git(s.local.Remote, "rev-parse", "HEAD") != s.base || s.one("SELECT count(*)::text FROM repo_land_leases") != "0" {
		s.t.Fatal("pushed or reserved without a verdict")
	}
}

func (s *signedRig) running() {
	s.t.Helper()
	if s.one("SELECT stopped::text FROM repo_queue_settings") != "false" ||
		s.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing' AND handover IS NOT NULL") != "2" {
		s.t.Fatalf("stopped, or lost a handover: %s", s.one("SELECT stopped_reason FROM repo_queue_settings"))
	}
}

// TestSignedTrainCaps: a host's search, assembly or test that uses up its command's whole time, or a search
// that fails, reached no verdict. The third for the same changes stops the queue with why, though each
// starts a new release.
func TestSignedTrainCaps(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		round func(*signedRig)
		says  string
	}{
		"triage expires": {func(s *signedRig) {
			s.tested(s.built(), true)
			c, _ := s.next("triage")
			s.expire(c)
		}, "which change fails"},
		"assembly expires": {func(s *signedRig) {
			c, _ := s.next("assemble")
			s.expire(c)
		}, "ran out of time"},
		"assembly fails until its time is up": {func(s *signedRig) {
			c, _ := s.next("assemble")
			if err := s.e.reg.UpdateCommand(s.ctx, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed}, s.e.Now()); err != nil {
				s.t.Fatal(err)
			}
			s.pass()
			s.expire(c)
		}, "ran out of time"},
		"test expires": {func(s *signedRig) {
			s.built()
			c, _ := s.next("test")
			s.expire(c)
		}, "ran out of time"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSignedRig(t, 0)
			for i := 1; i <= maxTrainRetries; i++ {
				tc.round(s)
				if i < maxTrainRetries {
					s.running()
				}
			}
			s.wantStop(tc.says, "3 times")
		})
	}
	t.Run("triage fails", func(t *testing.T) {
		t.Parallel()
		s := newSignedRig(t, 0)
		s.tested(s.built(), true)
		for i := 1; i <= maxTrainRetries; i++ {
			s.after(30 * time.Second)
			c, _ := s.next("triage")
			if err := s.e.reg.UpdateCommand(s.ctx, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed}, s.e.Now()); err != nil {
				t.Fatal(err)
			}
			s.pass()
			if i < maxTrainRetries {
				s.running()
			}
		}
		s.wantStop("which change fails", "3 times")
	})
}

// TestSignedTrainLostHostIsNoTry: a host that goes away with the work, however often, is not the changes'
// doing: nothing is counted, and the release goes on when a host can work.
func TestSignedTrainLostHostIsNoTry(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	for range maxTrainRetries + 1 {
		c, _ := s.next("assemble")
		s.exec("UPDATE hosts SET last_seen=now()-interval '10 minutes'")
		s.expire(c)
		s.exec("UPDATE hosts SET last_seen=now(), online_since=$1", s.e.Now())
		s.pass()
		s.running()
	}
	if got := s.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE NOT ok"); got != "0" {
		t.Fatalf("%s tries counted for a lost host", got)
	}
	s.built()
}

// TestSignedTrainMemberWaits: a run that waits for its model, or for the way to it, leaves the release with
// its handover open, and the other change is assembled and tested again without it. A checkout the
// host could not read is not such a wait: the release stays as it is.
func TestSignedTrainMemberWaits(t *testing.T) {
	t.Parallel()
	for _, status := range []string{WaitingGateway, WaitingQuota} {
		for _, phase := range []string{"testing", "ready"} {
			t.Run(status+"/"+phase, func(t *testing.T) {
				t.Parallel()
				s := newSignedRig(t, 0)
				b := s.built()
				if phase == "ready" {
					s.exec("UPDATE repo_merge_trains SET release_phase='testing'")
					s.tested(b, false)
				}
				if got := s.one("SELECT release_phase FROM repo_merge_trains"); got != phase {
					t.Fatalf("the release is %s", got)
				}
				s.unreadable.Store(true)
				s.pass()
				if got := s.one("SELECT release_phase FROM repo_merge_trains"); got != phase {
					t.Fatalf("missing evidence made the release %s", got)
				}
				s.unreadable.Store(false)
				saved := s.one("SELECT handover::text FROM repo_land_requests WHERE run_id=$1", s.second)
				s.exec("UPDATE workflow_runs SET status=$2 WHERE id=$1", s.second, status)
				c, arg := s.next("assemble")
				if len(arg.Items) != 1 || arg.Items[0].RunID != s.first {
					t.Fatalf("command %s assembles %v", c.ID, arg.Items)
				}
				if got := s.one("SELECT handover::text||detail FROM repo_land_requests WHERE run_id=$1 AND status='landing' AND train_id IS NULL AND lease_id IS NULL", s.second); !strings.HasPrefix(got, saved+"Waiting for") {
					t.Fatalf("the waiting change lost its handover or does not say why it waits: %s", got)
				}
				if slices.Contains([]string{"testing", "ready"}, s.one("SELECT release_phase FROM repo_merge_trains ORDER BY created_at LIMIT 1")) {
					t.Fatal("the first release goes on")
				}
			})
		}
	}
}

// TestTrainStopDuringFirstAssembly: the queue is stopped while a release is first put together: its
// changes' runs hear why, not only that something was stopped.
func TestTrainStopDuringFirstAssembly(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.next("assemble")
	s.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_by='owner',stopped_reason='the deployment looks wrong'")
	for range 2 {
		s.pass()
	}
	for _, id := range []string{s.first, s.second} {
		if got := s.one("SELECT status||': '||detail FROM repo_land_requests WHERE run_id=$1", id); !strings.Contains(got, "the deployment looks wrong") {
			t.Errorf("the request says %q", got)
		}
		s.wantTold(id, 0, "the deployment looks wrong")
	}
}
