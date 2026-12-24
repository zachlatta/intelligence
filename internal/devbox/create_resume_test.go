package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

type boxRow struct {
	state, step, lastErr, orderID, serverID string
	leased                                  bool
	resumes                                 int
}

func (f *fixture) box(id string) boxRow {
	f.t.Helper()
	var b boxRow
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT state, step, last_error, provider_order_id, provider_instance_id,
		create_lease_until IS NOT NULL, create_resumes FROM devbox_instances WHERE id = $1`, id).
		Scan(&b.state, &b.step, &b.lastErr, &b.orderID, &b.serverID, &b.leased, &b.resumes); err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) hostKeyHash(host string) (h string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT key_hash FROM host_keys WHERE host = $1`, host).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func orders(robot *fakeRobot) (n int) {
	for _, r := range robot.requests() {
		if r.Method == "POST" && r.Path == "/order/server_market/transaction" {
			n++
		}
	}
	return n
}

// startServer is one server process: a reconciler running under its own context, stopped as a
// deploy stops it.
func startServer(t *testing.T, f *fixture, p devbox.Provider) (rec *devbox.Reconciler, stop func()) {
	t.Helper()
	rec = &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rec.Run(ctx); close(done) }()
	stop = func() {
		cancel()
		<-done
		if !rec.Drain(20 * time.Second) {
			t.Error("provisioning did not hand over at shutdown")
		}
	}
	t.Cleanup(stop)
	return rec, stop
}

// A deploy while Robot is still delivering the order: the next server waits for the same order,
// and installs the server it brings. Nothing is bought twice, cancelled or failed.
func TestProvisioningWaitingOnAnOrderSurvivesARestart(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() { robot.readyAfter = 1 << 30 })
	p := newRobotProvider(t, robot, box)
	p.Now = nil
	p.SharedAccount = false // the sweep takes every untracked server for ours, so it must know this one

	first, stop := startServer(t, f, p)
	eventually(t, "the reconciler to run", first.Running)
	inst, err := first.StartProvision(ctx, f.accountID, "devbox-resume-1", approved(t, p), devbox.ProvisionOpts{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the order", func() bool { return f.box(inst.ID).orderID != "" })
	oldKey := f.hostKeyHash("devbox-resume-1")
	stop()

	b := f.box(inst.ID)
	if b.state != "provisioning" || b.lastErr != "" || !b.leased {
		t.Fatalf("after the restart: %+v, want it still provisioning, to be resumed", b)
	}

	robot.with(func() { robot.readyAfter = 1 })
	second := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
	if err := second.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	second.WaitProvisions()
	b = f.box(inst.ID)
	if b.state != "bootstrapping" || b.step != devbox.StepConnect || b.serverID != "2300101" || b.leased || b.resumes != 1 {
		t.Fatalf("after the resume: %+v, want it installed and waiting for its host", b)
	}
	if n := orders(robot); n != 1 {
		t.Errorf("placed %d orders, want 1", n)
	}
	if robot.cancelled(2300101) {
		t.Error("the restart cancelled the server")
	}
	if box.unlocks != 1 {
		t.Errorf("unlocked %d times", box.unlocks)
	}
	if n := robot.keyCount(); n != 0 {
		t.Errorf("left %d SSH keys in Robot", n)
	}
	// Only a hash of the first host key was kept, so the resumed box signs in with a new one.
	if f.hostKeyHash("devbox-resume-1") == oldKey {
		t.Error("the host key was not replaced")
	}
	var replaced int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'host_key.replace' AND object_id = 'devbox-resume-1'
		AND actor_kind = 'server' AND account_id = $1 AND summary->>'reason' = 'devbox_provisioning_resumed'`, f.accountID).Scan(&replaced); err != nil || replaced != 1 {
		t.Errorf("%d rows for the one replaced key (%v), want 1", replaced, err)
	}
	// Create is over: later passes leave the box alone.
	if err := second.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	second.WaitProvisions()
	if b := f.box(inst.ID); b.resumes != 1 {
		t.Errorf("resumed again: %+v", b)
	}
}

// A deploy during the unlock loses the LUKS passphrase with the process, so the next server
// reinstalls the same server from a fresh Rescue.
func TestProvisioningAtUnlockIsReinstalledAfterARestart(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	box.rotate = true
	box.hangUnlock = true
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.Now = nil

	first, stop := startServer(t, f, p)
	eventually(t, "the reconciler to run", first.Running)
	inst, err := first.StartProvision(ctx, f.accountID, "devbox-resume-2", approved(t, p), devbox.ProvisionOpts{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the unlock step", func() bool { return f.box(inst.ID).step == devbox.StepUnlock })
	stop()
	if b := f.box(inst.ID); b.state != "bootstrapping" || b.lastErr != "" || robot.cancelled(2300101) {
		t.Fatalf("after the restart: %+v, server cancelled %v", b, robot.cancelled(2300101))
	}

	box.mu.Lock()
	box.hangUnlock = false
	box.mu.Unlock()
	second := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
	if err := second.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	second.WaitProvisions()
	if b := f.box(inst.ID); b.step != devbox.StepConnect || b.serverID != "2300101" || b.leased {
		t.Fatalf("after the resume: %+v", b)
	}
	if box.installOn != 2 || box.unpinned != 0 {
		t.Errorf("reinstalled on Rescue boot %d (unpinned %d), want a fresh pinned one", box.installOn, box.unpinned)
	}
	if n := orders(robot); n != 1 {
		t.Errorf("placed %d orders, want 1", n)
	}
}

// interrupted is a box whose server process died without a word: its lease ran out.
func (f *fixture) interrupted(host, step, orderID, serverID string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, monthly_usd, state, step, created_at, idle_timeout_min, hard_expires_at,
		 spend_cap_usd, accrued_usd, spec_json, provider_order_id, provider_instance_id, create_token, create_lease_until)
		VALUES ($1, $2, 'hetzner_auction', 0.2, 100, 'provisioning', $3, now(), 60, now() + interval '8 hours', 2.5, 0.2,
		 '{"provider":"hetzner_auction","productId":"1000006","hourlyUsd":0.2}', $4, $5, gen_random_uuid(), now() - interval '1 second')
		RETURNING id::text`, f.accountID, host, step, orderID, serverID).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ($1, now() - interval '1 hour', true)`, host)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, md5($1), now())`, host, f.accountID)
	return id
}

