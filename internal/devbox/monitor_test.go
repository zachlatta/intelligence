package devbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// The Robot provider reports each provisioning step, in order, before it starts it.
func TestRobotCreateReportsEachStep(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	var (
		mu    sync.Mutex
		steps []string
	)
	ordered := false
	req := devbox.CreateReq{HostName: "devbox-steps-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour),
		OnOrdered: func(context.Context, devbox.InstanceRef) error { ordered = true; return nil },
		OnStep: func(_ context.Context, step, detail string) {
			mu.Lock()
			defer mu.Unlock()
			if step == "rescue" && !ordered {
				t.Error("rescue step before OnOrdered")
			}
			if step == "install" && box.installCmd != "" {
				t.Error("install step after the install ran")
			}
			if detail == "" {
				t.Errorf("step %s has no detail", step)
			}
			steps = append(steps, step)
		}}
	if _, err := p.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want := []string{"order", "robot_ready", "rescue", "install", "reboot", "unlock", "connect"}
	if !slices.Equal(steps, want) {
		t.Errorf("steps = %v, want %v", steps, want)
	}
}

// OnStep persists the step on the instance and in its history, and OnOrdered moves the box to
// bootstrapping; every state change lands in the history too.
func TestProvisionRecordsStepsAndHistory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fake := devbox.NewFakeProvider("hetzner_auction")
	clock := t0
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: func() time.Time { return clock }}
	fake.SetCreateHook(func(ctx context.Context, req devbox.CreateReq) error {
		req.OnStep(ctx, "order", "ordering listing 1000006")
		req.OnStep(ctx, "robot_ready", "waiting for Robot")
		if err := req.OnOrdered(ctx, devbox.InstanceRef{ProviderInstanceID: "2300101", IP: "192.0.2.9"}); err != nil {
			return err
		}
		req.OnStep(ctx, "rescue", "server 2300101")
		req.OnStep(ctx, "install", "image abcdef")
		return nil
	})
	inst, err := rec.Provision(ctx, f.accountID, "devbox-hist-1", devbox.Spec{Provider: fake.Name(), HourlyUSD: 0.18, MonthlyUSD: 100}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var state, step string
	var stepAt *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, step, step_at FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &step, &stepAt); err != nil {
		t.Fatal(err)
	}
	if state != "bootstrapping" || step != "install" || stepAt == nil || !stepAt.Equal(t0) {
		t.Errorf("state=%q step=%q step_at=%v, want bootstrapping install %v", state, step, stepAt, t0)
	}

	// Ready, then idle teardown to deleted: each state change is in the history.
	f.markReady("devbox-hist-1", t0.Add(10*time.Minute))
	clock = t0.Add(10 * time.Minute)
	rec.IdleTimeout = time.Hour
	for _, at := range []time.Duration{11 * time.Minute, 67 * time.Minute, 72 * time.Minute, 73 * time.Minute, 74 * time.Minute} {
		clock = t0.Add(at)
		f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, "devbox-hist-1", clock)
		// it has no sessions to lose, so its teardown adds no line about them
		f.exec(`UPDATE devbox_instances SET session_files = 0, session_files_at = $2 WHERE id = $1`, inst.ID, clock)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
	}
	got := eventsOf(t, f, inst.ID)
	want := []string{
		"provisioning/",
		"provisioning/order",
		"provisioning/robot_ready",
		"bootstrapping/",
		"bootstrapping/rescue",
		"bootstrapping/install",
		"ready/",
		"draining/",
		"wiping/",
		"deleting/",
		"deleted/",
	}
	if !slices.Equal(got, want) {
		t.Errorf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM devbox_instance_events WHERE instance_id = $1 AND step = 'order'`, inst.ID).Scan(&detail); err != nil || detail != "ordering listing 1000006" {
		t.Errorf("order detail = %q (%v)", detail, err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM devbox_instance_events WHERE instance_id = $1 AND state = 'wiping' AND step = ''`, inst.ID).Scan(&detail); err != nil || detail != "idle" {
		t.Errorf("wiping detail = %q (%v), want the delete reason", detail, err)
	}
}

