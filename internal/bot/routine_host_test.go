package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const attic = "attic-box" // the computer a routine has to itself; the bot's own is host-1

// die has host report no more: it stays as it was last seen.
func (f *engineFixture) die(host string) {
	f.t.Helper()
	f.dead = append(f.dead, host)
}

func (f *engineFixture) comeBack(host string) {
	f.t.Helper()
	f.dead = slices.DeleteFunc(f.dead, func(h string) bool { return h == host })
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, host, f.clock.Now())
}

// inAttic files agent, which the fixture has host-1 report, under attic-box, whose it is.
func (f *engineFixture) inAttic(agent string) {
	f.t.Helper()
	f.exec(`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ($1, 'wks-bot', 'Bot', 'directory', 'done', '/b') ON CONFLICT DO NOTHING`, attic)
	f.exec(`UPDATE agents SET host = $1 WHERE id = $2`, attic, agent)
}

// ways are the ways a bot runs its turns, each as SQL on bots.
var ways = map[string]string{"one turn at a time": `max_turns = NULL`, "two turns": `max_turns = 2`, "the owner's main chat": `max_turns = NULL, owner_main = true`}

// watched is bot watcher on host-1, set as way, with a second host, attic-box.
func watched(t *testing.T, way string) *engineFixture {
	t.Helper()
	f := newEngineFixture(t)
	f.host(f.ann, attic)
	f.laneHosts()
	f.botOff(f.ann, "watcher")
	if strings.Contains(way, "owner_main") {
		on := true
		if _, err := f.s.Update(f.ctx, f.ann, owner, "watcher", Patch{OwnerMain: &on}); err != nil {
			t.Fatal(err)
		}
	}
	// a turn that hangs keeps its place for 2 hours here, longer than by default (time_limit.go)
	f.exec(`UPDATE bots SET host = 'host-1', turn_limit_minutes = 120, ` + way)
	return f
}

// repeats is a routine of watcher's, every so often, on host ("" for the bot's own).
func (f *engineFixture) repeats(name, every, host, gate string) Routine {
	f.t.Helper()
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watcher", RoutineSpec{Name: &name, Instructions: str("Look at the boiler."), Every: &every, Host: &host, GateCommand: &gate})
	if err != nil {
		f.t.Fatal(err)
	}
	if r.Host != host {
		f.t.Fatalf("host = %q, want %q", r.Host, host)
	}
	return r
}

// serve has host do what it was sent since: its gates wake, and its turns run to their end.
func (f *engineFixture) serve(host string) {
	f.t.Helper()
	for range 4 { // a gate, its turn, and that turn's files
		rows, err := f.d.Owner.Query(f.ctx, `SELECT id::text, kind, args FROM commands WHERE host = $1 AND status = 'queued' AND expires_at > $2 ORDER BY created_at, id`, host, f.clock.Now())
		if err != nil {
			f.t.Fatal(err)
		}
		type open struct {
			ID, Kind string
			Args     json.RawMessage
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[open])
		if err != nil {
			f.t.Fatal(err)
		}
		if len(list) == 0 {
			return
		}
		for _, c := range list {
			switch c.Kind {
			case hostclient.BotGateRunKind:
				f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true, Summary: "look"}}, "")
			case hostclient.BotTurnStartKind:
				a := startArgs(f.t, cmd{Args: c.Args})
				agent := "agent-" + a.TurnID[:8]
				f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: agent, WorkspaceID: "wks"}, "")
				f.agent(agent, "running", 0, "")
				f.inAttic(agent)
				if _, err := f.s.Done(f.ctx, f.ann, host, a.TurnID, "done"); err != nil {
					f.t.Fatal(err)
				}
				f.clock.Add(2 * time.Second)
			default:
				f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
			}
		}
		f.pass()
	}
}

