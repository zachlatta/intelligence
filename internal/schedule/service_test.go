package schedule

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// clock is a settable time for the engine and the service.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.t = t }

type fixture struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	svc      *Service
	clock    *clock
	account  int64
	other    int64
	workflow string // fixed-project workflow on host-1
	matcher  string // match-project workflow on host-1
	roles    *db.AccountRoles
	reader   map[int64]string // each account's read-only role
}

var browser = Actor{Browser: true, Name: "alice"}
var agent = Actor{Name: "host-1"}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureOn(t, dbtest.New(t))
}

func newFixtureOn(t *testing.T, d dbtest.DB) *fixture {
	t.Helper()
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	store := accounts.New(d.Owner, roles)
	acct, err := store.Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.Create(ctx, "bob", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', $1, 'h1', now())`,
		`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-2', $1, 'h2', now())`,
	} {
		if _, err := d.Owner.Exec(ctx, q, acct.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('bobs-host', $1, 'hb', now())`, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, connected) VALUES ('host-1', now(), true), ('host-2', now(), true)`); err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
	eng := workflow.NewEngine(d.Owner, c.Now)
	def := func(project workflow.Project) workflow.Definition {
		return workflow.Definition{
			Host:    "host-1",
			Trigger: workflow.TriggerManual,
			Project: project,
			Orchestrator: workflow.Orchestrator{
				Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium", Instructions: "go",
			},
			Steps: []workflow.Step{{ID: "s1", Title: "Do", Kind: workflow.KindStep, Instructions: "do"}},
		}
	}
	fixed, err := eng.CreateWorkflow(ctx, acct.ID, "Scheduled task", "d", def(workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}))
	if err != nil {
		t.Fatal(err)
	}
	match, err := eng.CreateWorkflow(ctx, acct.ID, "Matcher", "d", def(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Model: "claude-opus-5-5", Instructions: "find it"}))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, ctx: ctx, pool: d.Owner, clock: c, account: acct.ID, other: other.ID, workflow: fixed, matcher: match,
		roles: roles, reader: map[int64]string{acct.ID: acct.Role, other.ID: other.Role},
		svc: &Service{DB: d.Owner, Engine: eng, Now: c.Now}}
}

func (f *fixture) create(actor Actor, spec Spec) string {
	f.t.Helper()
	if spec.WorkflowID == "" {
		spec.WorkflowID = f.workflow
	}
	if spec.Name == "" {
		spec.Name = "Daily briefing"
	}
	if spec.Input == "" {
		spec.Input = "Write the daily briefing."
	}
	id, err := f.svc.Create(f.ctx, f.account, actor, spec)
	if err != nil {
		f.t.Fatalf("create: %v", err)
	}
	return id
}

func (f *fixture) get(id string) Schedule {
	f.t.Helper()
	s, err := f.svc.Get(f.ctx, f.account, id)
	if err != nil {
		f.t.Fatalf("get %s: %v", id, err)
	}
	return s
}

func (f *fixture) tick() {
	f.t.Helper()
	if err := f.svc.Tick(f.ctx); err != nil {
		f.t.Fatalf("tick: %v", err)
	}
}

type firing struct{ kind, outcome, reason, run string }

func (f *fixture) firings(id string) []firing {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT kind, outcome, reason, coalesce(run_id::text, '') FROM workflow_schedule_firings WHERE schedule_id = $1 ORDER BY id`, id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []firing
	for rows.Next() {
		var x firing
		if err := rows.Scan(&x.kind, &x.outcome, &x.reason, &x.run); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, x)
	}
	return out
}

func (f *fixture) runs(id string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workflow_runs WHERE schedule_id = $1`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) finishRuns(id string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, `UPDATE workflow_runs SET status = 'succeeded' WHERE schedule_id = $1`, id); err != nil {
		f.t.Fatal(err)
	}
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Status != status {
		t.Fatalf("err = %v, want a %d", err, status)
	}
}