func TestResumeNeverBuysTwiceAndLeavesFinishedOrHeldBoxesAlone(t *testing.T) {
	t.Parallel()
	f := setup(t)
	fp := devbox.NewFakeProvider("hetzner_auction")
	unstarted := f.interrupted("devbox-r-unstarted", "", "", "")
	ordering := f.interrupted("devbox-r-ordering", "order", "", "")
	booting := f.interrupted("devbox-r-booting", "connect", "ord-3", "srv-3")
	held := f.interrupted("devbox-r-held", "install", "ord-4", "srv-4")
	f.exec(`UPDATE devbox_instances SET create_lease_until = now() + interval '1 minute' WHERE id = $1`, held)
	legacy := f.interrupted("devbox-r-legacy", "unlock", "", "srv-5")
	f.exec(`UPDATE devbox_instances SET create_lease_until = NULL WHERE id = $1`, legacy)
	known := f.interrupted("devbox-r-known", "install", "ord-6", "srv-6")

	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}}
	if err := rec.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec.WaitProvisions()

	// It may or may not have been bought: say so, and never order again.
	if b := f.box(ordering); b.state != "failed" || !strings.Contains(b.lastErr, "restarted while the order was being placed") {
		t.Errorf("interrupted while ordering: %+v", b)
	}
	// Its box is already booting: a reinstall would throw it away.
	if b := f.box(booting); b.state != "provisioning" || b.leased || b.resumes != 0 {
		t.Errorf("already unlocked: %+v", b)
	}
	if b := f.box(held); b.resumes != 0 || !b.leased {
		t.Errorf("held by a live server: %+v", b)
	}
	if b := f.box(legacy); b.resumes != 0 || b.state != "provisioning" {
		t.Errorf("without a lease: %+v", b)
	}
	got := map[string]devbox.Resume{}
	for _, r := range fp.CreateReqs() {
		got[r.DevboxID] = r.Resume
		if r.Spec.ProductID != "1000006" || !strings.HasPrefix(r.HostKey, "ibk_") {
			t.Errorf("resumed %s with spec %+v and host key %q", r.HostName, r.Spec, r.HostKey)
		}
	}
	if len(got) != 2 || got[unstarted] != (devbox.Resume{}) || got[known] != (devbox.Resume{OrderID: "ord-6", ProviderInstanceID: "srv-6"}) {
		t.Errorf("creates = %+v", got)
	}
}

