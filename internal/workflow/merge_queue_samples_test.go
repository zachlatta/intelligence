package workflow

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestTrainUnknownEvidence(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "new")
	g.hand(id)
	g.until("ready")
	probe := g.probe
	g.probe = func(string, string) (string, string) { return "", "unknown" }
	g.tick()
	if g.tip() != g.base || g.one("SELECT release_phase FROM repo_merge_trains") != "ready" ||
		g.one("SELECT status FROM repo_land_requests") != landLanding {
		t.Fatal("unobserved setup consumed a handover")
	}
	g.probe = probe
	g.until("watching")
	for _, version := range []string{"old", "current"} {
		g.exec("UPDATE hosts SET client_version=$1", version)
		g.probe = func(string, string) (string, string) { return "", "unknown" }
		g.tick()
		if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE watch_since IS NULL") != "1" ||
			g.one("SELECT status FROM repo_land_requests") != landLanding ||
			g.one("SELECT stopped::text FROM repo_queue_settings") != "false" ||
			g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
			t.Fatal("unknown evidence changed delivery or released the lane")
		}
		g.probe = probe
		g.until("watching")
	}
}

func TestTrainSamplingDoesNotHoldLocks(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "new")
	g.hand(id)
	g.until("ready")
	started, resume := make(chan struct{}, 1), make(chan struct{})
	g.a.head = func(ctx context.Context, _ string) string {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return ""
		case <-resume:
			return g.heads[id]
		}
	}
	e := g.engine()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := e.ReconcileLand(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("reconciliation blocked on the sampler")
	}
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		for _, table := range []string{"repo_queue_settings", "repo_merge_trains", "workflow_runs", "repo_land_requests"} {
			if _, err := tx.Exec(ctx, "SELECT 1 FROM "+table+" FOR UPDATE NOWAIT"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.StopQueue(ctx, QueueActor{Account: 1, Username: "owner"}, g.k.repo, true, "hold"); err != nil {
		t.Fatal(err)
	}
	close(resume)
	g.waitWorker()
	if g.tip() != g.base {
		t.Fatal("a stopped train used stale evidence")
	}
}

type releaseStore struct{ BundleStore }

func (releaseStore) PresignGet(key string, _ time.Duration) (string, error) {
	return "https://storage.invalid/" + key, nil
}

// Drive the durable command path using signed, in-memory hosts. The
// throwaway repository continues to provide the build and proof fixtures.
func TestTrainSignedClaim(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"sent", "unsent", "unknown", "triage"} {
		t.Run(outcome, func(t *testing.T) { exerciseSignedTrain(t, outcome) })
	}
}

// signedRig is a release of two changes, about to be assembled, with a host that takes signed commands. It
// answers the inspections by itself; a test answers the rest.
type signedRig struct {
	*releaseRig
	e             *Engine
	ctx           context.Context
	pub           ed25519.PublicKey
	pin           runner.TrainTarget
	local         runner.TrainHost
	broker        *fakeReleaseBroker
	first, second string
	elapsed       *atomic.Int64
	unreadable    *atomic.Bool // the second change's checkout cannot be read
	pass          func()
	command       func(string) (fleet.Command, hostclient.TrainArgs)
	reply         func(fleet.Command, hostclient.TrainArgs, hostclient.TrainResult)
}