func TestCreateComputesNextSlotAndRefusesBadSchedules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 5 * * *", Timezone: "America/New_York"})
	s := f.get(id)
	if s.Status != StatusActive || s.NextFireAt == nil || !s.NextFireAt.Equal(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("status %s next %v, want active at 05:00 New York", s.Status, s.NextFireAt)
	}
	if s.CreatedBy != "browser:alice" || s.ApprovedAt == nil || s.Overlap != OverlapSkip || s.CatchUpSeconds != 3600 {
		t.Fatalf("defaults: %+v", s)
	}
	every := f.get(f.create(browser, Spec{Every: "30m"}))
	if every.NextFireAt == nil || !every.NextFireAt.Equal(f.clock.Now().Add(30*time.Minute)) {
		t.Fatalf("every 30m: next %v", every.NextFireAt)
	}

	for name, spec := range map[string]Spec{
		"no cadence":        {},
		"two cadences":      {Cron: "0 5 * * *", Every: "1h"},
		"bad cron":          {Cron: "61 * * * *"},
		"bad zone":          {Cron: "0 5 * * *", Timezone: "Mars/Olympus"},
		"zone without cron": {Every: "1h", Timezone: "UTC"},
		"too often":         {Every: "30s"},
		"past one-shot":     {At: ptr(f.clock.Now().Add(-time.Hour))},
		"bad overlap":       {Cron: "0 5 * * *", Overlap: "sometimes"},
		"foreign host":      {Cron: "0 5 * * *", Host: "bobs-host"},
		"zero max runs":     {Cron: "0 5 * * *", MaxRuns: ptr(0)},
		"expired":           {Cron: "0 5 * * *", ExpiresAt: ptr(f.clock.Now().Add(-time.Minute))},
		"unknown workflow":  {Cron: "0 5 * * *", WorkflowID: "00000000-0000-0000-0000-000000000000"},
		"blank input":       {Cron: "0 5 * * *", Input: "   "},
	} {
		spec.Name = "x"
		if spec.WorkflowID == "" {
			spec.WorkflowID = f.workflow
		}
		if spec.Input == "" {
			spec.Input = "do it"
		}
		if _, err := f.svc.Create(f.ctx, f.account, browser, spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Another account sees none of it.
	if _, err := f.svc.Get(f.ctx, f.other, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other account get: %v", err)
	}
	if err := f.svc.Pause(f.ctx, f.other, Actor{Browser: true, Name: "bob"}, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other account pause: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestTickStartsOneRunPerSlot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Name: "Feed picks", Cron: "0 */2 * * *", Timezone: "UTC", Input: "Pick the feed."})
	f.tick()
	if n := f.runs(id); n != 0 {
		t.Fatalf("fired before its slot: %d runs", n)
	}
	f.clock.Set(time.Date(2026, 12, 14, 10, 0, 5, 0, time.UTC))
	// Many server instances tick at once: the slot still starts one run.
	var wg sync.WaitGroup
	var failed atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.svc.Tick(f.ctx); err != nil {
				failed.Add(1)
				t.Errorf("tick: %v", err)
			}
		}()
	}
	wg.Wait()
	f.tick()
	if n := f.runs(id); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
	fs := f.firings(id)
	if len(fs) != 1 || fs[0].outcome != "started" || fs[0].kind != "scheduled" || fs[0].run == "" {
		t.Fatalf("firings %+v", fs)
	}
	var title, input string
	if err := f.pool.QueryRow(f.ctx, `SELECT title, input FROM workflow_runs WHERE id = $1`, fs[0].run).Scan(&title, &input); err != nil {
		t.Fatal(err)
	}
	if title != "Feed picks" || !strings.HasPrefix(input, "Pick the feed.") || !strings.Contains(input, "Intelligence schedule "+id) || !strings.Contains(input, "2026-12-14T10:00:00Z") {
		t.Fatalf("title %q input %q", title, input)
	}
	s := f.get(id)
	if s.FiredCount != 1 || s.NextFireAt == nil || !s.NextFireAt.Equal(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("after firing: %+v", s)
	}
}