// A step reported after the box left provisioning (its timeout took it over) changes nothing.
func TestStepAfterTeardownIsIgnored(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: func() time.Time { return t0 }}
	fake.SetCreateHook(func(ctx context.Context, req devbox.CreateReq) error {
		if _, err := f.d.Owner.Exec(ctx, `UPDATE devbox_instances SET state = 'wiping' WHERE id = $1`, req.DevboxID); err != nil {
			return err
		}
		req.OnStep(ctx, "unlock", "late")
		return errors.New("stop")
	})
	inst, err := rec.Provision(ctx, f.accountID, "devbox-late-1", devbox.Spec{Provider: fake.Name(), HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err == nil {
		t.Fatalf("Provision = %+v, want the hook's error", inst)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_instance_events WHERE step = 'unlock'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("late step recorded %d times (%v)", n, err)
	}
}

// Each account reads only its own devboxes' history, through SQL.
func TestDevboxInstanceEventsAreAccountIsolated(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, created_at, hard_expires_at)
		VALUES ($1, 'devbox-mine-1', 'hetzner_auction', 0.18, $2, $3)`, f.accountID, t0, t0.Add(8*time.Hour))
	mine := dbtest.Reader(t, f.d, "seed-host")
	other := dbtest.Reader(t, f.d, "someone-elses-host")
	count := func(p interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, rel string) int {
		var n int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM `+rel).Scan(&n); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		return n
	}
	for _, rel := range []string{"devbox_instance_events", "devbox_status"} {
		if n := count(mine, rel); n != 1 {
			t.Errorf("owner reads %d rows of %s, want 1", n, rel)
		}
		if n := count(other, rel); n != 0 {
			t.Errorf("another account reads %d rows of %s, want 0", n, rel)
		}
	}
	if _, err := mine.Exec(ctx, `INSERT INTO devbox_instance_events (instance_id, account_id, state)
		SELECT id, account_id, 'ready' FROM devbox_instances`); err == nil {
		t.Error("the read-only role wrote a devbox event")
	}
}

// The reconciler's state changes and hourly accrual wake the account's devbox topic; a tick that
// changes nothing does not.
func TestReconcilerNotifiesDevboxTopic(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fake := devbox.NewFakeProvider("hetzner_auction")
	clock := t0
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: func() time.Time { return clock }}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-notify-1", devbox.Spec{Provider: fake.Name(), HourlyUSD: 0.18, MonthlyUSD: 100}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	topic := fleet.DevboxTopic(f.accountID)
	conn, err := f.d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN fleet`); err != nil {
		t.Fatal(err)
	}
	notified := func() bool {
		t.Helper()
		got := false
		for {
			wctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			n, err := conn.Conn().WaitForNotification(wctx)
			cancel()
			if err != nil {
				return got
			}
			if n.Payload == topic {
				got = true
			}
		}
	}

	// Connected: provisioning -> ready.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true WHERE name = $1`, inst.HostName, clock)
	_ = notified() // the update above is not the reconciler's
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if !notified() {
		t.Error("ready did not notify")
	}

	// Busy and nothing changed: no wake.
	f.insertRun(inst.HostName, "running", clock)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	_ = notified()
	clock = clock.Add(time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, inst.HostName, clock)
	_ = notified()
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if notified() {
		t.Error("a tick that changed nothing notified")
	}

	// An hour later the accrual moves: wake.
	clock = t0.Add(61 * time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, inst.HostName, clock)
	_ = notified()
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if !notified() {
		t.Error("accrued_usd moving did not notify")
	}
}

func eventsOf(t *testing.T, f *fixture, id string) []string {
	t.Helper()
	rows, err := f.d.Owner.Query(context.Background(), `SELECT state || '/' || step FROM devbox_instance_events WHERE instance_id = $1 ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}