// late is how long after its slot each run of routine r started, oldest first; one that has not is as late as now.
func (f *engineFixture) late(r Routine) []time.Duration {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT f.slot, t.started_at FROM bot_routine_firings f LEFT JOIN bot_turns t ON t.id = f.turn_id AND t.status = 'succeeded'
		WHERE f.routine_id = $1 ORDER BY f.at`, r.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (time.Duration, error) {
		var slot time.Time
		var started *time.Time
		err := row.Scan(&slot, &started)
		if started == nil {
			now := f.clock.Now()
			started = &now
		}
		return started.Sub(slot), err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// stuck leaves work of the bot's own on host-1 when that dies: a chat's turn in the state how.
func (f *engineFixture) stuck(how string) string {
	f.t.Helper()
	turn := f.say("watcher", "", "Tidy the notes.")
	f.pass()
	switch how {
	case "starting":
	case "running":
		f.run(turn, "agent-chat")
	case "its files not collected":
		f.run(turn, "agent-chat")
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", turn, "done"); err != nil {
			f.t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
	}
	f.die("host-1")
	return turn
}

// The bot's own computer dies with work of the bot's on it. The routine that has another computer starts there
// within 10 minutes of each time it is due, for hours: while that work holds its place, once it has timed out
// with its files never fetched, and with more work of the bot's coming due for the dead one every 5 minutes.
func TestARoutineOnItsOwnHostRunsWhileTheBotsHostIsDead(t *testing.T) {
	t.Parallel()
	for way, set := range ways {
		for _, how := range []string{"running", "starting", "its files not collected"} {
			for _, gate := range []string{"", "./check"} {
				t.Run(fmt.Sprintf("%s, %s, gate %q", way, how, gate), func(t *testing.T) {
					t.Parallel()
					f := watched(t, set)
					r := f.repeats("Boiler", "30m", attic, gate)
					f.repeats("Inbox", "5m", "", "")
					f.stuck(how)
					f.say("watcher", f.thread("watcher", "Side"), "And this.")
					for range 20 { // 3h20m: past the turn's 2 hours and its files' 10 minutes
						f.clock.Add(10 * time.Minute)
						f.pass()
						f.serve(attic)
					}
					got := f.late(r)
					if len(got) < 6 {
						t.Fatalf("it fired %d times: %v", len(got), got)
					}
					for i, d := range got {
						if d > 10*time.Minute {
							t.Fatalf("run %d started %s after it was due (all: %v)", i, d, got)
						}
					}
					if n := f.count(`SELECT count(*) FROM bot_turns WHERE host = $1 AND NOT away OR away AND (host <> $1 OR NOT own_folder)`, attic); n != 0 {
						t.Errorf("%d turns ran where they should not", n)
					}
				})
			}
		}
	}
}

// The same after hours of it: with the clock moved on by an hour and by 12, still dead, it runs each time.
func TestARoutineOnItsOwnHostStillRunsHalfADayLater(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	r := f.repeats("Boiler", "30m", attic, "")
	f.repeats("Inbox", "5m", "", "")
	turn := f.stuck("running")
	for _, jump := range []time.Duration{time.Hour, 0, 12 * time.Hour, 0, 0, 0, time.Hour, 0} {
		f.clock.Add(max(jump, 5*time.Minute))
		f.pass()
		n := len(f.late(r))
		f.serve(attic)
		if jump > 0 && f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1 AND status = 'succeeded'`, r.ID) != n {
			t.Fatalf("after %s it did not run: %v", jump, f.late(r))
		}
	}
	if x, _ := f.turn(turn); x.Status != TurnFailed || !strings.Contains(x.Error, "timed out after 120 minutes") {
		t.Errorf("the bot's own turn = %s %q", x.Status, x.Error)
	}
	// the bot's own work on the dead computer waited behind that turn as ever, and none of it moved
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE NOT away AND host NOT IN ('', 'host-1')`); n != 0 {
		t.Errorf("%d turns of the bot's own moved to another computer", n)
	}
}

// The other way round: whatever is stuck on the routine's own computer, the bot's chat and its other routines start at once.
func TestAStuckRoutineOnItsOwnHostHoldsNothingBack(t *testing.T) {
	t.Parallel()
	for way, set := range ways {
		for _, how := range []string{"running", "starting", "its files not collected", "waiting"} {
			t.Run(way+", "+how, func(t *testing.T) {
				t.Parallel()
				f := watched(t, set)
				r := f.repeats("Boiler", "30m", attic, "")
				if how == "waiting" {
					f.die(attic)
				}
				f.clock.Add(30 * time.Minute)
				f.pass()
				away := f.routineTurn(r.ID)
				if how != "waiting" {
					if how != "starting" {
						f.run(away, "agent-away")
						f.inAttic("agent-away")
					}
					if how == "its files not collected" {
						if _, err := f.s.Done(f.ctx, f.ann, attic, away, "done"); err != nil {
							t.Fatal(err)
						}
						f.clock.Add(2 * time.Second)
						f.pass()
					}
					f.die(attic)
				}
				inbox := f.repeats("Inbox", "5m", "", "")
				for i := range 4 {
					f.clock.Add(5 * time.Minute)
					f.pass()
					in := f.routineTurn(inbox.ID)
					if c, _, ok := f.started(in); !ok || c.Host != "host-1" {
						t.Fatalf("round %d: the bot's other routine did not start on its host", i)
					}
					f.run(in, fmt.Sprintf("agent-in-%d", i))
					f.end(in, nil)
					f.pass()
					chat := f.say("watcher", "", "Hello?")
					f.pass()
					if c, _, ok := f.started(chat); !ok || c.Host != "host-1" {
						t.Fatalf("round %d: the chat did not start on the bot's host", i)
					}
					f.run(chat, fmt.Sprintf("agent-chat-%d", i))
					f.end(chat, nil)
					f.pass()
				}
			})
		}
	}
}

// secondServer is another server on the same database, with connections of its own.
func (f *engineFixture) secondServer() *Engine {
	f.t.Helper()
	pool, err := pgxpool.NewWithConfig(f.ctx, f.d.Owner.Config().Copy())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(pool.Close)
	e := NewEngine(&Store{DB: pool, Now: f.clock.Now, Push: f.push})
	e.Logf = f.t.Logf
	return e
}

// Two servers that start turns at the same moment give the bot one away turn, beside one of its own in each lane;
// the database refuses a second by itself.
func TestTwoServersStartOneAwayTurn(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	other := f.secondServer()
	for i := range 6 {
		a, b := f.repeats(fmt.Sprintf("A%d", i), "1h", attic, ""), f.repeats(fmt.Sprintf("B%d", i), "1h", attic, "")
		own := f.repeats(fmt.Sprintf("C%d", i), "1h", "", "")
		var turns []string
		for _, r := range []Routine{a, b, own} {
			id, err := f.s.RunRoutine(f.ctx, f.ann, owner, "watcher", r.ID)
			if err != nil {
				t.Fatal(err)
			}
			turns = append(turns, id)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, e := range []*Engine{f.e, other} {
			for _, id := range turns {
				wg.Go(func() {
					<-start
					if err := e.startTurn(f.ctx, f.ann, id); err != nil {
						t.Errorf("start: %v", err)
					}
				})
			}
		}
		close(start)
		wg.Wait()
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE away AND status = 'starting'`); n != 1 {
			t.Fatalf("%d away turns start, want 1", n)
		}
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE NOT away AND status = 'starting'`); n != 1 {
			t.Fatalf("%d turns of the bot's own start, want 1", n)
		}
		if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1 AND status = 'queued'`, hostclient.BotTurnStartKind); n != 2 {
			t.Fatalf("%d starts were sent, want 2", n)
		}
		var none string
		err := f.d.Owner.QueryRow(f.ctx, `UPDATE bot_turns SET status = 'starting', host = 'attic-box', runtime = 'paseo', started_at = now(), away = true, own_folder = true WHERE id = ANY($1) AND status = 'queued' RETURNING id::text`, turns).Scan(&none)
		if !isUnique(err, "bot_turns_one_away") {
			t.Fatalf("a second away turn in the database: %v", err)
		}
		f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = $1`, f.clock.Now())
		f.exec(`UPDATE commands SET status = 'expired'`)
	}
}

// What both wrote is kept, whichever ends last: the routine gets the bot's files as they are at its start, and
// the turn that was stuck since before then, whose computer came back, adds to what the routine saved.
func TestFilesOfBothComputersAreMerged(t *testing.T) {
	t.Parallel()
	for name, stuckLast := range map[string]bool{"the stuck turn last": true, "the routine last": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := watched(t, ways["one turn at a time"])
			const memory, note, day = "# Memory\n\n## Home\n- one\n\n## Work\n- alpha\n", "# Notes\n- start\n", "memory/2026-12-21.md"
			for p, c := range map[string]string{"MEMORY.md": memory, day: note, "pages/plan.md": "old\n"} {
				if _, err := f.s.PutFile(f.ctx, f.ann, owner, "watcher", p, c, ""); err != nil {
					t.Fatal(err)
				}
			}
			r := f.repeats("Boiler", "30m", attic, "")
			chat := f.say("watcher", "", "Tidy the notes.")
			f.pass()
			f.run(chat, "agent-chat")
			f.die("host-1")
			if _, err := f.s.PutFile(f.ctx, f.ann, owner, "watcher", "pages/plan.md", "new\n", ""); err != nil { // the owner's, meanwhile
				t.Fatal(err)
			}
			f.clock.Add(30 * time.Minute)
			f.pass()
			away := f.routineTurn(r.ID)
			args := f.run(away, "agent-away")
			f.inAttic("agent-away")
			if !slices.ContainsFunc(args.Files, func(x hostclient.BotFile) bool { return x.Path == "pages/plan.md" && x.Content == "new\n" }) || args.LaneID != r.ID {
				t.Fatalf("the routine started in folder %q without the files as they are now", args.LaneID)
			}
			endAway := func() {
				if _, err := f.s.Done(f.ctx, f.ann, attic, away, "done"); err != nil {
					t.Fatal(err)
				}
				f.exec(`UPDATE agents SET status = 'closed', updated_at = $2 WHERE id = $1`, "agent-away", f.clock.Now())
				f.clock.Add(2 * time.Second)
				f.pass()
				f.collect(away, map[string]string{"MEMORY.md": strings.Replace(memory, "- one\n", "- one\n- two (away)\n", 1), day: note + "- from the attic\n"})
			}
			endChat := func() {
				f.comeBack("host-1")
				f.end(chat, map[string]string{"MEMORY.md": strings.Replace(memory, "- alpha\n", "- alpha\n- beta (chat)\n", 1), day: note + "- from the study\n"})
			}
			if stuckLast {
				endAway()
				endChat()
			} else {
				endChat()
				endAway()
			}
			if got, want := f.file("watcher", "MEMORY.md"), "# Memory\n\n## Home\n- one\n- two (away)\n\n## Work\n- alpha\n- beta (chat)\n"; got != want {
				t.Errorf("MEMORY.md = %q, want %q", got, want)
			}
			if got := f.file("watcher", day); !strings.Contains(got, "- from the attic\n") || !strings.Contains(got, "- from the study\n") || !strings.HasPrefix(got, note) {
				t.Errorf("the day's note = %q", got)
			}
			if got := f.file("watcher", "pages/plan.md"); got != "new\n" {
				t.Errorf("an old copy came back: %q", got)
			}
		})
	}
}

// While its own computer is not connected the routine waits and says so, in words, everywhere it is looked for; it
// does not move; the owner hears of it once, after 10 minutes, also when an alert of the bot's own
// outage is out; and once that computer is back it runs once.
func TestARoutineWhoseHostIsOffSaysSo(t *testing.T) {
	t.Parallel()
	for name, gate := range map[string]string{"with no gate": "", "with a gate": "./check"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := watched(t, ways["one turn at a time"])
			// the bot's own computer is dead too, and its owner told
			f.say("watcher", "", "Hello?")
			f.die("host-1")
			for range 14 {
				f.clock.Add(time.Minute)
				f.pass()
			}
			if n := len(f.push.msgs); n != 1 {
				t.Fatalf("%d alerts of the bot's own outage, want 1", n)
			}
			r := f.repeats("Boiler", "2h", attic, gate)
			seen := f.clock.Now().UTC().Format(time.RFC3339) // which the page shows in the reader's zone
			f.die(attic)
			f.clock.Add(2 * time.Hour)
			f.pass()
			f.push.msgs = nil
			off := "its computer attic-box is not connected (last seen " + seen + ")"
			var reason, status string
			look := func() {
				t.Helper()
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE routine_id = $1 ORDER BY at DESC, id DESC LIMIT 1`, r.ID).Scan(&status, &reason); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(reason, off) {
					t.Fatalf("the firing (%s) says %q, want %q", status, reason, off)
				}
			}
			look()
			if gate == "" {
				turn, _ := f.turn(f.routineTurn(r.ID))
				if turn.Status != TurnQueued || turn.Error != couldNotStart+off || turn.Host != "" {
					t.Fatalf("the turn = %s %q on %q", turn.Status, turn.Error, turn.Host)
				}
			}
			for range 9 {
				f.clock.Add(time.Minute)
				f.pass()
			}
			if len(f.push.msgs) != 0 {
				t.Fatalf("told before 10 minutes: %+v", f.push.msgs)
			}
			for range 9 {
				f.clock.Add(time.Minute)
				f.pass()
				look()
			}
			if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, `"Boiler" has been unable to run for over 10 minutes: attic-box is not connected`) {
				t.Fatalf("alerts = %+v, want one that names the routine and the computer", f.push.msgs)
			}
			var host, words string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT host, host_off FROM bot_routine_status WHERE id = $1`, r.ID).Scan(&host, &words); err != nil || host != attic || words == "" {
				t.Fatalf("bot_routine_status = %q %q (%v)", host, words, err)
			}
			var on string // a turn of the bot's that asks for its list
			if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, own_folder, created_at) SELECT account_id, bot_id, id, 'message', 'running', 'host-9', true, now()
				FROM bot_threads WHERE is_default RETURNING id::text`).Scan(&on); err != nil {
				t.Fatal(err)
			}
			list, err := f.s.HostRoutines(f.ctx, f.ann, "host-9", on)
			if err != nil || len(list) != 1 || list[0].Host != attic || list[0].HostOff != off {
				t.Fatalf("routine ls = %+v (%v)", list, err)
			}
			f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE id = $1`, on)

			// the next slot is skipped for the same reason, not silently; nothing went anywhere else
			f.clock.Add(105 * time.Minute)
			f.pass()
			look()
			if n := f.count(`SELECT count(*) FROM commands WHERE host <> $1 AND (kind = $2 OR args->>'laneId' = $3)`, attic, hostclient.BotGateRunKind, r.ID); n != 0 {
				t.Fatalf("%d commands of the routine went to another computer", n)
			}
			f.comeBack(attic)
			before := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1 AND status = 'succeeded'`, r.ID)
			for range 16 {
				f.clock.Add(time.Minute)
				f.pass()
				f.serve(attic)
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1 AND status = 'succeeded'`, r.ID); before != 0 || n != 1 {
				t.Fatalf("%d runs before it was back and %d since, want 0 and 1", before, n)
			}
			if n := f.count(`SELECT count(*) FROM bot_routines WHERE host_alerted_at IS NOT NULL OR gate_failing_since IS NOT NULL`); n != 0 {
				t.Error("the next outage would not be told")
			}
			if len(f.push.msgs) != 1 {
				t.Errorf("%d alerts in all, want 1: %+v", len(f.push.msgs), f.push.msgs)
			}
		})
	}
}

// A whole batch waiting on one computer must leave room for work here and in another account.
func TestOfflineRoutinesLeaveDispatchRoom(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	for i := range engineBatch - 1 {
		f.repeats(fmt.Sprint("Check ", i), "1h", attic, "")
	}
	once := f.once("watcher", "Reminder", 12*time.Minute, "")
	if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", once.ID, RoutineSpec{Host: str(attic)}); err != nil {
		t.Fatal(err)
	}
	f.die(attic)
	f.clock.Add(time.Hour)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns t JOIN bot_routine_firings x ON x.turn_id = t.id
		WHERE t.status = 'queued' AND t.start_delayed_since = $1 AND t.error LIKE '%attic-box is not connected%'
			AND x.reason LIKE '%attic-box is not connected%'`, f.clock.Now()); n != engineBatch {
		t.Fatalf("%d runs say why they wait, want %d", n, engineBatch)
	}
	if r := f.routine(once.ID); r.Status != RoutineActive || !strings.Contains(r.StatusReason, "attic-box is not connected") {
		t.Fatalf("one-time routine = %s %q", r.Status, r.StatusReason)
	}

	home := f.repeats("Inbox", "10m", "", "")
	f.host(f.bob, "host-2")
	f.bot(f.bob, "helper")
	other, err := f.s.CreateRoutine(f.ctx, f.bob, owner, "helper", RoutineSpec{Name: str("Notes"), Instructions: str("Read."), Every: str("10m")})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(10 * time.Minute)
	f.pass()
	for id, want := range map[string]string{home.ID: "host-1", other.ID: "host-2"} {
		if c, _, ok := f.started(f.routineTurn(id)); !ok || c.Host != want {
			t.Errorf("newly due run on %q, want %q on the first pass", c.Host, want)
		}
	}
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, "attic-box") {
		t.Fatalf("want one outage alert, got %+v", f.push.msgs)
	}

	// The computer reports again without Paseo. Refresh the reason without resetting the wait.
	f.comeBack(attic)
	f.exec(`UPDATE hosts SET connected = false WHERE name = $1`, attic)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued' AND start_delayed_since = $1
		AND error LIKE '%Paseo does not run%'`, *once.RunAt); n != engineBatch {
		t.Errorf("%d runs have the new reason and original wait, want %d", n, engineBatch)
	}
	f.clock.Add(2 * time.Minute)
	f.pass()
	f.wasExpired(once)
	if len(f.push.msgs) != 1 {
		t.Errorf("repeated outage alert: %+v", f.push.msgs)
	}
	f.exec(`UPDATE hosts SET connected = true WHERE name = $1`, attic)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting' AND away AND host = $1`, attic); n != 1 {
		t.Errorf("%d away starts on reconnect, want one immediately", n)
	}
}