func TestOverlapPolicies(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	skip := f.create(browser, Spec{Name: "skip", Every: "1h"})
	queue := f.create(browser, Spec{Name: "queue", Every: "1h", Overlap: OverlapQueue})
	allow := f.create(browser, Spec{Name: "allow", Every: "1h", Overlap: OverlapAllow})
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick() // every first run is still live

	if fs := f.firings(skip); len(fs) != 2 || fs[1].outcome != "skipped" || !strings.Contains(fs[1].reason, "still") || f.runs(skip) != 1 {
		t.Fatalf("skip: %+v runs %d", fs, f.runs(skip))
	}
	if f.runs(allow) != 2 {
		t.Fatalf("allow: runs %d, want 2", f.runs(allow))
	}
	var status string
	if err := f.pool.QueryRow(f.ctx, `SELECT status FROM workflow_runs WHERE schedule_id = $1 ORDER BY created_at DESC, id LIMIT 1`, queue).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var deps int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workflow_run_dependencies d JOIN workflow_runs r ON r.id = d.run_id WHERE r.schedule_id = $1`, queue).Scan(&deps); err != nil {
		t.Fatal(err)
	}
	if f.runs(queue) != 2 || status != workflow.WaitingDependency || deps != 1 {
		t.Fatalf("queue: runs %d, newest %s, deps %d", f.runs(queue), status, deps)
	}

	// Once the run is over, the next slot starts again.
	f.finishRuns(skip)
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if f.runs(skip) != 2 {
		t.Fatalf("skip after finish: runs %d", f.runs(skip))
	}
}

func TestLateSlotsCoalesceOrAreMissed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "10m", CatchUp: "1h"})
	// The server was down for 35 minutes: three slots passed, one run starts.
	f.clock.Set(f.clock.Now().Add(35 * time.Minute))
	f.tick()
	if n := f.runs(id); n != 1 {
		t.Fatalf("runs after 35m down = %d, want 1", n)
	}
	if fs := f.firings(id); len(fs) != 1 || !strings.Contains(fs[0].reason, "2 earlier") {
		t.Fatalf("coalesced firing %+v", fs)
	}
	if s := f.get(id); !s.NextFireAt.After(f.clock.Now()) {
		t.Fatalf("next %v not after now", s.NextFireAt)
	}
	f.finishRuns(id)

	// Down for three hours, the newest slot is still recent: it runs, standing for the others.
	f.clock.Set(f.clock.Now().Add(3 * time.Hour))
	f.tick()
	if n := f.runs(id); n != 2 {
		t.Fatalf("runs after 3h down = %d, want 2", n)
	}

	// A daily slot three hours late is past its one-hour catch-up: nothing runs, the miss is
	// recorded, and the schedule waits for tomorrow's slot.
	daily := f.create(browser, Spec{Cron: "0 13 * * *"})
	f.clock.Set(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
	f.tick()
	fs := f.firings(daily)
	if n := f.runs(daily); n != 0 || len(fs) != 1 || fs[0].outcome != "missed" || !strings.Contains(fs[0].reason, "3h late") {
		t.Fatalf("runs %d firings %+v", n, fs)
	}
	if s := f.get(daily); s.Status != StatusActive || !s.NextFireAt.Equal(time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("after a miss: %+v", s)
	}
}

func TestBoundsEndSchedules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	two := f.create(browser, Spec{Every: "1h", MaxRuns: ptr(2), Overlap: OverlapAllow})
	once := f.create(browser, Spec{At: ptr(f.clock.Now().Add(90 * time.Minute))})
	expiring := f.create(browser, Spec{Every: "1h", ExpiresAt: ptr(f.clock.Now().Add(150 * time.Minute)), Overlap: OverlapAllow})
	for range 4 {
		f.clock.Set(f.clock.Now().Add(time.Hour))
		f.tick()
	}
	for _, tt := range []struct {
		id   string
		runs int
	}{{two, 2}, {once, 1}, {expiring, 2}} {
		s := f.get(tt.id)
		if s.Status != StatusEnded || s.NextFireAt != nil || s.EndReason == "" || f.runs(tt.id) != tt.runs {
			t.Errorf("%s: status %s next %v reason %q runs %d, want ended with %d runs", tt.id, s.Status, s.NextFireAt, s.EndReason, f.runs(tt.id), tt.runs)
		}
		var rows int
		var reason string
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*), coalesce(max(summary->>'reason'), '') FROM audit_events
			WHERE action = 'workflow_schedule.auto_end' AND object_id = $1 AND actor_kind = 'server' AND account_id = $2`, tt.id, f.account).Scan(&rows, &reason); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || reason != s.EndReason {
			t.Errorf("%s: %d rows say the scheduler ended it, because %q; want 1, because %q", tt.id, rows, reason, s.EndReason)
		}
	}
}