// A Create whose lease another server took over stops without touching the box.
func TestCreateStopsWhenItsLeaseIsTakenOver(t *testing.T) {
	t.Parallel()
	f := setup(t)
	fp := devbox.NewFakeProvider("hetzner_auction")
	started := make(chan struct{})
	fp.SetCreateHook(func(ctx context.Context, _ devbox.CreateReq) error {
		close(started)
		<-ctx.Done()
		return context.Cause(ctx)
	})
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, LeaseRenewEvery: 10 * time.Millisecond}
	inst, err := rec.StartProvision(context.Background(), f.accountID, "devbox-takeover-1", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.2}, devbox.ProvisionOpts{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	f.exec(`UPDATE devbox_instances SET create_token = gen_random_uuid(), create_lease_until = now() + interval '1 minute' WHERE id = $1`, inst.ID)
	rec.WaitProvisions()
	if b := f.box(inst.ID); b.state != "provisioning" || !b.leased || b.lastErr != "" {
		t.Errorf("after the takeover: %+v", b)
	}
}

// A provision that times out says where it was, and still says so once its server is wiped.
func TestProvisionTimeoutKeepsItsReason(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fp := devbox.NewFakeProvider("hetzner_auction")
	wipes := 0
	fp.SetWipeHook(func(string) (devbox.WipeResult, error) {
		if wipes++; wipes == 1 {
			return devbox.WipeResult{}, errors.New("rescue refused")
		}
		return devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: time.Now()}, nil
	})
	id := f.interrupted("devbox-stuck-1", "unlock", "ord-1", "srv-1")
	f.exec(`UPDATE devbox_instances SET create_lease_until = NULL, created_at = now() - interval '46 minutes' WHERE id = $1`, id)
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}}
	for range 3 {
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
	}
	b := f.box(id)
	if b.state != "deleted" || !strings.Contains(b.lastErr, "not ready after 45 min") || !strings.Contains(b.lastErr, "unlock") {
		t.Errorf("timed-out box = %+v, want why it failed", b)
	}
}

// On a shared Robot account an order delivered after its box was given up on arrives unnamed. The
// order the row recorded shows it is ours, so the sweep cancels it, and nobody else's server.
func TestOrphanSweepCancelsALateOrderOnASharedAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() { robot.readyAfter = 1 << 30 })
	p := newRobotProvider(t, robot, box)
	p.Now = nil
	p.SharedAccount = true
	p.OrderTimeout = 50 * time.Millisecond
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
	if _, err := rec.Provision(ctx, f.accountID, "devbox-late-1", approved(t, p), devbox.ProvisionOpts{}); err == nil {
		t.Fatal("an undelivered order succeeded")
	}
	robot.with(func() {
		robot.readyAfter = 1
		robot.servers[42] = &fakeServer{Number: 42, IP: "203.0.113.42", Status: "ready"} // someone else's, unnamed too
	})
	if err := rec.SweepOrphansNow(ctx); err != nil {
		t.Fatal(err)
	}
	rec.WaitJobs()
	if !robot.cancelled(2300101) {
		t.Error("the late server was left running")
	}
	if robot.cancelled(42) {
		t.Error("cancelled another person's server")
	}

	// The number is sold again: its new owner's server is not ours.
	robot.with(func() {
		robot.reqs = nil
		robot.servers[2300101] = &fakeServer{Number: 2300101, IP: "203.0.113.43", Status: "ready"}
	})
	if err := rec.SweepOrphansNow(ctx); err != nil {
		t.Fatal(err)
	}
	rec.WaitJobs()
	if robot.cancelled(2300101) || findReq(robot, "POST", "/boot/2300101/rescue").Path != "" {
		t.Error("wiped or cancelled the reused number's new server")
	}
}