// A run whose computer died under it does not hold the routine's owner in the dark either.
func TestARunWhoseHostDiedIsTold(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	r := f.repeats("Boiler", "30m", attic, "")
	f.clock.Add(30 * time.Minute)
	f.pass()
	f.run(f.routineTurn(r.ID), "agent-away")
	f.inAttic("agent-away")
	f.die(attic)
	for range 32 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, "attic-box is not connected") {
		t.Fatalf("alerts = %+v, want one", f.push.msgs)
	}
	var reason string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT reason FROM bot_routine_firings WHERE status = 'skipped' ORDER BY at DESC LIMIT 1`).Scan(&reason); err != nil || !strings.Contains(reason, "unfinished; its computer attic-box is not connected") {
		t.Fatalf("the skipped slot says %q (%v)", reason, err)
	}
	f.clock.Add(2 * time.Hour)
	f.pass()
	turn, _ := f.turn(f.oldestTurn(r.ID))
	if turn.Status != TurnFailed || !strings.Contains(turn.Error, "timed out after 120 minutes") || !strings.Contains(turn.Error, "attic-box is not connected") {
		t.Fatalf("the turn = %s %q", turn.Status, turn.Error)
	}
}

// With the default limit its turn is stopped 10 minutes after the owner heard that its computer is off. That is
// no news while it still is and the routine runs again. It is news when the computer came back, or went off too
// late to be told of, and when nothing runs again: a one-time routine's run is lost, as is a stopped routine's.
func TestARunStoppedWhileItsHostIsDeadIsToldOnce(t *testing.T) {
	t.Parallel()
	const dead, stopped = "Chief: routine cannot run", "Chief was stopped after 20 minutes"
	for name, c := range map[string]struct {
		diesAt, backAt int // minutes into the turn; 0: never
		once           bool
		meanwhile      string // done to the routine as its run is under way
		want           []string
	}{
		"dead from the start": {diesAt: 1, want: []string{dead}},
		"back before the end": {diesAt: 1, backAt: 15, want: []string{dead, stopped}},
		"dead near the end":   {diesAt: 15, want: []string{stopped}},
		"a one-time routine":  {diesAt: 1, once: true, want: []string{dead, stopped}},
		"paused meanwhile":    {diesAt: 1, meanwhile: `status = 'paused', next_at = NULL`, want: []string{dead, stopped}},
		"paused by failures":  {diesAt: 1, meanwhile: `status = 'auto_paused', next_at = NULL, pause_alerted_at = now()`, want: []string{dead, stopped}},
		"ended meanwhile":     {diesAt: 1, meanwhile: `status = 'ended', next_at = NULL`, want: []string{dead, stopped}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := watched(t, ways["one turn at a time"])
			f.exec(`UPDATE bots SET turn_limit_minutes = NULL`)
			var r Routine
			if c.once {
				r = f.once("watcher", "Boiler", 2*time.Hour, "")
				if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, RoutineSpec{Host: str(attic)}); err != nil {
					t.Fatal(err)
				}
			} else {
				r = f.repeats("Boiler", "2h", attic, "")
			}
			f.clock.Add(2 * time.Hour)
			f.pass()
			f.run(f.routineTurn(r.ID), "agent-away")
			f.inAttic("agent-away")
			if c.meanwhile != "" {
				f.exec(`UPDATE bot_routines SET `+c.meanwhile+` WHERE id = $1`, r.ID)
			}
			for minute := 1; minute <= 25; minute++ {
				switch minute {
				case c.diesAt:
					f.die(attic)
				case c.backAt:
					f.comeBack(attic)
				}
				f.clock.Add(time.Minute)
				f.pass()
			}
			if turn, _ := f.turn(f.oldestTurn(r.ID)); turn.Status != TurnFailed || !strings.Contains(turn.Error, "timed out after 20 minutes") {
				t.Fatalf("the turn = %s %q", turn.Status, turn.Error)
			}
			var titles []string
			for _, m := range f.push.msgs {
				titles = append(titles, m.Title)
			}
			if !slices.Equal(titles, c.want) {
				t.Errorf("alerts = %q, want %q", titles, c.want)
			}
		})
	}
}

func (f *engineFixture) oldestTurn(routine string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at LIMIT 1`, routine).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// A run that comes back to life with its computer, after it was given up on, posts nothing more and does not
// make the routine run twice.
func TestARunThatComesBackToLifeDoesNothingTwice(t *testing.T) {
	t.Parallel()
	t.Run("it was running", func(t *testing.T) {
		t.Parallel()
		f := watched(t, ways["one turn at a time"])
		r := f.repeats("Boiler", "3h", attic, "")
		f.clock.Add(3 * time.Hour)
		f.pass()
		old := f.routineTurn(r.ID)
		f.run(old, "agent-old")
		f.inAttic("agent-old")
		f.die(attic)
		f.clock.Add(121 * time.Minute)
		f.pass()
		f.comeBack(attic)
		if _, err := f.s.Reply(f.ctx, f.ann, attic, old, "The boiler is fine."); Status(err) != 409 {
			t.Errorf("a turn given up on replied: %v", err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, attic, old, "done"); Status(err) != 409 {
			t.Errorf("a turn given up on ended: %v", err)
		}
		f.exec(`UPDATE agents SET status = 'idle' WHERE id = 'agent-old'`)
		f.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ($1, 'agent-old', 'e1', now())`, attic)
		f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item, received_at) VALUES ($1, 'agent-old', 1, 1, $2, '{"type": "assistant_message", "text": "The boiler is fine."}', $2)`, attic, f.clock.Now())
		for range 3 {
			f.clock.Add(time.Minute)
			f.pass()
		}
		if n := f.count(`SELECT count(*) FROM bot_messages WHERE role = 'bot'`); n != 0 {
			t.Errorf("%d posts, want none", n)
		}
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 1 {
			t.Errorf("%d turns, want the one given up on until the next slot", n)
		}
		f.clock.Add(time.Hour)
		f.pass()
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 2 {
			t.Errorf("%d turns after the next slot, want 2", n)
		}
	})
	// Its start was sent, and the answer only came once the start was given up on.
	for name, ranAgain := range map[string]bool{"it was starting, and nothing ran since": false, "it was starting, and the routine ran since": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := watched(t, ways["one turn at a time"])
			r := f.repeats("Boiler", "30m", attic, "")
			f.clock.Add(30 * time.Minute)
			f.pass()
			old := f.routineTurn(r.ID)
			c, _, ok := f.started(old)
			if !ok {
				t.Fatal("it did not start")
			}
			f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, c.ID, f.clock.Now())
			f.die(attic)
			f.clock.Add(11 * time.Minute)
			f.pass()
			if x, _ := f.turn(old); x.Status != TurnFailed || !strings.Contains(x.Error, "attic-box is not connected") {
				t.Fatalf("the turn = %s %q", x.Status, x.Error)
			}
			f.comeBack(attic)
			if ranAgain {
				f.clock.Add(20 * time.Minute)
				f.pass()
				f.exec(`UPDATE commands SET status = 'expired' WHERE id = $1`, c.ID)
				f.serve(attic)
			}
			f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-old", WorkspaceID: "wks"}, "")
			x, _ := f.turn(old)
			stops := len(f.commands(hostclient.CancelAgentKind))
			if ranAgain && (x.Status != TurnFailed || stops != 1) || !ranAgain && (x.Status != TurnRunning || stops != 0) {
				t.Fatalf("the late one is %s, and %d agents were stopped", x.Status, stops)
			}
		})
	}
}

