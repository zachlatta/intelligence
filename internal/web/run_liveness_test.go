package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// livenessRun is a forged V2 container run on host-1 (launched, then marked container) whose
// container has reported ready.
type livenessRun struct {
	f   *stallFixture
	id  string
	key string
	ctr string
	gen int
}

func newLivenessRun(t *testing.T, f *stallFixture) *livenessRun {
	t.Helper()
	b := f.reset(t)
	run := launched(t, f, b, "c")
	forgeContainer(t, f, run)
	l := &livenessRun{f: f, id: run, key: keyOf(t, f.h, "host-1"), ctr: "ir-" + run[:8] + "-g0"}
	l.phase(t, "ready", http.StatusOK)
	return l
}

func (l *livenessRun) post(t *testing.T, path, body string, want int) map[string]any {
	t.Helper()
	rec := call(t, anon(l.f.h), http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + l.key})
	if rec.Code != want {
		t.Fatalf("POST %s %s: %d %s, want %d", path, body, rec.Code, rec.Body, want)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func (l *livenessRun) phase(t *testing.T, phase string, want int) {
	t.Helper()
	l.post(t, "/api/v2/runs/"+l.id+"/container", fmt.Sprintf(`{"container_id":%q,"generation":%d,"phase":%q}`, l.ctr, l.gen, phase), want)
}

// sample reports the container's cgroup CPU time as the host's minute sampler does.
func (l *livenessRun) sample(t *testing.T, usec int64, running bool, want int) map[string]any {
	t.Helper()
	return l.post(t, "/api/v2/runs/"+l.id+"/container/usage",
		fmt.Sprintf(`{"container_id":%q,"generation":%d,"running":%v,"cpu_usage_usec":%d}`, l.ctr, l.gen, running, usec), want)
}

func (l *livenessRun) state(t *testing.T) (status, liveness, errText string, idle bool) {
	t.Helper()
	if err := l.f.d.Owner.QueryRow(t.Context(), `SELECT status, liveness, error, idle_since IS NOT NULL FROM workflow_runs WHERE id = $1`, l.id).
		Scan(&status, &liveness, &errText, &idle); err != nil {
		t.Fatal(err)
	}
	return
}

// The host's minute CPU samples become the run container's rate and its last busy time; a sample
// from another host, an older generation or another container, or for a V1 run, is refused.
func TestRunContainerUsageRoute(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	out := l.sample(t, 1_000_000, true, http.StatusOK)
	if out["cpu_rate"] != nil || out["busy"] != false {
		t.Fatalf("first sample is a baseline: %v", out)
	}
	f.clock.Add(time.Minute)
	// 30 CPU-seconds in a minute: half a core.
	if out := l.sample(t, 31_000_000, true, http.StatusOK); out["cpu_rate"] != 0.5 || out["busy"] != true {
		t.Fatalf("busy sample: %v", out)
	}
	busyAt := f.clock.Now()
	f.clock.Add(time.Minute)
	// 0.6 CPU-seconds in a minute is 1% of a core: not busy, and the last busy time stays.
	if out := l.sample(t, 31_600_000, true, http.StatusOK); out["cpu_rate"] != 0.01 || out["busy"] != false {
		t.Fatalf("quiet sample: %v", out)
	}
	var rate float64
	var busy, sampled time.Time
	var running bool
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT cpu_rate, cpu_busy_at, cpu_sampled_at, running FROM containers WHERE run_id = $1`, l.id).
		Scan(&rate, &busy, &sampled, &running); err != nil {
		t.Fatal(err)
	}
	if rate != 0.01 || !busy.Equal(busyAt) || !sampled.Equal(f.clock.Now()) || !running {
		t.Fatalf("its container: rate %v busy %v sampled %v running %v", rate, busy, sampled, running)
	}
	// A counter that went backwards (the container restarted) is a new baseline.
	f.clock.Add(time.Minute)
	if out := l.sample(t, 5, true, http.StatusOK); out["cpu_rate"] != nil {
		t.Fatalf("restarted counter: %v", out)
	}

	// The read-only role sees it through run_liveness_at.
	code, r := sqlPost(t, f.h, q(`SELECT state, cpu_rate, phase FROM run_liveness_at('`+l.id+`', now())`))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][2] != "ready" {
		t.Fatalf("run_liveness_at: %d %+v", code, r)
	}

	l.sample(t, 1, true, http.StatusOK)
	bad := l.ctr
	l.ctr = "ir-other-g0"
	l.sample(t, 1, true, http.StatusConflict)
	l.ctr = bad
	l.post(t, "/api/v2/runs/"+l.id+"/container/usage", `{"container_id":"`+l.ctr+`","generation":0,"running":true,"cpu_usage_usec":-1}`, http.StatusBadRequest)
	l.post(t, "/api/v2/runs/"+l.id+"/container/usage", `{"container_id":"`+l.ctr+`","generation":1,"running":true,"cpu_usage_usec":1}`, http.StatusConflict)

	// A new generation resets the samples; the old one's are refused.
	l.gen, l.ctr = 1, "ir-"+l.id[:8]+"-g1"
	l.phase(t, "ready", http.StatusOK)
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT cpu_sampled_at IS NULL AND cpu_rate IS NULL AND running IS NULL FROM containers WHERE run_id = $1 AND current`, l.id).Scan(&running); err != nil || !running {
		t.Fatalf("new generation kept the old samples: %v", err)
	}
	l.post(t, "/api/v2/runs/"+l.id+"/container/usage", `{"container_id":"ir-`+l.id[:8]+`-g0","generation":0,"running":true,"cpu_usage_usec":1}`, http.StatusConflict)

	other := keyOf(t, f.h, "host-2")
	rec := call(t, anon(f.h), http.MethodPost, "/api/v2/runs/"+l.id+"/container/usage",
		`{"container_id":"`+l.ctr+`","generation":1,"running":true,"cpu_usage_usec":1}`, map[string]string{"Authorization": "Bearer " + other})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other host: %d %s", rec.Code, rec.Body)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET runtime = 'paseo' WHERE id = $1`, l.id); err != nil {
		t.Fatal(err)
	}
	l.sample(t, 1, true, http.StatusConflict)
}