func newSignedRig(t *testing.T, skew time.Duration) *signedRig {
	t.Helper()
	g := releaseFixture(t, "true")
	g.k.repo = "github.com/acme/app"
	g.exec("UPDATE repo_queue_settings SET repo=$1", g.k.repo)
	g.confirm()
	g.exec("UPDATE hosts SET projects=replace(projects::text,'example.com/group/app','github.com/acme/app')::jsonb")
	first := g.add("first", "one", "a")
	second := g.add("container", "two", "b")
	g.hand(first)
	g.hand(second)
	g.until("assembling")
	g.exec("UPDATE workflow_runs SET workspace_id='workspace' WHERE runtime='paseo'")
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal("cannot generate test signing key")
	}
	local := g.a.host
	pin := runner.TrainTarget{Account: 1, Repo: g.k.repo, Host: "builder", Version: "current", Branch: "stable", Lane: "shared", GitHubRepoID: 1, Authority: "binding", PolicyDigest: runner.TrainDigest(local.Rules)}
	g.a.host.Remote = g.k.repo
	g.a.signer = &fleet.TrainSigner{Key: key, Target: pin}
	g.a.members = map[string]*fleet.TrainSigner{"builder": {Key: key, Target: pin, Member: true}}
	e := g.engine()
	e.ReleaseSetup.Signs = func(_ context.Context, host string) (bool, error) { return host == pin.Host, nil }
	elapsed := new(atomic.Int64)
	e.Now = func() time.Time { return time.Now().UTC().Add(time.Duration(elapsed.Load())) }
	unreadable := new(atomic.Bool)
	e.Bundles = releaseStore{}
	broker := newFakeReleaseBroker(g.base)
	e.ReleaseBroker = broker
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	// The container generation is required for a signed member inspection.
	g.exec("INSERT INTO run_containers(run_id,account_id,host,container_id,generation,phase) VALUES($1,1,'builder','c',1,'ready')", second)
	serve, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	t.Cleanup(func() { stop(); <-done })
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-serve.Done():
				return
			case <-tick.C:
				cmds, err := e.reg.Claim(serve, "builder", fleet.ClaimOptions{}, e.Now())
				if err != nil {
					return
				}
				for _, c := range cmds {
					if c.Kind != hostclient.MergeQueueReleaseKind {
						continue
					}
					arg, err := hostclient.DecodeTrainArgs(c.Args)
					if err != nil || arg.Inspect == nil {
						continue
					}
					wire := c.Wire()
					wire.ServerTime = e.Now()
					if e.SignTrain(serve, c, &wire) != nil || !ed25519.Verify(pub, arg.SigningBytes(wire), wire.TrainSignature) {
						return
					}
					head, result := g.base, "pass"
					switch arg.Inspect.Kind {
					case "member":
						head = g.heads[arg.Inspect.RunID]
						if unreadable.Load() && arg.Inspect.RunID == second {
							head, result = "", "unknown"
						}
					case "check":
						head = arg.Inspect.Head
					}
					b, err := json.Marshal(hostclient.CommandResult{Train: &hostclient.TrainResult{CommandID: c.ID, RequestDigest: arg.Digest(), Observation: &hostclient.TrainObservation{Result: result, Head: head, At: e.Now().Add(skew)}}})
					if err != nil || e.reg.UpdateCommand(serve, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: b}, e.Now()) != nil {
						return
					}
				}
			}
		}
	}()
	s := &signedRig{releaseRig: g, e: e, ctx: ctx, pub: pub, pin: pin, local: local, broker: broker, first: first, second: second, elapsed: elapsed, unreadable: unreadable}
	s.pass = func() {
		t.Helper()
		if err := e.scheduleTrains(ctx, g.k, g.a); err != nil {
			t.Fatalf("cannot schedule test releases: %s", safeCause(err))
		}
		g.waitWorker()
	}
	s.command = func(op string) (fleet.Command, hostclient.TrainArgs) {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", op)
			case <-time.After(20 * time.Millisecond):
			}
			id := g.one("SELECT coalesce((SELECT id::text FROM commands WHERE status='sent' AND args->>'op'=$1 AND expires_at>$2 ORDER BY created_at DESC LIMIT 1),'')", op, e.Now())
			if id == "" {
				continue
			}
			c, err := e.reg.Command(ctx, id)
			if err != nil {
				t.Fatalf("cannot read release command %s", id)
			}
			wire := c.Wire()
			wire.ServerTime = e.Now()
			arg, err := hostclient.DecodeTrainArgs(c.Args)
			if err != nil || e.SignTrain(ctx, c, &wire) != nil || !ed25519.Verify(pub, arg.SigningBytes(wire), wire.TrainSignature) {
				t.Fatalf("invalid signature for release command %s", id)
			}
			return c, arg
		}
	}
	s.reply = func(c fleet.Command, arg hostclient.TrainArgs, r hostclient.TrainResult) {
		t.Helper()
		r.CommandID, r.RequestDigest = c.ID, arg.Digest()
		b, err := json.Marshal(hostclient.CommandResult{Train: &r})
		if err != nil {
			t.Fatalf("cannot encode result for release command %s", c.ID)
		}
		if _, err := hostclient.DecodeTrainResult(b, c.ID, arg); err != nil {
			t.Fatalf("invalid result for release command %s", c.ID)
		}
		if err := e.reg.UpdateCommand(ctx, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: b}, e.Now()); err != nil {
			t.Fatalf("cannot record result for release command %s", c.ID)
		}
		s.pass()
	}
	return s
}

