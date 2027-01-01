package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A gate that fails in any way (a nonzero exit, a failed or expired command, no verdict, a verdict
// from a host too old to say it was valid JSON) fails closed: the firing is gate_failed with why,
// no turn is queued, and the routine counts it toward its pause, unless the gate never ran at all.
func TestEngineFailsGatesClosed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		status  string
		gate    *hostclient.BotGateResult
		errText string
		want    []string
	}{
		{"exit 0 with no verdict (an old host's wake)", hostclient.CommandSucceeded,
			&hostclient.BotGateResult{WakeAgent: true, ExitCode: 0}, "", []string{"no valid verdict", "exit 0"}},
		{"exit 0 with no JSON", hostclient.CommandSucceeded,
			&hostclient.BotGateResult{ExitCode: 0, Error: "gate's last line is not a JSON object", Stdout: "all good"},
			"", []string{"not a JSON object", "exit 0", "stdout: all good"}},
		{"broken quoting: exit 2 with stderr", hostclient.CommandSucceeded,
			&hostclient.BotGateResult{ExitCode: 2, Error: "gate exited 2", Stderr: "sh: 1: Syntax error: Unterminated quoted string"},
			"", []string{"gate exited 2", "exit 2", "Unterminated quoted string"}},
		{"exit 1 with a waking verdict", hostclient.CommandSucceeded,
			&hostclient.BotGateResult{WakeAgent: true, ValidJSON: true, ExitCode: 1}, "", []string{"exit 1"}},
		{"a timeout", hostclient.CommandSucceeded,
			&hostclient.BotGateResult{ExitCode: -1, Error: "gate command timed out after 30s"}, "", []string{"timed out"}},
		{"a failed command", hostclient.CommandFailed, nil, "bot directory is a symlink", []string{"symlink"}},
		{"no result", hostclient.CommandSucceeded, nil, "", []string{"no verdict"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.bot(f.ann, "watch")
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("PRs"), Instructions: str("Check PRs."),
				Every: str("15m"), GateCommand: str("./check"), MaxConsecutiveFailures: new(2)})
			if err != nil {
				t.Fatal(err)
			}
			ran := c.gate != nil
			for round := range 2 {
				f.clock.Add(16 * time.Minute)
				f.pass()
				gates := f.commands(hostclient.BotGateRunKind)
				if len(gates) != round+1 {
					t.Fatalf("round %d: gates = %d", round, len(gates))
				}
				var result any
				if c.gate != nil {
					result = hostclient.CommandResult{Gate: c.gate}
				}
				f.finish(gates[round].ID, c.status, result, c.errText)
				var status, reason string
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE gate_command_id = $1`, gates[round].ID).
					Scan(&status, &reason); err != nil || status != "gate_failed" {
					t.Fatalf("round %d: firing %s %q (%v)", round, status, reason, err)
				}
				for _, w := range c.want {
					if !strings.Contains(reason, w) {
						t.Fatalf("round %d: reason %q lacks %q", round, reason, w)
					}
				}
				var failures, counted int
				if ran {
					counted = round + 1
				}
				var rstatus string
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT consecutive_failures, status FROM bot_routines WHERE id = $1`, r.ID).
					Scan(&failures, &rstatus); err != nil || failures != counted {
					t.Fatalf("round %d: consecutive_failures %d (%v)", round, failures, err)
				}
				f.pass()
				if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 0 || len(f.commands(hostclient.BotTurnStartKind)) != 0 {
					t.Fatalf("round %d: a failed gate queued %d turns", round, n)
				}
			}
			var rstatus, why string
			err = f.d.Owner.QueryRow(f.ctx, `SELECT status, status_reason FROM bot_routines WHERE id = $1`, r.ID).Scan(&rstatus, &why)
			if !ran {
				if err != nil || rstatus != RoutineActive {
					t.Fatalf("a gate that never ran paused its routine: %s %q (%v)", rstatus, why, err)
				}
				return
			}
			if err != nil ||
				rstatus != RoutineAutoPaused || !strings.Contains(why, "2 failed") {
				t.Fatalf("routine %s %q (%v)", rstatus, why, err)
			}
			var url string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT url FROM notification_events WHERE kind = 'bot_routine_paused' AND account_id = $1`, f.ann).
				Scan(&url); err != nil || url != "/bots/"+b.Slug {
				t.Fatalf("pause notice url %q (%v)", url, err)
			}
			f.clock.Add(time.Hour)
			f.pass()
			if n := len(f.commands(hostclient.BotGateRunKind)); n != 2 {
				t.Fatalf("an auto-paused routine gated again: %d gates", n)
			}
		})
	}
}

// A valid quiet verdict resets the failure count; a valid waking one queues the turn.
func TestEngineActsOnlyOnValidGateVerdicts(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("PRs"), Instructions: str("Check PRs."),
		Every: str("15m"), GateCommand: str("./check")})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(16 * time.Minute)
	f.pass()
	gates := f.commands(hostclient.BotGateRunKind)
	f.finish(gates[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 3, Error: "gate exited 3"}}, "")
	f.clock.Add(15 * time.Minute)
	f.pass()
	gates = f.commands(hostclient.BotGateRunKind)
	f.finish(gates[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, Summary: "quiet"}}, "")
	var failures int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT consecutive_failures FROM bot_routines WHERE id = $1`, r.ID).Scan(&failures); err != nil || failures != 0 {
		t.Fatalf("a valid quiet verdict left consecutive_failures %d (%v)", failures, err)
	}
	f.clock.Add(15 * time.Minute)
	f.pass()
	gates = f.commands(hostclient.BotGateRunKind)
	f.finish(gates[2].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, WakeAgent: true, Summary: "1 new"}}, "")
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'fired' AND turn_id IS NOT NULL`, r.ID); n != 1 {
		t.Fatalf("a valid waking verdict fired %d turns", n)
	}
}

// answerGateTests plays the host: it answers each bot_gate_run with result until ctx ends.
func (f *engineFixture) answerGateTests(result hostclient.BotGateResult) {
	b, _ := json.Marshal(hostclient.CommandResult{Gate: &result})
	go func() {
		for f.ctx.Err() == nil {
			_, _ = f.d.Owner.Exec(f.ctx, `UPDATE commands SET status = 'succeeded', result = $1, finished_at = now()
				WHERE kind = 'bot_gate_run' AND status = 'queued'`, b)
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

// Testing a gate runs it on the bot's host and answers what it said, with no side effect: no
// firing, no turn, no change to the routine's failures.
func TestEngineTestsAGateWithNoSideEffects(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.GateTestWait = 10 * time.Second
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("PRs"), Instructions: str("Check PRs."),
		Every: str("15m"), GateCommand: str("./check-prs")})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Plain"), Instructions: str("x"), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_routines SET consecutive_failures = 1 WHERE id = $1`, r.ID)
	f.answerGateTests(hostclient.BotGateResult{ExitCode: 0, Error: "gate's last line is not a JSON object", Stdout: "ok", Stderr: "warn", DurationMs: 12})

	res, err := f.e.TestGate(f.ctx, f.ann, owner, "watch", r.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.ValidJSON || res.WakeAgent || res.ExitCode != 0 || res.Stdout != "ok" || res.Stderr != "warn" ||
		!strings.Contains(res.Error, "not a JSON object") || res.DurationMs != 12 || res.Host != "host-1" || res.CommandID == "" {
		t.Fatalf("saved gate test = %+v", res)
	}
	var args hostclient.BotGateRunArgs
	gates := f.commands(hostclient.BotGateRunKind)
	if len(gates) != 1 || json.Unmarshal(gates[0].Args, &args) != nil || args.Command != "./check-prs" {
		t.Fatalf("gate commands %+v", gates)
	}
	res, err = f.e.TestGate(f.ctx, f.ann, owner, "watch", "", `echo '{"wakeAgent": true}'`)
	if err != nil || len(f.commands(hostclient.BotGateRunKind)) != 2 {
		t.Fatalf("ad-hoc gate test = %+v (%v)", res, err)
	}
	if err := f.e.CommandUpdated(f.ctx, gates[0].ID); err != nil { // the engine follows it, and does nothing
		t.Fatal(err)
	}
	f.pass()
	var failures int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT consecutive_failures FROM bot_routines WHERE id = $1`, r.ID).Scan(&failures); err != nil || failures != 1 {
		t.Fatalf("consecutive_failures %d (%v)", failures, err)
	}
	if n := f.count(`SELECT count(*) FROM bot_routine_firings`); n != 0 {
		t.Fatalf("a gate test recorded %d firings", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns`); n != 0 {
		t.Fatalf("a gate test queued %d turns", n)
	}

	// Refusals: a routine without a gate, an empty or oversized command, another account's bot.
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "watch", plain.ID, "")
	wantStatus(t, err, 400)
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "watch", "", "  ")
	wantStatus(t, err, 400)
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "watch", "", strings.Repeat("x", 4097))
	wantStatus(t, err, 400)
	_, err = f.e.TestGate(f.ctx, f.bob, Owner("bob"), "watch", r.ID, "")
	wantStatus(t, err, 404)

	// Agent tokens: a saved gate with launch or input; a command of its own needs create, and
	// never on the primary bot.
	input := Token(f.token(f.ann, "input"), "agent-1")
	if _, err := f.e.TestGate(f.ctx, f.ann, input, "watch", r.ID, ""); err != nil {
		t.Fatalf("input token, saved gate: %v", err)
	}
	_, err = f.e.TestGate(f.ctx, f.ann, input, "watch", "", "true")
	wantStatus(t, err, 403)
	creator := Token(f.token(f.ann, "create"), "agent-1")
	if _, err := f.e.TestGate(f.ctx, f.ann, creator, "watch", "", "true"); err != nil {
		t.Fatalf("create token, ad-hoc gate: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND permission IN ('bot_gate_test', 'bot_gate_test_command') AND result = 'done'`); n != 2 {
		t.Fatalf("token uses = %d", n)
	}
	ps := spec("chief")
	ps.Primary = true
	if _, err := f.s.Create(f.ctx, f.ann, owner, ps); err != nil {
		t.Fatal(err)
	}
	_, err = f.e.TestGate(f.ctx, f.ann, creator, "chief", "", "true")
	wantStatus(t, err, 403)
}

