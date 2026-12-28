package devbox_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// slowWipeProvider's Wipe behaves like RobotProvider.Wipe against a real box: it takes minutes.
// It blocks until released (with release's result) or until its context ends.
type slowWipeProvider struct {
	*devbox.FakeProvider
	budget time.Duration

	mu      sync.Mutex
	calls   map[string]int
	release chan devbox.WipeResult
}

func newSlowWipe(budget time.Duration) *slowWipeProvider {
	return &slowWipeProvider{FakeProvider: devbox.NewFakeProvider("hetzner_auction"), budget: budget,
		calls: map[string]int{}, release: make(chan devbox.WipeResult, 1)}
}

func (s *slowWipeProvider) WipeBudget() time.Duration { return s.budget }

func (s *slowWipeProvider) Wipe(ctx context.Context, id string) (devbox.WipeResult, error) {
	s.mu.Lock()
	s.calls[id]++
	s.mu.Unlock()
	select {
	case res := <-s.release:
		return res, nil
	case <-ctx.Done():
		return devbox.WipeResult{}, ctx.Err()
	}
}

func (s *slowWipeProvider) wipeCalls(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[id]
}

// tickBudget bounds one tick like Run's 25 s. The tick must finish well inside it: a wipe that
// held the tick (one run inline on the tick's context) would block until the deadline. It is
// not scaled down, because Postgres in a loaded build (the Dockerfile's test stage) can take whole
// seconds per tick, and a tick cut off by its deadline does none of the work these tests check.
const tickBudget = 25 * time.Second

// tick runs one Reconcile bounded like Run's and fails if it errs or reaches its deadline, so
// a slow wipe cannot stall it and a slow database cannot silently skip its work.
func tick(t *testing.T, rec *devbox.Reconciler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tickBudget)
	defer cancel()
	start := time.Now()
	err := rec.Reconcile(ctx)
	if ctx.Err() != nil {
		t.Fatalf("Reconcile reached its %s deadline after %s: a slow wipe stalled the tick (err %v)", tickBudget, time.Since(start), err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A wipe that outlasts the tick runs on its own, is not restarted while it runs, and its result
// is recorded and the box cancelled when it finishes.
func TestSlowWipeFinishesOutsideTheTick(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(d time.Duration) { mu.Lock(); now = t0.Add(d); mu.Unlock() }
	prov := newSlowWipe(10 * time.Minute)
	prov.Now = clock
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": prov}, Now: clock}
	inst, err := rec.Provision(context.Background(), f.accountID, "devbox-slow-1",
		devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, t0)
	id := inst.ProviderInstanceID

	set(time.Minute)
	tick(t, rec)
	set(61 * time.Minute) // idle teardown starts; the wipe takes longer than the tick
	tick(t, rec)
	for _, at := range []time.Duration{61*time.Minute + 30*time.Second, 62 * time.Minute, 65 * time.Minute} {
		set(at)
		tick(t, rec)
	}
	if n := prov.wipeCalls(id); n != 1 {
		t.Fatalf("Wipe calls while one is underway = %d, want 1 (no re-arming Rescue each tick)", n)
	}
	if state, _, _, _, _, _, _ := f.instanceRow(inst.ID); state != "wiping" {
		t.Fatalf("state during the wipe = %q", state)
	}
	if prov.DeleteCount(id) != 0 {
		t.Fatal("Delete before the wipe finished")
	}

	prov.release <- devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: t0.Add(66 * time.Minute)}
	waitUntil(t, "the finished wipe to be recorded and the box cancelled", func() bool { return prov.DeleteCount(id) == 1 })
	rec.WaitJobs()
	state, reason, method, wipeAt, deletedAt, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "idle" || method != devbox.WipeNVMeCrypto || wipeAt == nil || deletedAt == nil {
		t.Fatalf("after the wipe: state=%q reason=%q wipe=%q/%v deleted=%v", state, reason, method, wipeAt, deletedAt)
	}
}

// A wipe that never finishes ends at its budget, or at the hard cap, whichever is first: the
// crypto_erase_only fallback is recorded and the box cancelled by its hard cap.
func TestSlowWipeIsCancelledByTheHardCap(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(d time.Duration) { mu.Lock(); now = t0.Add(d); mu.Unlock() }
	prov := newSlowWipe(10 * time.Minute)
	prov.Now = clock
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": prov}, Now: clock}
	inst, err := rec.Provision(context.Background(), f.accountID, "devbox-slow-2",
		devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, t0)
	f.insertRun(inst.HostName, "running", t0) // never idle: only the hard cap ends it
	id := inst.ProviderInstanceID
	hard := inst.HardExpiresAt

	// The hard-cap teardown starts one wipe budget before the cap, so the box is cancelled by it.
	set(hard.Sub(t0) - 11*time.Minute)
	tick(t, rec)
	if state, _, _, _, _, _, _ := f.instanceRow(inst.ID); state != "ready" {
		t.Fatalf("state 11 min before the hard cap = %q, want ready", state)
	}
	for d := hard.Sub(t0) - 10*time.Minute; d <= hard.Sub(t0); d += 30 * time.Second {
		set(d)
		tick(t, rec)
	}
	waitUntil(t, "the box to be cancelled", func() bool { return prov.DeleteCount(id) == 1 })
	rec.WaitJobs()
	if n := prov.wipeCalls(id); n != 1 {
		t.Fatalf("Wipe calls = %d, want 1", n)
	}
	state, reason, method, wipeAt, deletedAt, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "hard_lifetime" || method != devbox.WipeCryptoEraseOnly || wipeAt == nil || deletedAt == nil {
		t.Fatalf("at the hard cap: state=%q reason=%q wipe=%q/%v deleted=%v", state, reason, method, wipeAt, deletedAt)
	}
	if deletedAt.After(hard) {
		t.Fatalf("deleted at %v, after the hard cap %v", deletedAt, hard)
	}
}

// The orphan sweep's wipe runs on its own too, once, and the orphan is cancelled when it ends.
func TestSlowOrphanWipe(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prov := newSlowWipe(10 * time.Minute)
	prov.Now = func() time.Time { return t0 }
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": prov},
		AlertAccountID: f.accountID, Push: &fakePush{}, Now: func() time.Time { return t0 }}
	prov.InjectOrphan(devbox.ProviderInstance{ProviderInstanceID: "orphan-slow", HostName: "devbox-orphan-slow",
		IP: "192.0.2.30", Managed: true})

	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), tickBudget)
		start := time.Now()
		err := rec.SweepOrphansNow(ctx)
		reached := ctx.Err() != nil
		cancel()
		if reached {
			t.Fatalf("sweep reached its %s deadline after %s: the orphan wipe stalled it (err %v)", tickBudget, time.Since(start), err)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := prov.wipeCalls("orphan-slow"); n != 1 {
		t.Fatalf("orphan Wipe calls = %d, want 1", n)
	}
	if prov.DeleteCount("orphan-slow") != 0 {
		t.Fatal("orphan deleted before its wipe ended")
	}
	prov.release <- devbox.WipeResult{Method: devbox.WipeNVMeUser, VerifiedAt: t0}
	waitUntil(t, "the orphan to be cancelled", func() bool { return prov.DeleteCount("orphan-slow") == 1 })
	rec.WaitJobs()
}