// Robot reuses a cancelled server's number. On a shared account, an unnamed server with the number
// of a box we gave up on is someone else's, unless the box's order delivered it after that.
func TestOrphanSweepLeavesAReusedNumberOnASharedAccount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, set string }{
		{"wiped and cancelled", `state = 'deleted', deleted_at = now() - interval '1 hour', wipe_verified_at = now() - interval '1 hour', wipe_method = 'nvme_crypto'`},
		{"failed, its server cancelled by Create", `state = 'failed', last_error = 'install failed'`},
		{"cancelled as a late delivery, the mark left behind", `state = 'deleted', deleted_at = now() - interval '2 hours', order_adopted_at = now() - interval '2 hours'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, standardListings()...)
			p := newRobotProvider(t, robot, box)
			p.Now = nil
			p.SharedAccount = true
			rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
			id := f.interrupted("devbox-done-1", "connect", "B1", "42")
			f.exec(`UPDATE devbox_instances SET create_lease_until = NULL, `+tc.set+` WHERE id = $1`, id)
			sweep := func() {
				t.Helper()
				if err := rec.SweepOrphansNow(context.Background()); err != nil {
					t.Fatal(err)
				}
				rec.WaitJobs()
			}
			sweep() // the number is nobody's
			robot.with(func() {
				robot.reqs = nil
				robot.servers[42] = &fakeServer{Number: 42, IP: "203.0.113.42", Status: "ready"}
			})
			sweep()
			if robot.cancelled(42) || findReq(robot, "POST", "/boot/42/rescue").Path != "" {
				t.Error("wiped or cancelled another person's server")
			}
		})
	}
}

// beforeStatement is a tracer that calls do just before the nth statement of its pool is sent.
type beforeStatement struct {
	n    int64
	do   func()
	sent atomic.Int64
}

func (b *beforeStatement) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if b.sent.Add(1) == b.n {
		b.do()
	}
	return ctx
}

func (b *beforeStatement) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// robotCancels counts the cancellations Robot was asked for of server n.
func robotCancels(robot *fakeRobot, n int) (c int) {
	for _, r := range robot.requests() {
		if r.Method == "POST" && r.Path == fmt.Sprintf("/server/%d/cancellation", n) {
			c++
		}
	}
	return c
}

// An order's server is listed, unnamed, before its box's row has its number. Whichever of the
// sweep's reads the number is saved before, the sweep knows the server is the box's.
func TestOrphanSweepLeavesAServerRecordedDuringTheSweep(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() {
		robot.servers[2300101] = &fakeServer{Number: 2300101, IP: "203.0.113.101", Status: "ready"}
	})
	p := newRobotProvider(t, robot, box)
	p.Now = nil
	p.SharedAccount = false
	id := f.interrupted("devbox-saving-1", "order", "B1", "")

	// sweep runs one sweep that finds the number saved before its nth statement, and reports whether
	// it had that many.
	sweep := func(n int64) bool {
		t.Helper()
		f.exec(`UPDATE devbox_instances SET state = 'provisioning', provider_instance_id = '' WHERE id = $1`, id)
		trace := &beforeStatement{n: n, do: func() {
			if _, err := f.d.Owner.Exec(ctx, `UPDATE devbox_instances SET state = 'bootstrapping', provider_instance_id = '2300101' WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
		}}
		cfg := f.d.Owner.Config()
		cfg.ConnConfig.Tracer = trace
		db, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rec := &devbox.Reconciler{DB: db, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
		if err := rec.SweepOrphansNow(ctx); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
		return trace.sent.Load() >= n
	}
	n := int64(1)
	for ; sweep(n); n++ {
		if robotCancels(robot, 2300101) != 0 || findReq(robot, "POST", "/boot/2300101/rescue").Path != "" {
			t.Fatalf("wiped or cancelled the box's server, recorded before statement %d of the sweep", n)
		}
	}
	if n == 1 {
		t.Fatal("the sweep read nothing")
	}
}

// With the account to ourselves, a server with no row is a leak once no order could have brought it.
func TestOrphanSweepCancelsAnUntrackedServerOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() {
		robot.servers[2300101] = &fakeServer{Number: 2300101, IP: "203.0.113.101", Status: "ready"}
	})
	p := newRobotProvider(t, robot, box)
	p.Now = nil
	p.SharedAccount = false
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
	for range 2 {
		if err := rec.SweepOrphansNow(context.Background()); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
		if n := robotCancels(robot, 2300101); n != 1 {
			t.Fatalf("cancelled the untracked server %d times, want once", n)
		}
	}
}