// A host that never answers: the test says so, after its wait, and still changes nothing.
func TestEngineGateTestTimesOut(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.GateTestWait = 200 * time.Millisecond
	f.bot(f.ann, "watch")
	res, err := f.e.TestGate(f.ctx, f.ann, owner, "watch", "", "sleep 100")
	if err != nil || res.OK || !strings.Contains(res.Error, "did not answer") || res.CommandID == "" {
		t.Fatalf("unanswered gate test = %+v (%v)", res, err)
	}
	c := spec("boxed")
	c.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, c); err != nil {
		t.Fatal(err)
	}
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "boxed", "", "true")
	if err == nil || Status(err) < 400 {
		t.Fatalf("a container bot's gate test with no container runtime: %v", err)
	}
}

// bot_routine_status exposes quiet gate counts, gate error counts, consecutive gate errors and the
// newest gate run; repeated gate errors alert the owner even when max_consecutive_failures is 0,
// and a clean gate run clears the streak.
func TestBotRoutineStatusGateMetricsAndRepeatedErrorAlert(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Queue watch"), Instructions: str("Check queue."),
		Every: str("15m"), GateCommand: str("./check"), MaxConsecutiveFailures: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	readStatus := func() (gateSkipped, gateErrors, consec int, lastAt *time.Time, lastStatus, lastErr string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT gate_skipped, gate_errors, consecutive_gate_errors, last_gate_at, last_gate_status, last_gate_error
			FROM bot_routine_status WHERE id = $1`, r.ID).Scan(&gateSkipped, &gateErrors, &consec, &lastAt, &lastStatus, &lastErr); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Two quiet gate runs: counted in gate_skipped, last_gate_at set, no errors.
	for i := range 2 {
		f.clock.Add(16 * time.Minute)
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		f.finish(gates[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, Summary: "quiet"}}, "")
	}
	gs, ge, cg, lastAt, lastStatus, lastErr := readStatus()
	if gs != 2 || ge != 0 || cg != 0 || lastAt == nil || lastStatus != "gate_skipped" || lastErr != "" {
		t.Fatalf("after 2 quiet gates = (%d, %d, %d, %v, %q, %q)", gs, ge, cg, lastAt, lastStatus, lastErr)
	}

	// Four broken gate runs (nonzero exit, timeout, invalid output, nonzero exit):
	// counted as gate_errors, visible in last_gate_status/last_gate_error, and alert once at 3 in a row.
	broken := []*hostclient.BotGateResult{
		{ExitCode: 2, Error: "gate exited 2", Stderr: "syntax error"},
		{ExitCode: -1, Error: "gate command timed out after 30s"},
		{ExitCode: 0, Error: "gate's last line is not a JSON object", Stdout: "not json"},
		{ExitCode: 1, Error: "gate exited 1"},
	}
	for i, res := range broken {
		f.clock.Add(16 * time.Minute)
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		f.finish(gates[2+i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: res}, "")
		gs, ge, cg, lastAt, lastStatus, lastErr = readStatus()
		if gs != 2 || ge != i+1 || cg != i+1 || lastAt == nil || lastStatus != "gate_failed" || lastErr == "" {
			t.Fatalf("after broken gate %d = (%d, %d, %d, %v, %q, %q)", i+1, gs, ge, cg, lastAt, lastStatus, lastErr)
		}
		alerts := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann)
		wantAlerts := 0
		if i+1 >= gateErrorAlertAfter {
			wantAlerts = 1
		}
		if alerts != wantAlerts {
			t.Fatalf("after broken gate %d: alerts = %d, want %d", i+1, alerts, wantAlerts)
		}
	}

	// A clean quiet gate clears consecutive_gate_errors and last_gate_error.
	f.clock.Add(16 * time.Minute)
	f.pass()
	gates := f.commands(hostclient.BotGateRunKind)
	f.finish(gates[len(gates)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, Summary: "quiet again"}}, "")
	gs, ge, cg, _, lastStatus, lastErr = readStatus()
	if gs != 3 || ge != 4 || cg != 0 || lastStatus != "gate_skipped" || lastErr != "" {
		t.Fatalf("after recovery quiet gate = (%d, %d, %d, %q, %q)", gs, ge, cg, lastStatus, lastErr)
	}
}

// M3: Repeated gate errors during quiet hours do not lose their alert; once quiet hours end,
// the owner is alerted once and gate_error_alerted_at is set only then.
func TestGateErrorAlertDeliveredAfterQuietHours(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "watch")
	// Engine fixture starts at noon UTC; quiet hours 11:00-14:00 UTC.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET quiet_hours = '{"start":"11:00","end":"14:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Queue watch"), Instructions: str("Check queue."),
		Every: str("15m"), GateCommand: str("./check"), MaxConsecutiveFailures: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		f.clock.Add(16 * time.Minute)
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		f.finish(gates[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 2, Error: "gate exited 2"}}, "")
	}
	// Still in quiet hours (11:04 UTC): 0 alerts and gate_error_alerted_at still NULL.
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 0 {
		t.Fatalf("alerts during quiet hours = %d, want 0", n)
	}
	var alerted *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT gate_error_alerted_at FROM bot_routines WHERE id = $1`, r.ID).Scan(&alerted); err != nil || alerted != nil {
		t.Fatalf("gate_error_alerted_at during quiet hours = %v (%v); want nil", alerted, err)
	}
	// Advance past quiet hours (12:10 UTC): alert is delivered once on pass, and not duplicated on another error.
	f.clock.Add(70 * time.Minute)
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("alerts after quiet hours = %d, want 1", n)
	}
	gates := f.commands(hostclient.BotGateRunKind)
	f.finish(gates[len(gates)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 2, Error: "gate exited 2"}}, "")
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("alerts after extra error post-quiet = %d, want 1", n)
	}
}