// TestUpdatesSayWhatChanged: every field an edit changes is named, and one that holds no words is
// shown before and after.
func TestUpdatesSayWhatChanged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h"})
	for _, tt := range []struct {
		patch                 Patch
		fields, before, after string
	}{
		{Patch{Input: ptr("SECRET WORDS")}, "input", "", ""},
		{Patch{Overlap: ptr(OverlapQueue), MaxRuns: ptr(7)}, "maxRuns,overlap", "skip/none/scheduled", "queue/7/scheduled"},
		{Patch{QueuePriority: ptr(QueuePriorityNormal)}, "queuePriority", "queue/7/scheduled", "queue/7/normal"},
		{Patch{QueuePriority: ptr(QueuePriorityNormal)}, "", "queue/7/normal", "queue/7/normal"},
		{Patch{Every: ptr("2h")}, "everySeconds", "", ""},
	} {
		if err := f.svc.Update(f.ctx, f.account, browser, id, tt.patch); err != nil {
			t.Fatal(err)
		}
		var fields, before, after, all string
		if err := f.pool.QueryRow(f.ctx, `SELECT coalesce((SELECT string_agg(c, ',') FROM jsonb_array_elements_text(summary->'changed_fields') c), ''),
				concat_ws('/', summary->'before'->>'overlap', coalesce(summary->'before'->>'max_runs', 'none'), summary->'before'->>'queue_priority'),
				concat_ws('/', summary->'after'->>'overlap', coalesce(summary->'after'->>'max_runs', 'none'), summary->'after'->>'queue_priority'), summary::text
			FROM audit_events WHERE action = 'workflow_schedule.update' AND object_id = $1 ORDER BY id DESC LIMIT 1`, id).Scan(&fields, &before, &after, &all); err != nil {
			t.Fatal(err)
		}
		if fields != tt.fields || strings.Contains(all, "SECRET WORDS") {
			t.Errorf("changed %q, want %q, in %s", fields, tt.fields, all)
		}
		if tt.before != "" && (before != tt.before || after != tt.after) {
			t.Errorf("before %q after %q, want %q and %q", before, after, tt.before, tt.after)
		}
	}
}