// Only a host that is there when the routine is due, and gives it a folder of its own, is taken, and only for a
// bot whose turns may work apart; the bot then takes no settings that would end that.
func TestWhichHostARoutineMayHave(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	f.host(f.bob, "bobs-box")
	for _, h := range []string{"old-box", "burst-box", "lap-box", "plain-box"} {
		f.host(f.ann, h)
	}
	f.exec(`UPDATE hosts SET features = array_append(features, 'bot_lanes') WHERE name <> 'plain-box'`)
	f.exec(`UPDATE hosts SET archived_at = now() WHERE name = 'old-box'`)
	f.exec(`UPDATE hosts SET ephemeral = true WHERE name = 'burst-box'`)
	f.exec(`UPDATE hosts SET intermittent = true WHERE name = 'lap-box'`)
	r := f.repeats("Boiler", "30m", "", "")
	refused := func(host, says string) {
		t.Helper()
		_, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, RoutineSpec{Host: &host})
		if Status(err) != 400 || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want a 400 that says %q", host, err, says)
		}
		if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watcher", RoutineSpec{Name: str("x"), Instructions: str("x"), Every: str("1h"), Host: &host}); Status(err) != 400 {
			t.Errorf("a new routine on %s: %v", host, err)
		}
	}
	for host, says := range map[string]string{"bobs-box": "not an enrolled host", "nowhere": "not an enrolled host", "old-box": "archived", "burst-box": "temporary", "lap-box": "comes and goes", "plain-box": "update Intelligence there"} {
		refused(host, says)
	}
	for set, says := range map[string]string{`repo = '/srv/app', runtime = 'paseo'`: "repository attached", `repo = '', runtime = 'container'`: "containers"} {
		f.exec(`UPDATE bots SET ` + set)
		refused(attic, says)
	}
	f.exec(`UPDATE bots SET repo = '', runtime = 'paseo'`)
	if n := f.count(`SELECT count(*) FROM bot_routines WHERE host IS NOT NULL`); n != 0 {
		t.Fatal("a refused host was kept")
	}

	set := func(host string) Routine {
		t.Helper()
		r, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, RoutineSpec{Host: &host})
		if err != nil || r.Host != host {
			t.Fatalf("host %q: %q (%v)", host, r.Host, err)
		}
		return r
	}
	set("host-1") // the bot's own, named
	set(attic)
	for _, p := range []Patch{{Repo: str("/srv/app")}, {RepoURL: str("github.com/example/app")}, {Runtime: str(RuntimeContainer)}} {
		_, err := f.s.Update(f.ctx, f.ann, owner, "watcher", p)
		if Status(err) != 409 || !strings.Contains(err.Error(), `"Boiler"`) {
			t.Errorf("%+v: %v, want a 409 that names the routine", p, err)
		}
	}
	other := "other"
	if r, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, RoutineSpec{Name: &other}); err != nil || r.Host != attic {
		t.Fatalf("another change moved it: %q (%v)", r.Host, err)
	}
	set("")
	if n := f.count(`SELECT count(*) FROM bot_routines WHERE host IS NULL`); n != 1 {
		t.Error("a cleared host is not NULL")
	}
}