// While an order is in flight an untracked server may be the one it brings, so an abandoned server
// waits for that order to settle. The next sweep cancels it, and leaves the order's own server.
func TestOrphanSweepCancelsAnAbandonedServerOnceTheOrderInFlightSettles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, settle string }{
		{"delivered", `state = 'bootstrapping', provider_instance_id = '2300101'`},
		{"failed", `state = 'failed', last_error = 'no such listing', create_lease_until = NULL`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, standardListings()...)
			robot.with(func() {
				robot.servers[2300100] = &fakeServer{Number: 2300100, IP: "203.0.113.100", Status: "ready"}
			})
			p := newRobotProvider(t, robot, box)
			p.Now = nil
			p.SharedAccount = false
			rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": p}}
			sweep := func() {
				t.Helper()
				if err := rec.SweepOrphansNow(context.Background()); err != nil {
					t.Fatal(err)
				}
				rec.WaitJobs()
			}
			id := f.interrupted("devbox-other-1", "order", "", "")
			for range 2 {
				sweep()
				if robotCancels(robot, 2300100) != 0 || findReq(robot, "POST", "/boot/2300100/rescue").Path != "" {
					t.Fatal("wiped or cancelled a server the order in flight may have brought")
				}
			}

			if tc.name == "delivered" {
				robot.with(func() {
					robot.servers[2300101] = &fakeServer{Number: 2300101, IP: "203.0.113.101", Status: "ready"}
				})
			}
			f.exec(`UPDATE devbox_instances SET `+tc.settle+` WHERE id = $1`, id)
			sweep()
			if n := robotCancels(robot, 2300100); n != 1 {
				t.Errorf("cancelled the abandoned server %d times once the order settled, want once", n)
			}
			if robotCancels(robot, 2300101) != 0 {
				t.Error("cancelled the order's own server")
			}
		})
	}
}