func exerciseSignedTrain(t *testing.T, outcome string) {
	t.Helper()
	skew := 6 * time.Second
	if outcome == "unsent" {
		skew = -skew
	}
	s := newSignedRig(t, skew)
	g, e, ctx, pub, pin, local, elapsed, unreadable := s.releaseRig, s.e, s.ctx, s.pub, s.pin, s.local, s.elapsed, s.unreadable
	pass, command, reply := s.pass, s.command, s.reply
	landing := func() {
		t.Helper()
		if g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing' AND handover IS NOT NULL") != "2" {
			t.Fatal("lost a signed request")
		}
	}
	retry := func(c fleet.Command, arg hostclient.TrainArgs, phase string) (fleet.Command, hostclient.TrainArgs) {
		t.Helper()
		if err := e.reg.UpdateCommand(ctx, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed}, e.Now()); err != nil {
			t.Fatal(err)
		}
		pass()
		pass() // A second poll during the delay must not dispatch again.
		landing()
		if got := g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1 AND state='releasing'", arg.TrainID); got != phase {
			t.Fatalf("after transport failure got %s, want %s", got, phase)
		}
		elapsed.Add(int64(30 * time.Second))
		pass()
		next, a := command(arg.Op)
		if next.ID == c.ID || a.TrainID != arg.TrainID || a.Epoch == arg.Epoch || a.Attempt != arg.Attempt ||
			!next.ExpiresAt.Equal(c.ExpiresAt) || a.InputDigest != arg.InputDigest {
			t.Fatal("retry changed the train, extended the deadline or reused a claim")
		}
		return next, a
	}
	pass()
	c, arg := command("assemble")
	if outcome == "sent" {
		broken := local
		broken.Bundle = func(context.Context, string) (string, error) { return "", errors.New("download interrupted") }
		if build, err := broken.Assemble(ctx, arg.Items); err == nil || len(build.Out) != 0 {
			t.Fatal("download failure became a member verdict")
		}
		c, arg = retry(c, arg, "assembling")
		if _, err := e.reg.Claim(ctx, "builder", fleet.ClaimOptions{Replay: true}, e.Now()); err != nil {
			t.Fatal(err)
		}
		original := c.ID
		c, arg = command("assemble")
		if c.ID != original || c.Attempts != 2 {
			t.Fatal("expected a redelivered assembly")
		}
		landing()
	}
	if len(arg.Items) != 2 {
		t.Fatal("missing bundle source")
	}
	for _, it := range arg.Items {
		if _, err := e.ReleaseBundleURL(ctx, 1, "wrong", c.ID, it.Bundle); err == nil {
			t.Fatal("wrong host")
		}
		if _, err := e.ReleaseBundleURL(ctx, 2, "builder", c.ID, it.Bundle); err == nil {
			t.Fatal("wrong account")
		}
		if _, err := e.ReleaseBundleURL(ctx, 1, "builder", c.ID, it.Bundle); err != nil {
			t.Fatal(err)
		}
	}
	b, err := local.Assemble(ctx, arg.Items)
	if err != nil {
		t.Fatal(err)
	}
	p, err := local.Test(ctx, b)
	if err != nil || !p.Green(b) {
		t.Fatal("fixture checks", err)
	}
	b.Remote, b.Checkout = pin.Repo, strings.Repeat("a", 64)
	p.Checkout = b.Checkout
	plan := runner.PlanResult{Base: g.base, Mode: runner.QueueLand, Trains: []runner.PlannedTrain{b.Train}, Out: b.Out}
	unreadable.Store(outcome == "sent")
	reply(c, arg, hostclient.TrainResult{Plan: &plan, Build: &b})
	if unreadable.Load() {
		landing()
		if g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1 AND command_id=$2", arg.TrainID, c.ID) != "checking" {
			t.Fatal("missing member evidence discarded a completed assembly")
		}
		unreadable.Store(false)
		pass()
	}
	landing()
	if g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", arg.TrainID) != "testing" {
		t.Fatal("finished assembly did not survive host clock skew and recovery")
	}
	if _, err := e.ReleaseBundleURL(ctx, 1, "builder", c.ID, arg.Items[0].Bundle); err == nil {
		t.Fatal("expired assignment")
	}
	pass()
	c, arg = command("test")
	if outcome == "triage" {
		p.Outcomes = slices.Clone(p.Outcomes)
		last := &p.Outcomes[len(p.Outcomes)-1]
		last.Result, last.ExitCode, p.Failed = runner.GateFail, 1, last.Name
		reply(c, arg, hostclient.TrainResult{Proof: &p})
		pass()
		c, arg = command("triage")
		next, _ := retry(c, arg, "triage")
		elapsed.Add(int64(next.ExpiresAt.Sub(e.Now()) + time.Second))
		pass()
		landing()
		if g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", arg.TrainID) != "restarted" {
			t.Fatal("expired retry retained the train")
		}
		return
	}
	if outcome == "sent" {
		c, arg = retry(c, arg, "testing")
	}
	reply(c, arg, hostclient.TrainResult{Proof: &p})
	pass()
	c, arg = command("push")
	claim := hostclient.TrainClaim{Digest: arg.Digest(), Lease: arg.Lease}
	if _, err := e.ClaimTrain(ctx, 1, "other", c.ID, claim); err == nil {
		t.Fatal("wrong host")
	}
	results := make(chan hostclient.SignedTrainGrant, 2)
	for range 2 {
		go func() { grant, _ := e.ClaimTrain(ctx, 1, "builder", c.ID, claim); results <- grant }()
	}
	granted := 0
	for range 2 {
		v := <-results
		if len(v.Signature) > 0 {
			if !arg.MatchesGrant(c.ID, v.Grant) || !ed25519.Verify(pub, hostclient.GrantBytes(v.Grant), v.Signature) {
				t.Fatal("invalid grant")
			}
			granted++
		}
	}
	if granted != 1 || g.one("SELECT release_phase FROM repo_merge_trains WHERE state='releasing'") != "pushing" {
		t.Fatal("expected one grant", granted)
	}
	receipt := runner.TrainPushReceipt{Target: pin, CommandID: c.ID, Lease: arg.Lease, Request: arg.Digest(), Result: outcome}
	receipt.Digest = runner.TrainDigest(receipt)
	reply(c, arg, hostclient.TrainResult{Push: &receipt})
	pass()
	landing()
	phase := g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", arg.TrainID)
	held := g.one("SELECT count(*)::text FROM repo_land_leases WHERE id=$1 AND released_at IS NULL", arg.Lease)
	notes := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE train_id=$1 AND kind='push' AND ok", arg.TrainID)
	switch outcome {
	case "unsent":
		if phase != "restarted" || held != "0" || notes != "0" ||
			g.one("SELECT count(*)::text FROM repo_land_requests WHERE lease_id IS NULL AND train_id IS NULL") != "2" {
			t.Fatal("verified unsent receipt did not release and requeue")
		}
	case "sent", "unknown":
		want := "0"
		if outcome == "sent" {
			want = "1"
		}
		if phase != "pushing" || held != "1" || notes != want {
			t.Fatalf("before remote confirmation got phase %s, held %s, push records %s", phase, held, notes)
		}
	}
}