func TestChangingRoutineHostWhileWaiting(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]RoutineSpec{
		"clear and pause":     {Host: str(""), Status: str(RoutinePaused)},
		"move and reschedule": {Host: str("spare-box"), Every: str("2h")},
		"move only":           {Host: str("spare-box")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := watched(t, ways["one turn at a time"])
			f.host(f.ann, "spare-box")
			f.laneHosts()
			r := f.repeats("Boiler", "30m", attic, "")
			f.die(attic)
			f.clock.Add(30 * time.Minute)
			f.pass()
			id := f.routineTurn(r.ID)
			f.clock.Add(alertAfter)
			f.pass()
			if f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status = 'queued' AND start_delayed_since IS NOT NULL AND start_failures = 0`, id) != 1 {
				t.Fatal("expected a run waiting for its computer without a failed start")
			}
			if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, edit); err != nil {
				t.Fatal(err)
			}
			if f.count(`SELECT count(*) FROM bot_routines WHERE id = $1 AND host_alerted_at IS NOT NULL`, r.ID) != 0 {
				t.Error("kept the old computer's outage alert")
			}
			f.pass()
			turn, _ := f.turn(id)
			if edit.Status != nil || edit.Every != nil {
				if turn.Status != TurnCanceled || turn.Host != "" {
					t.Errorf("waiting run = %s on %q, want canceled without a start", turn.Status, turn.Host)
				}
			} else if turn.Status != TurnStarting || turn.Host != "spare-box" {
				t.Errorf("waiting run = %s on %q, want starting on the new computer immediately", turn.Status, turn.Host)
			}
		})
	}
}

// What changes while a run waits or is at work: it goes, or stays, where the routine says as it starts.
func TestARoutinesHostChanges(t *testing.T) {
	t.Parallel()
	due := func(t *testing.T, host string) (*engineFixture, Routine) {
		f := watched(t, ways["one turn at a time"])
		return f, f.repeats("Boiler", "30m", host, "")
	}
	host := func(f *engineFixture, turn string) string {
		c, _, _ := f.started(turn)
		return c.Host
	}
	set := func(f *engineFixture, r Routine, host string) {
		f.t.Helper()
		if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watcher", r.ID, RoutineSpec{Host: &host}); err != nil {
			f.t.Fatal(err)
		}
	}
	t.Run("cleared while its run waits for it", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, attic)
		f.die(attic)
		f.clock.Add(30 * time.Minute)
		f.pass()
		turn := f.routineTurn(r.ID)
		if host(f, turn) != "" {
			t.Fatal("it started")
		}
		set(f, r, "")
		f.pass()
		if x, _ := f.turn(turn); host(f, turn) != "host-1" || x.Status != TurnStarting {
			t.Fatalf("the waiting run is %s on %q, want on the bot's host at once", x.Status, host(f, turn))
		}
	})
	t.Run("cleared while its run is at work", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, attic)
		f.clock.Add(30 * time.Minute)
		f.pass()
		turn := f.routineTurn(r.ID)
		f.run(turn, "agent-away")
		set(f, r, "")
		next, err := f.s.RunRoutine(f.ctx, f.ann, owner, "watcher", r.ID)
		if err == nil {
			t.Fatalf("a second run beside the first: %s", next)
		}
		chat := f.say("watcher", "", "Hello?")
		f.pass()
		if _, _, ok := f.started(chat); !ok {
			t.Error("the run that is still away holds the chat back")
		}
	})
	t.Run("given while an earlier run is at work", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, "")
		f.exec(`UPDATE bot_routines SET overlap_policy = 'queue'`)
		f.clock.Add(30 * time.Minute)
		f.pass()
		first := f.routineTurn(r.ID)
		f.run(first, "agent-own")
		set(f, r, attic)
		f.clock.Add(time.Second)
		second, err := f.s.RunRoutine(f.ctx, f.ann, owner, "watcher", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		if host(f, second) != "" {
			t.Fatal("two runs of one routine at once")
		}
		f.end(first, nil)
		f.pass()
		if host(f, second) != attic {
			t.Fatalf("run now went to %q", host(f, second))
		}
	})
	t.Run("the bot moves to the same one", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, attic)
		to := attic
		if _, err := f.s.Update(f.ctx, f.ann, owner, "watcher", Patch{Host: &to}); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(30 * time.Minute)
		chat := f.say("watcher", "", "Hello?")
		f.pass()
		if _, _, ok := f.started(chat); !ok || host(f, f.routineTurn(r.ID)) != "" {
			t.Fatal("on the bot's own host it is not counted with the bot's other turns")
		}
	})
	t.Run("its host is archived", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, attic)
		f.exec(`UPDATE hosts SET archived_at = now() WHERE name = $1`, attic)
		for range 45 {
			f.clock.Add(time.Minute)
			f.pass()
		}
		x, _ := f.turn(f.oldestTurn(r.ID))
		if x.Status != TurnQueued || !strings.Contains(x.Error, "attic-box: that host is archived") {
			t.Errorf("the turn = %s %q", x.Status, x.Error)
		}
		if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, "Boiler") {
			t.Errorf("alerts = %+v, want one", f.push.msgs)
		}
	})
	t.Run("the bot has no host", func(t *testing.T) {
		t.Parallel()
		f, r := due(t, attic)
		f.exec(`UPDATE bots SET host = ''`)
		f.clock.Add(30 * time.Minute)
		f.pass()
		f.serve(attic)
		if x, _ := f.turn(f.routineTurn(r.ID)); x.Status != TurnSucceeded || x.Host != attic {
			t.Fatalf("the turn = %s on %q", x.Status, x.Host)
		}
		// a new lane goes where the bot's folder is, not where only the routine runs
		err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			got, err := gateHost(f.ctx, tx, r.BotID, "")
			if got != "" {
				t.Errorf("the bot's folder is on %q", got)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// The run is told, in one line, which computer it is on and which the bot's other work has; no other is told anything.
func TestARunOnItsOwnHostIsToldWhere(t *testing.T) {
	t.Parallel()
	in := PromptInput{Bot: Bot{Name: "Watcher", Slug: "watcher", Host: "study-box", Runtime: RuntimePaseo}, Turn: Turn{Kind: "routine"},
		Routine: &Routine{Name: "Boiler", Instructions: "Look."}, Now: t0}
	system, turn := BuildPrompt(in)
	hash := SharedRulesHash(in.Bot)
	in.AwayHost = attic
	awaySystem, awayTurn := BuildPrompt(in)
	const line = "\nThis run is on the computer `attic-box`, as this routine always is; your other work runs on `study-box`.\n"
	if awaySystem != system || strings.Replace(awayTurn, line, "", 1) != turn || awayTurn == turn || SharedRulesHash(in.Bot) != hash {
		t.Errorf("the prompt of a run on its own host differs by more than one line:\n%s", awayTurn)
	}
	t.Logf("%d bytes more", len(awayTurn)-len(turn))

	f := watched(t, ways["one turn at a time"])
	away, own := f.repeats("Boiler", "30m", attic, ""), f.repeats("Inbox", "30m", "", "")
	f.clock.Add(30 * time.Minute)
	f.pass()
	for r, want := range map[string]bool{away.ID: true, own.ID: false} {
		_, a, ok := f.started(f.routineTurn(r))
		if !ok || strings.Contains(a.TurnPrompt, "This run is on the computer `attic-box`") != want || strings.Contains(a.Prompt, "This run is on the computer") != want {
			t.Errorf("routine %s: started %v, told %v", r, ok, !want)
		}
	}
}

// The gate runs on the routine's own computer, with the bot's files, companions of its skills too, as they are
// now. One that did not fit is named (keepFiles), as is all the server knows. A gate that fails there wakes nothing:
// the slot is gate_failed with why, and after three in a row the routine pauses and the owner is told.
func TestTheGateOfARoutineOnItsOwnHost(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	f.exec(`UPDATE hosts SET features = array_append(features, 'bot_keep_files')`)
	path := hostclient.BotSkillsDir + "/boiler/check.sh"
	if !hostclient.BotSkillCompanion(path) {
		t.Fatalf("%s is no companion file", path)
	}
	put := func(content string) {
		t.Helper()
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, "watcher", path, content, ""); err != nil {
			t.Fatal(err)
		}
	}
	put("one\n")
	r := f.repeats("Boiler", "30m", attic, "sh "+path)
	var last string
	gate := func() hostclient.BotGateRunArgs {
		t.Helper()
		f.clock.Add(30 * time.Minute)
		f.pass()
		var id, host string
		var args json.RawMessage
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text, host, args FROM commands WHERE kind = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
			hostclient.BotGateRunKind).Scan(&id, &host, &args); err != nil {
			t.Fatal(err)
		}
		if host != attic || id == last {
			t.Fatalf("the gate went to %q (%s after %s)", host, id, last)
		}
		last = id
		var a hostclient.BotGateRunArgs
		if err := json.Unmarshal(args, &a); err != nil {
			t.Fatal(err)
		}
		if a.LaneID != r.ID {
			t.Fatalf("the gate runs in folder %q", a.LaneID)
		}
		return a
	}
	sent := func(a hostclient.BotGateRunArgs) string {
		for _, x := range a.Files {
			if x.Path == path {
				return x.Content
			}
		}
		return ""
	}
	quiet := hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true}}
	if a := gate(); sent(a) != "one\n" || len(a.KeepFiles) != 0 {
		t.Errorf("the first gate there is sent %q", sent(a))
	}
	f.finish(last, hostclient.CommandSucceeded, quiet, "")
	put("two\n")
	if a := gate(); sent(a) != "two\n" {
		t.Errorf("after a change the gate is sent %q", sent(a))
	}
	f.finish(last, hostclient.CommandSucceeded, quiet, "")
	// 13 MB of other files that go first leave no room for a long script (a short one still fits)
	put("three\n" + strings.Repeat("# why\n", 20000))
	f.exec(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class) SELECT account_id, id, 'state/big' || n || '.json', repeat('x', 250000), repeat('0', 64), 'owner' FROM bots, generate_series(1, 52) n`)
	if a := gate(); sent(a) != "" || !slices.Contains(a.KeepFiles, path) {
		t.Errorf("a script that did not fit: sent %q, named %v", sent(a), a.KeepFiles)
	}
	turns := f.count(`SELECT count(*) FROM bot_turns`)
	failed := hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 127, Stderr: "sh: check.sh: not found"}}
	f.finish(last, hostclient.CommandSucceeded, failed, "")
	var status, reason string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings ORDER BY at DESC LIMIT 1`).Scan(&status, &reason); err != nil || status != "gate_failed" || !strings.Contains(reason, "exited 127") || !strings.Contains(reason, "not found") {
		t.Errorf("the slot is %s: %q (%v)", status, reason, err)
	}
	for range 2 {
		gate()
		f.finish(last, hostclient.CommandSucceeded, failed, "")
	}
	if n := f.count(`SELECT count(*) FROM bot_turns`); n != turns {
		t.Error("a failed gate woke the bot")
	}
	if got := f.routine(r.ID); got.Status != RoutineAutoPaused || len(f.push.msgs) != 1 {
		t.Errorf("after three the routine is %s, and the owner has %d notices", got.Status, len(f.push.msgs))
	}
	// testing it by hand runs it there too
	f.exec(`UPDATE bot_routines SET status = 'active', next_at = NULL`)
	f.e.GateTestWait = 10 * time.Millisecond
	if g, err := f.e.TestGate(f.ctx, f.ann, owner, "watcher", r.ID, ""); err != nil || g.Host != attic {
		t.Errorf("a test of the gate ran on %q (%v)", g.Host, err)
	}
}

// A goal that a run made does not wait for that run once its computer died.
func TestAGoalDoesNotWaitForARunOnADeadHost(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["two turns"])
	r := f.repeats("Boiler", "30m", attic, "")
	f.clock.Add(30 * time.Minute)
	f.pass()
	turn := f.routineTurn(r.ID)
	f.run(turn, "agent-away")
	f.inAttic("agent-away")
	g, err := f.s.HostCreateGoal(f.ctx, f.ann, attic, turn, CreateGoalInput{Objective: "Find a plumber"})
	if err != nil {
		t.Fatal(err)
	}
	rounds := `SELECT count(*) FROM bot_turns WHERE goal_id = $1 AND status = 'starting' AND host = 'host-1'`
	f.clock.Add(time.Minute)
	f.pass()
	if f.count(rounds, g.ID) != 0 {
		t.Fatal("its round started while the run that made it is at work")
	}
	f.die(attic)
	f.clock.Add(2 * time.Minute)
	f.pass()
	f.pass()
	if f.count(rounds, g.ID) != 1 {
		t.Fatal("its round waits for a dead computer")
	}
}

// The dispatch of the server before this one, verbatim (its lanes.go), to compare with.
const (
	beforeAwayBlocks = `(a.status IN ('starting', 'running') OR (a.own_folder AND a.status IN ('succeeded', 'failed') AND a.collected_at IS NULL AND a.agent_id <> ''
		AND a.finished_at > $2::timestamptz - interval '7 days')
	OR NOT a.own_folder AND a.status IN ('succeeded', 'failed') AND (a.collect_command_id IS NOT NULL AND a.collected_at IS NULL
		OR a.settled_at IS NULL AND a.agent_id <> '' AND a.finished_at > $2::timestamptz - interval '1 day'))`
	beforeAwayPlaces = `coalesce(b.max_turns, $3::int)`
	beforeAwayOne    = `(` + beforeAwayPlaces + ` = 1 OR b.runtime = 'paseo' AND (b.repo <> '' OR b.repo_url <> ''))`
	beforeAwayActive = `(SELECT count(*) FROM bot_turns r WHERE r.bot_id = t.bot_id AND r.kind <> 'comms' AND r.status IN ('starting', 'running'))`
	beforeAwayBeside = `(SELECT count(*) FROM bot_turns r WHERE r.bot_id = t.bot_id AND r.kind <> 'comms' AND r.status IN ('starting', 'running') AND NOT ` + previousMainR + `)`
	beforeAwayPlace  = `CASE WHEN b.owner_main THEN ` + previousMain + ` OR ` + beforeAwayBeside + ` < greatest(` + beforeAwayPlaces + ` - 1, 1)
			OR t.from_owner AND t.kind = 'message' AND ` + beforeAwayActive + ` < ` + beforeAwayPlaces + `
		ELSE ` + beforeAwayActive + ` < CASE WHEN t.kind = 'message' THEN ` + beforeAwayPlaces + ` ELSE greatest(` + beforeAwayPlaces + ` - 1, 1) END END`
	beforeAwayTopic = `(EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id AND (a.lane_id = t.lane_id
				OR a.kind <> 'comms' AND ` + beforeAwayOne + `) AND ` + beforeAwayBlocks + `)
		OR EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id AND a.kind = 'comms' AND a.status IN ('starting', 'running'))
		OR EXISTS (SELECT 1 FROM bot_turns q WHERE q.bot_id = t.bot_id AND q.kind NOT IN ('comms', 'reflect') AND q.status = 'queued'
			AND (q.start_retry_at IS NULL OR q.start_retry_at <= $2) AND true)
		OR (SELECT count(*) FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.kind <> 'comms' AND a.status IN ('starting', 'running')) >= greatest(` + beforeAwayPlaces + ` - 1, 1))`
	beforeAwayRank = `CASE WHEN t.kind = 'reflect' THEN 6 WHEN t.kind = 'comms' THEN 5 WHEN t.kind <> 'message' THEN 4 WHEN NOT b.owner_main THEN 0 WHEN ` + previousMain + ` THEN 0 WHEN t.from_owner THEN 1
		WHEN t.urgent THEN 2 ELSE 3 END`
	beforeAwayDispatch = `SELECT q.id::text FROM (
			SELECT DISTINCT ON (t.bot_id, t.lane_id) t.id, t.account_id, t.created_at,
				` + beforeAwayRank + ` AS rank,
				(t.kind = 'comms' OR ` + beforeAwayPlace + `) AS place FROM bot_turns t JOIN bots b ON b.id = t.bot_id
			WHERE t.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
			  AND coalesce(CASE WHEN t.kind = 'comms' THEN t.topic_due_at ELSE t.start_retry_at END, $2) <= $2
			  AND (t.kind <> 'comms' OR NOT ` + beforeAwayTopic + `)
			  AND NOT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.lane_id = t.lane_id AND ` + beforeAwayBlocks + `)
			ORDER BY t.bot_id, t.lane_id, CASE WHEN b.owner_main THEN ` + beforeAwayRank + ` END, t.created_at, t.id) q
		WHERE q.place ORDER BY q.rank, q.created_at, q.id LIMIT $1`
)

// listed is what dispatch would start, in order.
func (f *engineFixture) listed(q string) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, q, engineBatch, f.clock.Now(), DefaultMaxTurns)
	if err != nil {
		f.t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return ids
}

// A bot without such a routine starts the same turns in the same order as before, over many made-up states of its
// turns; and what the list picks, the start's own check under the lock takes as it did.
func TestWithNoRoutineOnAnotherHostNothingChanges(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 1))
	pick := func(xs ...string) string { return xs[rng.IntN(len(xs))] }
	f.exec(`UPDATE bots SET host = 'host-1' WHERE slug = 'beta-bot'`)
	f.ownerMain("gamma-bot", true)
	type lane struct{ bot, thread, kind, ref string }
	var lanes []lane
	for _, slug := range []string{"alpha-bot", "beta-bot", "gamma-bot"} {
		b, err := f.s.Get(f.ctx, f.ann, slug)
		if err != nil {
			t.Fatal(err)
		}
		host := map[bool]string{true: "host-1"}[slug == "beta-bot"] // named, but the bot's own
		for i := range 2 {
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, RoutineSpec{Name: str(fmt.Sprint(i)), Instructions: str("x"), Every: str("1h"), Host: &host})
			if err != nil {
				t.Fatal(err)
			}
			lanes = append(lanes, lane{b.ID, b.workThread(), "routine", r.ID})
		}
		p := f.asks("Topic of "+slug, "@"+slug+" look")
		lanes = append(lanes, lane{b.ID, b.DefaultThreadID, "message", ""}, lane{b.ID, b.workThread(), "message", ""}, lane{b.ID, f.thread(slug, "Side"), "goal", ""},
			lane{b.ID, b.workThread(), "reflect", ""}, lane{b.ID, f.str(`SELECT thread_id::text FROM bot_turns WHERE id = $1`, p.Wakes[0].TurnID), "comms", p.Topic.ID})
	}
	f.exec(`DELETE FROM bot_turns`)
	var started, some int
	for state := range 400 {
		f.exec(`DELETE FROM bot_turns`)
		f.exec(`UPDATE bots SET max_turns = nullif($1, 0) WHERE true`, rng.IntN(5))
		f.exec(`UPDATE bots SET repo = $1 WHERE slug = 'alpha-bot'`, pick("", "", "/srv/app"))
		for range 2 + rng.IntN(12) {
			l := lanes[rng.IntN(len(lanes))]
			at := f.clock.Now().Add(-time.Duration(rng.IntN(100)) * time.Minute)
			status := pick("queued", "queued", "queued", "starting", "running", "succeeded", "failed")
			var routine, topic, done, retry any
			switch l.kind {
			case "routine":
				routine = l.ref
			case "comms":
				topic = l.ref
			}
			if status == "succeeded" || status == "failed" {
				done = at.Add(time.Minute)
			}
			if status == "queued" && rng.IntN(5) == 0 {
				retry = f.clock.Now().Add(time.Duration(rng.IntN(20)-10) * time.Minute)
			}
			// what an index refuses is no state there can be
			_, err := f.d.Owner.Exec(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, topic_id, status, host, runtime, agent_id, own_folder, created_at, started_at, finished_at,
					start_retry_at, settled_at, collected_at, collect_command_id, from_owner, urgent)
				VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $7 = 'queued' THEN '' ELSE 'host-1' END, CASE WHEN $7 = 'queued' THEN '' ELSE 'paseo' END, CASE WHEN $7 IN ('queued', 'starting') THEN '' ELSE 'agent' END,
					$8, $9, $9, $10, $11, CASE WHEN $12 THEN $10::timestamptz END, CASE WHEN $13 THEN $10::timestamptz END, CASE WHEN $12 THEN gen_random_uuid() END, $14, $15)`,
				f.ann, l.bot, l.thread, l.kind, routine, topic, status, l.kind == "comms" || rng.IntN(2) == 0, at, done, retry, rng.IntN(2) == 0, rng.IntN(2) == 0, rng.IntN(2) == 0, rng.IntN(4) == 0)
			if err != nil && !isUnique(err, "") {
				t.Fatal(err)
			}
		}
		before, now := f.listed(beforeAwayDispatch), f.listed(`SELECT id FROM (`+dispatchSQL()+`) d`)
		if !slices.Equal(before, now) {
			t.Fatalf("state %d: before %v, now %v\n%s", state, before, now, f.str(`SELECT string_agg(to_jsonb(t)::text, E'\n') FROM bot_turns t`))
		}
		started += len(now)
		if len(now) > 1 {
			some++
		}
		if len(now) > 0 { // the check under the lock agrees with the list, for its first
			id := now[0]
			var bot, lane string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT bot_id::text, lane_id::text FROM bot_turns WHERE id = $1`, id).Scan(&bot, &lane); err != nil {
				t.Fatal(err)
			}
			err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
				b, err := loadBotAny(f.ctx, tx, f.ann, bot)
				if err != nil {
					return err
				}
				turn, err := lockTurn(f.ctx, tx, f.ann, id)
				if err != nil {
					return err
				}
				away, err := awayHost(f.ctx, tx, b, turn)
				if err != nil || away != "" {
					return errors.Join(err, fmt.Errorf("away on %q", away))
				}
				wait, _, err := f.e.mustWait(f.ctx, tx, b, turn, lane, false, f.clock.Now())
				if wait && !b.oneAtATime() {
					t.Errorf("state %d: the list has %s, and the check has it wait", state, id)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if started < 200 || some < 50 {
		t.Errorf("only %d starts, and %d states with several: too few to compare", started, some)
	}
}

func (f *engineFixture) str(sql string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

// The server before this one runs on this schema: every routine it makes has no host, one that has keeps it while
// that server changes and runs it (on the bot's own host), and what it started is counted as the bot's own.
func TestTheServerBeforeRoutineHostsRunsOnThisSchema(t *testing.T) {
	t.Parallel()
	f := watched(t, ways["one turn at a time"])
	b, err := f.s.Get(f.ctx, f.ann, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	r := f.repeats("Boiler", "30m", attic, "")
	f.exec(previousSaveRoutine, r.ID, "Boiler, renamed", "Look.", "", 1800, nil, "UTC", "", true, "skip", "background", 3, 0, "active", "", f.clock.Now().Add(time.Minute), f.clock.Now(), false)
	if got := f.routine(r.ID); got.Host != attic || got.Name != "Boiler, renamed" {
		t.Fatalf("after the previous server's change: %+v", got)
	}
	made := f.str(previousInsertRoutine, f.ann, b.ID, "Made there", "x", "", 3600, nil, "UTC", "", true, "skip", "background", 3, "active", f.clock.Now().Add(time.Hour), "account:ann", nil, t0, false)
	if n := f.count(`SELECT count(*) FROM bot_routines WHERE id = $1 AND host IS NULL`, made); n != 1 {
		t.Fatal("a routine of the previous server has a host")
	}

	// It queues, lists and starts the routine's run as any other, on the bot's host.
	turn := f.str(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at) VALUES ($1, $2, $3, 'routine', 'background', $4, 'scheduler', $5) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now())
	if got := f.listed(beforeAwayDispatch); !slices.Equal(got, []string{turn}) {
		t.Fatalf("the previous server would start %v, want %s", got, turn)
	}
	f.exec(`UPDATE bot_turns SET status = 'starting', host = 'host-1', runtime = 'paseo', started_at = $2, own_folder = false WHERE id = $1`, turn, f.clock.Now())
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE away`); n != 0 {
		t.Fatal("what it started is away")
	}
	// Back on this server that run counts as the bot's own until it ends.
	chat := f.say("watcher", "", "Hello?")
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Error("the chat started beside it")
	}

	// An away run that is queued again there loses the mark: its next start is where that server puts it.
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE id = $1`, turn)
	other := f.str(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, created_by, status, host, runtime, own_folder, away) VALUES ($1, $2, $3, 'routine', $4, 'scheduler', 'starting', $5, 'paseo', true, true) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, attic)
	f.exec(`UPDATE bot_turns SET status = 'queued', host = '' WHERE id = $1`, other)
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE away`); n != 0 {
		t.Error("a queued run is still away")
	}
}