// The fleet's hand-added Claude models reach a new box's Paseo, so its catalog matches the hosts
// whose queue it takes.
func TestProvisionGivesTheBoxTheFleetsClaudeModels(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET last_seen = now(), providers = '[
		{"name":"claude","available":true,"models":[
			{"id":"claude-new-9","label":"New 9","default":true,"thinking":["low","medium"],"defaultThinking":"medium"},
			{"id":"claude-plain"}]},
		{"name":"codex","available":true,"models":[{"id":"gpt-x"}]}]' WHERE name = 'seed-host'`)
	fp := devbox.NewFakeProvider("hetzner_auction")
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}}
	if _, err := rec.Provision(context.Background(), f.accountID, "devbox-models-1", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.2}, devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	req := fp.CreateReqs()[0]
	ids := []string{}
	for _, m := range req.ClaudeModels {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"claude-new-9", "claude-plain"}) {
		t.Fatalf("models = %v", ids)
	}

	e, err := devbox.NewEnrollment("https://intelligence.example.com", "tskey-"+"auth-test-notreal")
	if err != nil {
		t.Fatal(err)
	}
	e.AgentProxy = "http://proxy.example.com:3128"
	files, err := e.Files(req)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Agents struct {
			Providers map[string]struct {
				Env              map[string]string `json:"env"`
				Command          []string          `json:"command"`
				AdditionalModels []struct {
					ID              string `json:"id"`
					Label           string `json:"label"`
					ThinkingOptions []struct {
						ID        string `json:"id"`
						Label     string `json:"label"`
						IsDefault bool   `json:"isDefault"`
					} `json:"thinkingOptions"`
				} `json:"additionalModels"`
			} `json:"providers"`
		} `json:"agents"`
	}
	home := ""
	for _, file := range files {
		if strings.HasSuffix(file.Path, ".paseo/config.json") {
			home = "/" + strings.TrimSuffix(file.Path, "/.paseo/config.json")
			if err := json.Unmarshal(file.Data, &cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
	// agy runs under the wrapper that renews its leased token, with its proxy environment
	if agy := cfg.Agents.Providers["antigravity"]; len(agy.Env) == 0 || !slices.Equal(agy.Command,
		[]string{home + "/.local/bin/intelligence", "sandbox", "exec", "--", home + "/.local/bin/agy", "acp"}) {
		t.Errorf("antigravity = %+v", agy)
	}
	claude := cfg.Agents.Providers["claude"]
	if len(claude.Command) != 0 {
		t.Errorf("claude runs through %q", claude.Command)
	}
	if len(claude.Env) == 0 {
		t.Error("the models replaced the provider's proxy environment")
	}
	if len(claude.AdditionalModels) != 2 || claude.AdditionalModels[0].Label != "New 9" || claude.AdditionalModels[1].Label != "claude-plain" {
		t.Fatalf("additionalModels = %+v", claude.AdditionalModels)
	}
	if th := claude.AdditionalModels[0].ThinkingOptions; len(th) != 2 || th[0].ID != "low" || th[0].Label == "" || th[0].IsDefault || !th[1].IsDefault {
		t.Errorf("thinking = %+v", th)
	}
}

// A ready box is given the repositories of the runs still queued elsewhere, so they can move to it.
func TestReadyBoxClonesTheRepositoriesOfQueuedRuns(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Now: func() time.Time { return now }}
	id := f.interrupted("devbox-drain-1", "connect", "", "srv-1")
	f.exec(`UPDATE devbox_instances SET state = 'ready', ready_at = now(), create_lease_until = NULL WHERE id = $1`, id)
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
		projects = '[{"id":"p1","name":"have","kind":"git","directory":"/home/someone/dev/org/have"}]' WHERE name = 'devbox-drain-1'`, now)
	f.exec(`UPDATE hosts SET projects = '[
		{"id":"p1","name":"have","kind":"git","directory":"/home/someone/dev/org/have","originUrl":"https://github.com/org/have.git"},
		{"id":"p2","name":"want","kind":"git","directory":"/home/someone/dev/alias/want","originUrl":"https://github.com/org/want"}]' WHERE name = 'seed-host'`)
	for _, dir := range []string{"/home/someone/dev/org/have", "/home/someone/dev/alias/want", "/home/someone/dev/alias/want"} {
		run := f.insertRun("seed-host", "queued", now)
		f.exec(`UPDATE workflow_runs SET requested_repo = $2 WHERE id = $1`, run, dir)
	}
	f.allowOnBoxes("/home/someone/dev/org/have", "org/have")
	f.allowOnBoxes("/home/someone/dev/alias/want", "org/want")
	clones := func() (out []hostclient.DevboxEnsureRepoArgs) {
		t.Helper()
		rows, err := f.d.Owner.Query(ctx, `SELECT args FROM commands WHERE host = 'devbox-drain-1' AND kind = $1 ORDER BY created_at`, hostclient.DevboxEnsureRepoKind)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var a hostclient.DevboxEnsureRepoArgs
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				t.Fatal(err)
			}
			out = append(out, a)
		}
		return out
	}
	tick := func(d time.Duration) {
		t.Helper()
		now = now.Add(d)
		f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'devbox-drain-1'`, now)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tick(0)
	tick(30 * time.Second)
	want := hostclient.DevboxEnsureRepoArgs{Repo: "org/want", Directory: "/home/someone/dev/alias/want"}
	if got := clones(); len(got) != 1 || got[0] != want {
		t.Fatalf("clones = %+v, want one of %+v", got, want)
	}
	// A failed clone is tried again later, not every tick, and leaves the box ready.
	f.exec(`UPDATE commands SET status = 'failed', error = 'no access', finished_at = $1 WHERE host = 'devbox-drain-1' AND kind = $2`, now, hostclient.DevboxEnsureRepoKind)
	tick(30 * time.Second)
	if got := clones(); len(got) != 1 {
		t.Errorf("retried at once: %+v", got)
	}
	tick(10 * time.Minute)
	if got := clones(); len(got) != 2 {
		t.Errorf("never retried: %+v", got)
	}
	if b := f.box(id); b.state != "ready" || b.lastErr != "" {
		t.Errorf("box = %+v", b)
	}
}

// With a long queue the detector prefers a bigger box, but takes the usual size when the market
// has none that big, instead of proposing nothing.
func TestDetectorFallsBackToTheUsualSizeWhenNoHeavyListing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0.Add(time.Hour)
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.MaxRAMGiB = 64
	_, det := newTestDetector(f, fp, &fakePush{}, &now)
	for range 6 {
		f.queueForBox(now.Add(-20 * time.Minute))
	}
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 || props[0].Spec.RAMGiB != 64 {
		t.Fatalf("proposals = %+v, err = %v; want one 64 GiB box", props, err)
	}
	var asked []int
	for _, q := range fp.QuoteReqs() {
		asked = append(asked, q.MinRAMGiB)
	}
	if !slices.Equal(asked, []int{128, 64}) {
		t.Errorf("asked for %v GiB", asked)
	}
}

// A size the person saved is what they want: nothing smaller is proposed in its place.
func TestDetectorKeepsASavedSizeWhenNothingMatches(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0.Add(time.Hour)
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.MaxRAMGiB = 64
	_, det := newTestDetector(f, fp, &fakePush{}, &now)
	ram := 128
	if err := det.SaveQuoteDefaults(ctx, f.accountID, "someone", devbox.QuoteOverrides{MinRAMGiB: &ram}); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		f.queueForBox(now.Add(-20 * time.Minute))
	}
	if props, err := det.Detect(ctx); !errors.Is(err, devbox.ErrNoListing) || len(props) != 0 {
		t.Fatalf("proposals = %+v, err = %v", props, err)
	}
}