// RobotProvider's wipe budget is its own wipe job's timeout, so the reconciler waits for the
// whole Rescue wipe before falling back, and starts hard-cap teardowns that long before the cap.
func TestRobotWipeBudget(t *testing.T) {
	t.Parallel()
	if got := (&devbox.RobotProvider{}).WipeBudget(); got != devbox.DefaultRobotWipeTimeout {
		t.Fatalf("default WipeBudget = %s, want %s", got, devbox.DefaultRobotWipeTimeout)
	}
	if got := (&devbox.RobotProvider{WipeTimeout: 7 * time.Minute}).WipeBudget(); got != 7*time.Minute {
		t.Fatalf("WipeBudget with WipeTimeout 7m = %s", got)
	}
	var _ devbox.WipeBudgeter = &devbox.RobotProvider{}
}

// With a 20-minute wipe budget (Robot's), the hard-cap teardown starts at T-20 min, and the
// 15-minute warning comes 15 minutes before that teardown, counting down to it.
func TestHardCapWarningLeadsTheEarlyTeardown(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	prov := newSlowWipe(devbox.DefaultRobotWipeTimeout)
	prov.Now = func() time.Time { return now }
	push := &fakePush{}
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": prov},
		Push: push, Now: func() time.Time { return now }}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-warn-1",
		devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, t0)
	f.insertRun(inst.HostName, "running", t0)
	hard := inst.HardExpiresAt
	teardownAt := hard.Add(-devbox.DefaultRobotWipeTimeout)

	now = teardownAt.Add(-devbox.DefaultHardCapWarnLead - 30*time.Second) // T-35m30s: too early
	tick(t, rec)
	if got := push.records(); len(got) != 0 {
		t.Fatalf("warning before T-35 min: %+v", got)
	}
	now = teardownAt.Add(-devbox.DefaultHardCapWarnLead) // T-35 min
	tick(t, rec)
	got := push.records()
	if len(got) != 1 || !strings.Contains(got[0].Msg.Body, "in 15 min") || !strings.Contains(got[0].Msg.Body, "hard cap") {
		t.Fatalf("warning at T-35 min = %+v, want one saying 15 min", got)
	}
	if state, _, _, _, _, _, _ := f.instanceRow(inst.ID); state != "ready" {
		t.Fatalf("state at T-35 min = %q", state)
	}
	now = teardownAt.Add(-30 * time.Second)
	tick(t, rec)
	if state, _, _, _, _, _, _ := f.instanceRow(inst.ID); state != "ready" || len(push.records()) != 1 {
		t.Fatalf("at T-20m30s: state=%q pushes=%d, want ready and no second warning", state, len(push.records()))
	}
	now = teardownAt // T-20 min: teardown starts
	tick(t, rec)
	if state, reason, _, _, _, _, _ := f.instanceRow(inst.ID); state != "wiping" || reason != "hard_lifetime" {
		t.Fatalf("at T-20 min: state=%q reason=%q, want wiping/hard_lifetime", state, reason)
	}
	prov.release <- devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: now}
	waitUntil(t, "the box to be cancelled", func() bool { return prov.DeleteCount(inst.ProviderInstanceID) == 1 })
	rec.WaitJobs()
}