// M3 (Pass 2): A routine with default max_consecutive_failures (3) that auto-pauses on its 3rd
// gate error during quiet hours delivers its pause alert once quiet hours end.
func TestDefaultAutoPausedRoutineAlertsAfterQuietHours(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "watch")
	// Engine fixture starts at noon UTC; quiet hours 11:00-14:00 UTC.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET quiet_hours = '{"start":"11:00","end":"14:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	// Default max_consecutive_failures is 3.
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Default watch"), Instructions: str("Check."),
		Every: str("15m"), GateCommand: str("./check")})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		f.clock.Add(16 * time.Minute)
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		f.finish(gates[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 2, Error: "gate exited 2"}}, "")
	}
	var status string
	var pauseAlerted *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, pause_alerted_at FROM bot_routines WHERE id = $1`, r.ID).Scan(&status, &pauseAlerted); err != nil {
		t.Fatal(err)
	}
	if status != RoutineAutoPaused || pauseAlerted != nil {
		t.Fatalf("during quiet hours: status=%s pauseAlerted=%v; want auto_paused, nil", status, pauseAlerted)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("alerts during quiet hours = %d, want 0", n)
	}
	// Advance past quiet hours: pause alert is delivered once.
	f.clock.Add(90 * time.Minute)
	f.pass()
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_routine_paused'`, f.ann); n != 1 {
		t.Fatalf("pause alerts after quiet hours = %d, want 1", n)
	}
}

// Changing a routine that paused itself, without resuming it, is no new pause: the owner is not
// told of it a second time.
func TestEditingAnAutoPausedRoutineDoesNotAlertAgain(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Gated"), Instructions: str("x"), Every: str("1h"),
		GateCommand: str("false"), MaxConsecutiveFailures: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour)
	f.pass()
	f.finish(f.commands(hostclient.BotGateRunKind)[0].ID, hostclient.CommandSucceeded,
		hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 2, Error: "gate exited 2"}}, "")
	paused := func(when string) {
		t.Helper()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_routine_paused'`, f.ann); n != 1 {
			t.Fatalf("pause notices %s = %d, want 1", when, n)
		}
	}
	paused("once it paused")
	r, err = f.s.UpdateRoutine(f.ctx, f.ann, owner, "watch", r.ID, RoutineSpec{Instructions: str("y")})
	if err != nil || r.Status != RoutineAutoPaused {
		t.Fatalf("edited routine %s (%v)", r.Status, err)
	}
	f.pass()
	paused("after an edit")
}