// What a host key (an agent) may do: create and change, but nothing fires until Zach approves it
// in a browser; narrowing (pause, delete) is always fine; it may resume or run now only what he
// approved.
func TestHostKeySchedulesWaitForBrowserApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(agent, Spec{Every: "1h"})
	s := f.get(id)
	if s.Status != StatusPendingApproval || s.NextFireAt != nil || s.CreatedBy != "host:host-1" || s.ApprovedAt != nil {
		t.Fatalf("host-made schedule: %+v", s)
	}
	f.clock.Set(f.clock.Now().Add(2 * time.Hour))
	f.tick()
	if f.runs(id) != 0 {
		t.Fatal("a pending schedule fired")
	}
	_, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil)
	wantStatus(t, err, 403)
	wantStatus(t, f.svc.Approve(f.ctx, f.account, agent, id), 403)
	wantStatus(t, f.svc.Resume(f.ctx, f.account, agent, id, nil), 403)

	if err := f.svc.Approve(f.ctx, f.account, browser, id); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusActive || s.NextFireAt == nil || s.ApprovedBy != "alice" {
		t.Fatalf("approved: %+v", s)
	}
	// Approved: the agent may run it now, pause it and resume it.
	run, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil)
	if err != nil || run == "" {
		t.Fatalf("run now: %q %v", run, err)
	}
	if fs := f.firings(id); len(fs) != 1 || fs[0].kind != "manual" || fs[0].run != run {
		t.Fatalf("manual firing %+v", fs)
	}
	// Run now again while that run is live: skip says so instead of starting another.
	_, err = f.svc.RunNow(f.ctx, f.account, browser, id, nil)
	wantStatus(t, err, 409)
	if err := f.svc.Pause(f.ctx, f.account, agent, id); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusPaused || s.NextFireAt != nil {
		t.Fatalf("paused: %+v", s)
	}
	if err := f.svc.Resume(f.ctx, f.account, agent, id, nil); err != nil {
		t.Fatal(err)
	}
	// Any change by a host key goes back for approval.
	if err := f.svc.Update(f.ctx, f.account, agent, id, Patch{Input: ptr("Something else entirely.")}); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusPendingApproval || s.Input != "Something else entirely." || s.ApprovedAt != nil || s.UpdatedBy != "host:host-1" {
		t.Fatalf("after host update: %+v", s)
	}
	// A browser change applies, but approval stays an explicit act; approved, it fires again.
	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{Cron: ptr("0 6 * * *"), Timezone: ptr("America/New_York")}); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusPendingApproval {
		t.Fatalf("browser edit of a pending schedule: %s, want still pending", s.Status)
	}
	if err := f.svc.Approve(f.ctx, f.account, browser, id); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusActive || s.Cron != "0 6 * * *" || s.EverySeconds != nil || s.NextFireAt == nil {
		t.Fatalf("after browser update: %+v", s)
	}
	if err := f.svc.Delete(f.ctx, f.account, agent, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(f.ctx, f.account, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	var kept int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND schedule_id IS NULL`, run).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("the run should outlive its schedule: %d %v", kept, err)
	}
}

func TestRefusedFiringsAreRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// host-1 does not report /w/nowhere, so the engine refuses each run; the schedule goes on.
	id := f.create(browser, Spec{WorkflowID: f.matcher, Repo: "/w/nowhere", Every: "1h"})
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	fs := f.firings(id)
	if len(fs) != 1 || fs[0].outcome != "refused" || !strings.Contains(fs[0].reason, "/w/nowhere") || f.runs(id) != 0 {
		t.Fatalf("firings %+v", fs)
	}
	if s := f.get(id); s.Status != StatusActive {
		t.Fatalf("status %s, want active", s.Status)
	}

	// Its workflow deleted, the schedule ends.
	gone := f.create(browser, Spec{Every: "1h"})
	if err := f.svc.Engine.DeleteWorkflow(f.ctx, f.account, f.workflow); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if s := f.get(gone); s.Status != StatusEnded || !strings.Contains(s.EndReason, "workflow") {
		t.Fatalf("after workflow deleted: %+v", s)
	}
}

func TestOrchestratorOverrideAndPlacementReachTheRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", Host: "host-2", Provider: "codex", Model: "gpt-6.2-sol"})
	// A fixed-project run goes to another host only when that host reports the directory.
	if _, err := f.pool.Exec(f.ctx, `UPDATE hosts SET projects = '[{"kind":"git","directory":"/w/app","name":"app"}]' WHERE name = 'host-2'`); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	var host, provider, model string
	if err := f.pool.QueryRow(f.ctx, `SELECT host, orchestrator_provider, orchestrator_model FROM workflow_runs WHERE schedule_id = $1`, id).Scan(&host, &provider, &model); err != nil {
		t.Fatalf("%v (firings %+v)", err, f.firings(id))
	}
	if host != "host-2" || provider != "codex" || model != "gpt-6.2-sol" {
		t.Fatalf("run host %s orchestrator %s/%s", host, provider, model)
	}
}

// TestUpdateKeepsTheTimeZoneUnlessTheCadenceLeavesCron: a new cron keeps the schedule's zone, a
// zone alone moves a cron schedule, and only every or at clear it.
func TestUpdateKeepsTheTimeZoneUnlessTheCadenceLeavesCron(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 5 * * *", Timezone: "America/New_York"})
	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{Cron: ptr("0 6 * * *")}); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Cron != "0 6 * * *" || s.Timezone != "America/New_York" {
		t.Fatalf("new cron: cron %q zone %q, want the zone kept", s.Cron, s.Timezone)
	}
	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{Timezone: ptr("Europe/London")}); err != nil {
		t.Fatal(err)
	}
	s := f.get(id)
	if s.Cron != "0 6 * * *" || s.Timezone != "Europe/London" {
		t.Fatalf("zone alone: cron %q zone %q", s.Cron, s.Timezone)
	}
	if s.NextFireAt == nil || s.NextFireAt.In(mustZone(t, "Europe/London")).Hour() != 6 {
		t.Fatalf("zone alone: next slot %v, want 06:00 in London", s.NextFireAt)
	}
	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{Every: ptr("2h")}); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Cron != "" || s.Timezone != "" || s.EverySeconds == nil {
		t.Fatalf("every: cron %q zone %q every %v, want the zone cleared", s.Cron, s.Timezone, s.EverySeconds)
	}
	// A zone on a schedule that is not cron is refused, not ignored.
	wantStatus(t, f.svc.Update(f.ctx, f.account, browser, id, Patch{Timezone: ptr("Europe/London")}), 400)
}

// TestAHostCanStageAPausedScheduleForApproval: a host key makes a schedule paused; it fires
// nothing and the host cannot resume it until a browser approves it, and approval keeps it paused,
// so the host can resume it at the moment it chooses (a cutover from another scheduler).
func TestAHostCanStageAPausedScheduleForApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(agent, Spec{Every: "1h", Paused: true})
	if s := f.get(id); s.Status != StatusPaused || s.ApprovedAt != nil || s.NextFireAt != nil {
		t.Fatalf("staged: %+v", s)
	}
	wantStatus(t, f.svc.Resume(f.ctx, f.account, agent, id, nil), 403)
	_, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil)
	wantStatus(t, err, 403)
	f.clock.Set(f.clock.Now().Add(3 * time.Hour))
	f.tick()
	if f.runs(id) != 0 {
		t.Fatal("a staged schedule fired")
	}
	if err := f.svc.Approve(f.ctx, f.account, browser, id); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusPaused || s.ApprovedAt == nil || s.ApprovedBy != "alice" || s.NextFireAt != nil {
		t.Fatalf("approved stays paused: %+v", s)
	}
	if err := f.svc.Resume(f.ctx, f.account, agent, id, nil); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusActive || s.NextFireAt == nil {
		t.Fatalf("resumed: %+v", s)
	}
}

// A schedule may not name a burst devbox: refused when it is made or changed, and when a slot of one
// already set to it comes due.
func TestAScheduleMayNotUseABurstDevbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", Host: "host-2"})
	if _, err := f.pool.Exec(f.ctx, `UPDATE hosts SET ephemeral = true WHERE name = 'host-2'`); err != nil {
		t.Fatal(err)
	}
	spec := Spec{WorkflowID: f.workflow, Name: "Daily", Input: "Go.", Every: "1h", Host: "host-2"}
	_, err := f.svc.Create(f.ctx, f.account, browser, spec)
	wantStatus(t, err, 400)
	if !strings.Contains(err.Error(), "a schedule cannot use host-2") || !strings.Contains(err.Error(), "no PDW or vault login") {
		t.Fatalf("refusal: %v", err)
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	fs := f.firings(id)
	if len(fs) != 1 || fs[0].outcome != "refused" || !strings.Contains(fs[0].reason, "a schedule cannot use host-2") || f.runs(id) != 0 {
		t.Fatalf("firings %+v, %d runs", fs, f.runs(id))
	}
}

// waitForLockWaiters returns once n of the test database's backends wait on a lock. Each of calls has
// the result of a call that is to wait on one: a call that ends instead fails the test at once, with
// its error. However slow the machine is, the test's own deadline is the only limit.
func (f *fixture) waitForLockWaiters(n int, calls ...<-chan error) {
	f.t.Helper()
	deadline, limited := f.t.Deadline()
	deadline = deadline.Add(-10 * time.Second) // to say so before the test binary is stopped
	for f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) < n {
		for i, call := range calls {
			select {
			case err := <-call:
				f.t.Fatalf("call %d of %d ended before %d backends waited on a lock: %v", i+1, len(calls), n, err)
			default:
			}
		}
		if limited && time.Now().After(deadline) {
			f.t.Fatalf("fewer than %d backends wait on a lock", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A start holds its schedule's row while it waits for the host's queue lock. A queue pass that has
// that lock and writes one of the schedule's runs twice (its memory estimate, then why it waits)
// makes Postgres check the run's schedule again, so it must not wait for the start.
func TestScheduledStartAndQueuePassDoNotDeadlock(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"slot", "run now"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			id := f.create(browser, Spec{Every: "1h", Overlap: OverlapAllow, Host: "host-1"})
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE hosts SET intermittent = true, stream_id = NULL WHERE name = 'host-1'`) // away: its runs stay queued
			f.hour()
			run := f.firings(id)[0].run
			exec(`UPDATE workflow_runs SET estimated_memory_bytes = 1, queue_reason = '' WHERE id = $1 AND status = 'queued'`, run)

			hold, err := f.pool.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback(f.ctx) }()
			if _, err := hold.Exec(f.ctx, `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, run); err != nil {
				t.Fatal(err)
			}
			passed := make(chan error, 1)
			go func() { passed <- f.svc.Engine.StartQueued(f.ctx) }()
			f.waitForLockWaiters(1, passed) // the pass has the queue lock and waits for the run
			started := make(chan error, 1)
			if how == "slot" {
				f.clock.Set(f.clock.Now().Add(time.Hour))
				go func() { started <- f.svc.Tick(f.ctx) }()
			} else {
				go func() {
					_, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil)
					started <- err
				}()
			}
			f.waitForLockWaiters(2, passed, started) // the start has the schedule and waits for the queue lock
			if err := hold.Rollback(f.ctx); err != nil {
				t.Fatal(err)
			}

			if err := <-passed; err != nil {
				t.Errorf("queue pass: %v", err)
			}
			if err := <-started; err != nil {
				t.Errorf("start: %v", err)
			}
			if n := f.count(`SELECT count(*) FROM workflow_runs WHERE id = '` + run + `' AND queue_reason <> ''`); n != 1 {
				t.Error("the pass did not write the run")
			}
			if n := f.runs(id); n != 2 {
				t.Errorf("%d runs, want 2", n)
			}
		})
	}
}

func (f *fixture) containerWorkflow() string {
	f.t.Helper()
	f.svc.Engine.ContainerRuntime = true
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), runtime = 'container', arch = 'amd64', cpus = 8, mem_total = 34359738368, disk_of = 'docker',
		disk_total = 1099511627776, disk_free = 1099511627776, docker_version = '27.3.1', capacity_at = now() WHERE name = 'host-1'`)
	wf, err := f.svc.Engine.CreateWorkflow(f.ctx, f.account, "V2 task", "d", workflow.Definition{
		Runtime: workflow.RuntimeV2, Trigger: workflow.TriggerManual,
		Project:      workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/acme/app"},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium", Instructions: "go"},
		Steps:        []workflow.Step{{ID: "s1", Title: "Do", Kind: workflow.KindStep, Instructions: "do"}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return wf
}

// A slot that fires while its V2 workflow is being saved waits for the save, and its run is still
// told how a V2 run ends the schedule.
func TestV2SlotDuringAWorkflowSaveIsToldTheV2End(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	wf := f.containerWorkflow()
	id := f.create(browser, Spec{WorkflowID: wf, Every: "1h", RunsMayEnd: true})

	save, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = save.Rollback(f.ctx) }()
	for _, sql := range []string{
		`UPDATE workflows SET version = 2 WHERE id = $1`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
			SELECT workflow_id, 2, account_id, definition, now() FROM workflow_versions WHERE workflow_id = $1`,
	} {
		if _, err := save.Exec(f.ctx, sql, wf); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	ticked := make(chan error, 1)
	go func() { ticked <- f.svc.Tick(f.ctx) }()
	f.waitForLockWaiters(1, ticked)
	if err := save.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-ticked; err != nil {
		t.Fatal(err)
	}
	var input, runtime string
	var version int
	if err := f.pool.QueryRow(f.ctx, `SELECT input, runtime, version FROM workflow_runs WHERE schedule_id = $1`, id).Scan(&input, &runtime, &version); err != nil {
		t.Fatalf("%v; firings %+v", err, f.firings(id))
	}
	if runtime != workflow.RuntimeContainer || version != 2 {
		t.Errorf("the run is on %s, version %d; want V2 on version 2", runtime, version)
	}
	if !strings.Contains(input, "intelligence schedule end "+id) || strings.Contains(input, "schedule delete "+id) {
		t.Errorf("the V2 run is told: %s", input)
	}
}

// TestAnEndedScheduleIsRunByHandOnlyInTheBrowser: a host's key runs an approved schedule by hand until it
// ends; after that only a browser does, and resuming it gives the key its run back.
func TestAnEndedScheduleIsRunByHandOnlyInTheBrowser(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", MaxRuns: ptr(1), Overlap: OverlapAllow})
	if _, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil); err != nil {
		t.Fatalf("a host key's run of an active schedule: %v", err)
	}
	if err := f.svc.Pause(f.ctx, f.account, agent, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil); err != nil {
		t.Fatalf("a host key's run of a paused schedule: %v", err)
	}
	if err := f.svc.Resume(f.ctx, f.account, agent, id, nil); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if s := f.get(id); s.Status != StatusEnded {
		t.Fatalf("after its only run the schedule is %s", s.Status)
	}
	before := f.runs(id)
	_, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil)
	wantStatus(t, err, 409)
	if err != nil && !strings.Contains(err.Error(), "ended") {
		t.Errorf("refusal %q does not say it ended", err)
	}
	if n := f.runs(id); n != before {
		t.Errorf("a refused run started %d", n-before)
	}
	if _, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil); err != nil {
		t.Errorf("a browser's run of an ended schedule: %v", err)
	}
	if s := f.get(id); s.Status != StatusEnded {
		t.Errorf("a run by hand left the schedule %s", s.Status)
	}
	f.ok(f.svc.Update(f.ctx, f.account, browser, id, Patch{MaxRuns: ptr(5)}))
	f.ok(f.svc.Resume(f.ctx, f.account, browser, id, nil))
	if _, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil); err != nil {
		t.Errorf("a host key's run of the resumed schedule: %v", err)
	}
}

// TestAScheduleOutOfSlotsIsRunByHandOnlyInTheBrowser: a paused schedule that could not resume, for its expiry,
// its runs or its slots, is run by hand only in a browser, as one that has ended is; so is an active one from
// its expiry on, before the clock gets to it. Within its bounds a paused one still takes a host key's run.
func TestAScheduleOutOfSlotsIsRunByHandOnlyInTheBrowser(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		spec   func(now time.Time) Spec
		active bool
		tick   bool // its slots fire, while it is active
		patch  *Patch
		says   string
	}{
		"paused past its expiry": {says: "expired at", spec: func(now time.Time) Spec {
			return Spec{Every: "1h", ExpiresAt: ptr(now.Add(90 * time.Minute))}
		}},
		"active past its expiry": {says: "expired at", active: true, spec: func(now time.Time) Spec {
			return Spec{Every: "1h", ExpiresAt: ptr(now.Add(90 * time.Minute))}
		}},
		"paused with its runs used up": {says: "maxRuns", tick: true, patch: &Patch{MaxRuns: ptr(1)}, spec: func(time.Time) Spec {
			return Spec{Every: "1h", MaxRuns: ptr(5)}
		}},
		"paused past its only slot": {says: "only slot", spec: func(now time.Time) Spec { return Spec{At: ptr(now.Add(30 * time.Minute))} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			spec := tc.spec(f.clock.Now())
			spec.Overlap = OverlapAllow
			id := f.create(browser, spec)
			if tc.tick {
				f.clock.Set(f.clock.Now().Add(time.Hour))
				f.tick()
			}
			if !tc.active {
				f.ok(f.svc.Pause(f.ctx, f.account, agent, id))
			}
			if _, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil); err != nil {
				t.Fatalf("a host key's run within the bounds: %v", err)
			}
			if tc.patch != nil {
				f.ok(f.svc.Update(f.ctx, f.account, browser, id, *tc.patch))
			}
			f.clock.Set(f.clock.Now().Add(2 * time.Hour))
			was, before := f.get(id), f.runs(id)
			_, err := f.svc.RunNow(f.ctx, f.account, agent, id, nil)
			wantStatus(t, err, 409)
			if err != nil && !strings.Contains(err.Error(), tc.says) {
				t.Errorf("refusal %q does not say %q", err, tc.says)
			}
			if n := f.runs(id); n != before {
				t.Errorf("a refused run started %d", n-before)
			}
			if _, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil); err != nil {
				t.Errorf("a browser's run: %v", err)
			}
			if now := f.get(id); now.Status != was.Status {
				t.Errorf("runs by hand left the schedule %s, it was %s", now.Status, was.Status)
			}
		})
	}
}