// The container watchdog (V2 T2.5): a run whose container keeps a CPU busy, holds a gateway
// stream or makes gateway calls is not idle however long its agents say nothing; an idle run (no
// call, no stream, under 2% of a CPU) or a dead container stalls on the existing schedule, twelve
// idle minutes; a run that sends no samples (its host is gone, the scheduler's case) or whose
// gateway is down never stalls for it.
func TestContainerWatchdogUsesGatewayAndCPULiveness(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	type minute func(t *testing.T, l *livenessRun, i int)
	var usec int64
	cpu := func(perMinute int64) minute {
		return func(t *testing.T, l *livenessRun, i int) {
			usec += perMinute
			l.sample(t, usec, true, http.StatusOK)
		}
	}
	both := func(ms ...minute) minute {
		return func(t *testing.T, l *livenessRun, i int) {
			for _, m := range ms {
				m(t, l, i)
			}
		}
	}
	stream := func(t *testing.T, l *livenessRun, i int) {
		if _, err := f.d.Owner.Exec(t.Context(), `UPDATE containers SET gateway_open_at = $2, gateway_called_at = coalesce(gateway_called_at, $2::timestamptz - interval '1 hour') WHERE run_id = $1`, l.id, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// A gateway from before containers had the times writes a table of its own.
	olderStream := func(t *testing.T, l *livenessRun, i int) {
		if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_run_activity (instance, run_id, account_id, in_flight, last_request_at, updated_at)
			SELECT 'gw-1', id, account_id, 1, $2::timestamptz - interval '1 hour', $2 FROM workflow_runs WHERE id = $1
			ON CONFLICT (run_id, instance) DO UPDATE SET updated_at = EXCLUDED.updated_at`, l.id, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	calls := func(t *testing.T, l *livenessRun, i int) {
		if i%5 != 0 {
			return
		}
		if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, started_at, duration_ms)
			SELECT account_id, id, 'host-1', 'anthropic', 200, $2, 9000 FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	refusedCalls := func(t *testing.T, l *livenessRun, i int) {
		if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, error_type, started_at, duration_ms)
			SELECT account_id, id, 'host-1', 'anthropic', 403, 'intelligence_budget_exceeded', $2, 5 FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	gatewayDown := func(t *testing.T, l *livenessRun, i int) {
		if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_heartbeats (instance, started_at, last_seen_at) VALUES ('gw-1', $1, $1)
			ON CONFLICT (instance) DO NOTHING`, f.clock.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		cpu(1000)(t, l, i)
	}
	for _, tc := range []struct {
		name      string
		each      minute
		stallAt   int // the minute it stalls; 0 for never within 40
		liveness  string
		errorText string
		continued int // continuations sent to the container's orchestrator
	}{
		{"cpu-busy silent run", cpu(30_000_000), 0, "working_silently", "", 0},
		{"idle run", cpu(100_000), 13, "idle", "no gateway call", 2},
		{"paused run", cpu(100_000), 0, "idle", "", 0},
		{"long stream", both(cpu(1000), stream), 0, "streaming", "", 0},
		{"long stream of an older gateway", both(cpu(1000), olderStream), 0, "streaming", "", 0},
		{"gateway calls", both(cpu(1000), calls), 0, "calling", "", 1}, // its first call comes at minute 5: one nudge before it
		{"only calls refused over the cap", both(cpu(1000), refusedCalls), 13, "idle", "no gateway call", 2},
		{"calls beside refused ones", both(cpu(1000), calls, refusedCalls), 0, "calling", "", 1},
		{"dead container", func(t *testing.T, l *livenessRun, i int) { l.sample(t, 0, false, http.StatusOK) }, 13, "container_down", "not running", 0},
		{"no samples", func(*testing.T, *livenessRun, int) {}, 0, "no_signal", "", 0},
		{"gateway down", gatewayDown, 0, "gateway_down", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.d.Owner.Exec(t.Context(), `DELETE FROM gateway_heartbeats`); err != nil {
				t.Fatal(err)
			}
			l := newLivenessRun(t, f)
			if tc.name == "paused run" {
				setRun(t, f.d, l.id, "paused_at=$2, activity_waiting_on='more room'", f.clock.Now())
			}
			engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
			usec = 0
			stalledAt := 0
			for i := 1; i <= 40 && stalledAt == 0; i++ {
				f.clock.Add(time.Minute)
				tc.each(t, l, i)
				if err := engine.ReconcileContainerStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				if status, _, _, _ := l.state(t); status == "stalled" {
					stalledAt = i
				}
			}
			status, liveness, errText, _ := l.state(t)
			if stalledAt != tc.stallAt || liveness != tc.liveness || !strings.Contains(errText, tc.errorText) {
				t.Fatalf("stalled at minute %d (want %d), status %s, liveness %q (want %q), error %q", stalledAt, tc.stallAt, status, liveness, tc.liveness, errText)
			}
			// Each continuation is a message to the orchestrator in the run's own container.
			var continuations, messages int
			if err := f.d.Owner.QueryRow(t.Context(), `SELECT
				(SELECT count(*) FROM workflow_run_continuations WHERE run_id = $1),
				(SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1::text AND args->>'agentId' = 'orch-c')`,
				l.id).Scan(&continuations, &messages); err != nil {
				t.Fatal(err)
			}
			if continuations != tc.continued || messages != tc.continued {
				t.Fatalf("continuations %d, messages to the container's orchestrator %d, want %d", continuations, messages, tc.continued)
			}
			if tc.stallAt != 0 {
				var events int
				if err := f.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'stalled'`, l.id).Scan(&events); err != nil || events != 1 {
					t.Fatalf("stalled events: %d %v", events, err)
				}
			}
		})
	}
}

// A gateway stream whose gateway stopped writing no longer holds the run.
func TestContainerWatchdogIgnoresAStaleStream(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_run_activity (instance, run_id, account_id, in_flight, last_request_at, updated_at)
		SELECT 'gw-1', id, account_id, 3, $2::timestamptz - interval '1 hour', $2::timestamptz - interval '5 minutes' FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE containers SET gateway_open_at = $2::timestamptz - interval '5 minutes', gateway_called_at = $2::timestamptz - interval '1 hour'
		WHERE run_id = $1`, l.id, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	l.sample(t, 1, true, http.StatusOK)
	engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
	if err := engine.ReconcileContainerStalls(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, liveness, _, idle := l.state(t); liveness != "idle" || !idle {
		t.Fatalf("liveness %q, idle window started %v", liveness, idle)
	}
}

// The container watchdog leaves V1 runs alone, as the V1 watchdog leaves container runs alone.
func TestContainerWatchdogIgnoresPaseoRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	before := runState(t, f, paseo)
	engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
	for i := 0; i < 20; i++ {
		f.clock.Add(time.Minute)
		if err := engine.ReconcileContainerStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var liveness string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT liveness FROM workflow_runs WHERE id = $1`, paseo).Scan(&liveness); err != nil {
		t.Fatal(err)
	}
	if got := runState(t, f, paseo); got != before || liveness != "" {
		t.Fatalf("the container watchdog touched a paseo run:\n%s\n%s\nliveness %q", before, got, liveness)
	}
}

// The agent service in a run's container ended and was started again, as the host's minute sample says: the run shows it,
// and its orchestrator, which stopped with it, is told at once. When it ended for good the run shows that.
func TestARestartedAgentServiceIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	sample := func(more string, events, messages int) {
		t.Helper()
		f.clock.Add(time.Minute)
		l.post(t, "/api/v2/runs/"+l.id+"/container/usage", fmt.Sprintf(`{"container_id":%q,"generation":%d,"running":true,"cpu_usage_usec":1%s}`, l.ctr, l.gen, more), http.StatusOK)
		gotEvents := countRows(t, f.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'container' AND text LIKE 'The agent service in%'`, l.id)
		gotMessages := countRows(t, f.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'message' AND text LIKE 'The agent service in%'`, l.id)
		if gotEvents != events || gotMessages != messages {
			t.Fatalf("after %q: %d events and %d messages, want %d and %d", more, gotEvents, gotMessages, events, messages)
		}
	}
	sample("", 0, 0)
	sample(`,"daemon_restarts":1`, 1, 1)
	sample(`,"daemon_restarts":1`, 1, 1)
	sample("", 1, 1) // the host could not read it this time
	sample(`,"daemon_restarts":2`, 2, 2)
	sample(`,"daemon_restarts":2,"daemon_gone":true`, 3, 2)
	sample(`,"daemon_restarts":2,"daemon_gone":true`, 3, 2)
	l.post(t, "/api/v2/runs/"+l.id+"/container/usage", `{"container_id":"`+l.ctr+`","generation":0,"running":true,"cpu_usage_usec":1,"daemon_restarts":-1}`, http.StatusBadRequest)

	// A new container counts from the start.
	l.gen, l.ctr = 1, "ir-"+l.id[:8]+"-g1"
	l.phase(t, "ready", http.StatusOK)
	sample(`,"daemon_restarts":1`, 4, 3)
}
