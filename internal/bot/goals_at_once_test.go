package bot

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// maxGoals sets how many goals the bot works on at once, as the owner does.
func (f *engineFixture) maxGoals(slug string, n int) {
	f.t.Helper()
	b, err := f.s.Update(f.ctx, f.ann, owner, slug, Patch{MaxGoals: &n})
	if err != nil || b.MaxGoals != n {
		f.t.Fatalf("maxGoals %d: %d %v", n, b.MaxGoals, err)
	}
}

// makeGoals gives slug a goal of each title, a second apart, with rounds to spare.
func (f *engineFixture) makeGoals(slug string, titles ...string) []Goal {
	f.t.Helper()
	var out []Goal
	for _, title := range titles {
		f.clock.Add(time.Second)
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, slug, CreateGoalInput{Title: title, Objective: title, MaxRounds: 100})
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, g)
	}
	return out
}

// statuses are slug's goals as "title status", oldest first.
func (f *engineFixture) statuses(slug string) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(string_agg(g.title || ' ' || g.status, ', ' ORDER BY g.created_at, g.id), '') FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE b.slug = $1`, slug).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *engineFixture) wantGoals(slug, want, when string) {
	f.t.Helper()
	if got := f.statuses(slug); got != want {
		f.t.Fatalf("%s: goals are %q, want %q", when, got, want)
	}
}

// turnsWhere are the turns where cond, oldest first.
func (f *engineFixture) turnsWhere(cond string, args ...any) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT id::text FROM bot_turns WHERE `+cond+` ORDER BY created_at, id`, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return ids
}

// oneTurn is the only turn where cond.
func (f *engineFixture) oneTurn(cond string, args ...any) string {
	f.t.Helper()
	ids := f.turnsWhere(cond, args...)
	if len(ids) != 1 {
		f.t.Fatalf("%d turns where %s, want 1", len(ids), cond)
	}
	return ids[0]
}

func TestABotWorksOnTwoGoalsAndTheRestWaitOldestFirst(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "scout")
	g := f.makeGoals("scout", "A", "B", "C", "D")
	f.wantGoals("scout", "A active, B active, C queued, D queued", "at first")
	f.pass()
	f.wantGoals("scout", "A active, B active, C queued, D queued", "after a pass")

	if _, err := f.s.CancelGoal(f.ctx, f.ann, owner, "scout", g[0].ID, ""); err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "A canceled, B active, C active, D queued", "with the first canceled")
	if _, err := f.s.PauseGoal(f.ctx, f.ann, owner, "scout", g[2].ID, ""); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantGoals("scout", "A canceled, B active, C paused, D active", "with the third paused")

	// a paused one resumes only with room, and says what runs; preempt takes the newest one's place
	_, err := f.s.ResumeGoal(f.ctx, f.ann, owner, "scout", g[2].ID, false)
	wantStatus(t, err, 409)
	if !strings.Contains(err.Error(), g[1].ID[:8]) || !strings.Contains(err.Error(), g[3].ID[:8]) {
		t.Errorf("the refusal names not both running goals: %v", err)
	}
	if _, err := f.s.ResumeGoal(f.ctx, f.ann, owner, "scout", g[2].ID, true); err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "A canceled, B active, C active, D paused", "with the third resumed first")

	// the setting: 1 to 5, and 0 for the default
	for _, bad := range []int{-1, 6} {
		_, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{MaxGoals: &bad})
		wantStatus(t, err, 400)
	}
	f.maxGoals("scout", 3)
	if _, err := f.s.ResumeGoal(f.ctx, f.ann, owner, "scout", g[3].ID, false); err != nil {
		t.Fatal(err)
	}
	f.makeGoals("scout", "E")
	f.wantGoals("scout", "A canceled, B active, C active, D active, E queued", "with room for three")
	f.maxGoals("scout", 5)
	f.pass()
	f.wantGoals("scout", "A canceled, B active, C active, D active, E active", "with room for five")
	// a paused bot starts none, and a new one does not go before those that wait
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'scout'`)
	f.exec(`UPDATE bot_goals SET status = 'canceled' WHERE title IN ('B', 'C')`)
	f.exec(`UPDATE bot_goals SET status = 'queued' WHERE title = 'E'`)
	f.makeGoals("scout", "F")
	f.wantGoals("scout", "A canceled, B canceled, C canceled, D active, E queued, F queued", "with the bot paused")
	f.maxGoals("scout", 0)
	if n := f.count(`SELECT count(*) FROM bots WHERE slug = 'scout' AND max_goals IS NULL`); n != 1 {
		t.Error("0 is not kept as the default")
	}
}

// The database and the code read one rule.
func TestTheGoalLimitIsOneRule(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "scout")
	for _, c := range []struct {
		set  string
		want int
	}{
		{"max_goals = NULL", 2}, {"max_goals = 1", 1}, {"max_goals = 5", 5}, {"max_turns = 1", 5}, {"max_goals = NULL, max_turns = 20", 2},
		{"max_goals = 4, repo = '/srv/app'", 1}, {"repo = '', repo_url = 'github.com/example/app'", 1}, {"runtime = 'container'", 4},
	} {
		f.exec(`UPDATE bots SET ` + c.set + ` WHERE slug = 'scout'`)
		b, err := f.s.Get(f.ctx, f.ann, "scout")
		if err != nil {
			t.Fatal(err)
		}
		if n := f.count(`SELECT bot_goal_limit(b) FROM bots b WHERE slug = 'scout'`); n != c.want || b.goalsAtOnce() != c.want {
			t.Errorf("after %s: %d in the database, %d in the code, want %d", c.set, n, b.goalsAtOnce(), c.want)
		}
	}
	if err := f.d.Owner.QueryRow(f.ctx, `UPDATE bots SET max_goals = 6 WHERE slug = 'scout' RETURNING 1`).Scan(new(int)); err == nil {
		t.Error("the database took 6")
	}
}

// Two servers (a rolling deploy) promote, create, resume and complete at the same moments, and one of them
// is replaced on the way: the bot never has a third goal, and in the end no place is left empty.
func TestTwoServersNeverStartAThirdGoal(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	f.exec(`CREATE TABLE seen (n int)`)
	f.exec(`CREATE FUNCTION see() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		INSERT INTO seen SELECT count(*) FROM bot_goals WHERE bot_id = NEW.bot_id AND status IN ('active', 'auditing'); RETURN NULL; END $$`)
	f.exec(`CREATE CONSTRAINT TRIGGER see AFTER INSERT OR UPDATE ON bot_goals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION see()`)
	other := f.secondServer()
	for round := range 12 {
		f.clock.Add(time.Second)
		if round == 6 { // the first server restarts
			f.e = NewEngine(f.s)
			f.e.Logf = t.Logf
		}
		running := f.turnsWhereGoal(b.ID)
		start := make(chan struct{})
		var wg sync.WaitGroup
		do := func(what string, fn func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := fn(); err != nil && Status(err) != 409 {
					t.Errorf("round %d, %s: %v", round, what, err)
				}
			}()
		}
		for i, s := range []*Engine{f.e, other} {
			do("advance", func() error { return s.advanceGoals(f.ctx) })
			do("create", func() error {
				_, err := s.Store.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Objective: fmt.Sprintf("Goal %d of server %d", round, i)})
				return err
			})
			if i < len(running) && round%2 == 1 {
				do("cancel", func() error {
					_, err := s.Store.CancelGoal(f.ctx, f.ann, owner, b.ID, running[i], "")
					return err
				})
			}
		}
		close(start)
		wg.Wait()
		if n := f.count(`SELECT count(*) FROM bot_goals WHERE bot_id = $1 AND status IN ('active', 'auditing')`, b.ID); n > 2 {
			t.Fatalf("round %d: %d goals run", round, n)
		}
	}
	if n := f.count(`SELECT max(n) FROM seen`); n != 2 {
		t.Errorf("at most %d goals ran at once, want 2", n)
	}
	if err := f.e.advanceGoals(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_goals WHERE bot_id = $1 AND status IN ('active', 'auditing')`, b.ID); n != 2 {
		t.Errorf("%d goals run in the end, want 2", n)
	}
}

// turnsWhereGoal are the ids of the bot's running goals.
func (f *engineFixture) turnsWhereGoal(bot string) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT id::text FROM bot_goals WHERE bot_id = $1 AND status IN ('active', 'auditing') ORDER BY created_at, id`, bot)
	if err != nil {
		f.t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return ids
}

// The database itself refuses a third goal: of two transactions that each saw room, and take no lock of
// their own, the second waits for the first and is refused, at any isolation level.
func TestTheDatabaseRefusesAThirdGoal(t *testing.T) {
	t.Parallel()
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		t.Run(string(iso), func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "scout")
			f.makeGoals("scout", "A", "B", "C", "D")
			f.exec(`UPDATE bot_goals SET status = 'paused' WHERE title = 'B'`)

			begin := func() pgx.Tx {
				tx, err := f.d.Owner.BeginTx(f.ctx, pgx.TxOptions{IsoLevel: iso})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
				var n int
				if err := tx.QueryRow(f.ctx, `SELECT count(*) FROM bot_goals WHERE status IN ('active', 'auditing')`).Scan(&n); err != nil || n != 1 {
					t.Fatalf("%d goals run (%v), want 1", n, err)
				}
				return tx
			}
			one, two := begin(), begin()
			if _, err := one.Exec(f.ctx, `UPDATE bot_goals SET status = 'active' WHERE title = 'C'`); err != nil {
				t.Fatal(err)
			}
			got := make(chan error, 1)
			go func() {
				_, err := two.Exec(f.ctx, `UPDATE bot_goals SET status = 'active' WHERE title = 'D'`)
				got <- cmp.Or(err, two.Commit(f.ctx))
			}()
			select {
			case err := <-got:
				t.Fatalf("the second did not wait for the first: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := one.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-got; err == nil || iso == pgx.ReadCommitted && !isUnique(err, "bot_goals_running_limit") {
				t.Fatalf("a third goal: %v", err)
			}
			f.wantGoals("scout", "A active, B paused, C active, D queued", "after both")
			// nor in one statement, nor by writing the place itself
			for _, sql := range []string{`UPDATE bot_goals SET status = 'auditing'`, `UPDATE bot_goals SET status = 'active', running_slot = 4 WHERE title = 'D'`} {
				if _, err := f.d.Owner.Exec(f.ctx, sql); !isUnique(err, "bot_goals_running_limit") {
					t.Errorf("%s: %v", sql, err)
				}
			}
		})
	}
}

type simulated struct {
	kinds   []string // what started, in order: a goal's title, else the turn's kind
	most    int      // goal rounds at work at once, at most
	waited  map[string]time.Duration
	longest map[string]int // for each goal, rounds of others started in a row
}

// spin runs the bot for d: each goal's round takes round, any other turn ten seconds.
func (f *engineFixture) spin(d, round time.Duration, each func(at time.Duration)) simulated {
	f.t.Helper()
	out := simulated{waited: map[string]time.Duration{}, longest: map[string]int{}}
	since := map[string]time.Time{}
	began := f.clock.Now()
	for f.clock.Now().Sub(began) < d {
		if each != nil {
			each(f.clock.Now().Sub(began))
		}
		f.pass()
		for _, id := range f.turnsWhere(`status = 'starting'`) {
			f.run(id, "agent-"+id[:8])
			since[id] = f.clock.Now()
			turn, _ := f.turn(id)
			what := turn.Kind
			if turn.GoalID != nil {
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT title FROM bot_goals WHERE id = $1`, *turn.GoalID).Scan(&what); err != nil {
					f.t.Fatal(err)
				}
			}
			out.kinds = append(out.kinds, what)
			out.waited[what] = max(out.waited[what], f.clock.Now().Sub(turn.CreatedAt))
		}
		out.most = max(out.most, len(f.turnsWhere(`kind = 'goal' AND status = 'running'`)))
		for _, id := range f.turnsWhere(`status = 'running'`) {
			turn, _ := f.turn(id)
			long := 10 * time.Second
			if turn.GoalID != nil {
				long = round
			}
			if f.clock.Now().Sub(since[id]) < long {
				continue
			}
			if turn.GoalID != nil {
				if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{Decision: GoalDecisionContinue, Progress: "More done"}); err != nil {
					f.t.Fatal(err)
				}
			}
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", id, "done"); err != nil {
				f.t.Fatal(err)
			}
			now := f.clock.Now()
			f.report("agent-"+id[:8], "closed", &now)
			f.synced("agent-" + id[:8]) // as it was before it closed
			f.clock.Add(2 * time.Second)
			f.pass()
			f.clock.Add(goalRoundGap + time.Second) // the host is slow to send the files back
			f.collect(id, nil)
			f.pass() // as the server makes one when a host command ends
		}
		f.clock.Add(5 * time.Second)
	}
	return out
}

// Two goals share the bot's turns: with one place for work beside the chat (or one place in all) their rounds
// alternate, with two they overlap. The owner's message never waits for them where a place is kept for chat, a
// routine that falls due goes after the round at work, and what goes only when nothing else is due (a topic in
// Channels, a reflection) still gets its turn.
func TestTwoGoalsShareTheTurnsFairly(t *testing.T) {
	t.Parallel()
	const round = 10 * time.Minute
	for _, turns := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("%d turns at once", turns), func(t *testing.T) {
			t.Parallel()
			f := commsFixture(t)
			f.maxTurns("alpha-bot", turns)
			f.makeGoals("alpha-bot", "A", "B", "C")
			var routine, chat, topic, reflection bool
			ran := f.spin(3*time.Hour, round, func(at time.Duration) {
				if at > 65*time.Minute && !routine {
					routine = true
					f.everyMinute("alpha-bot")
					f.exec(`UPDATE bot_routines SET every_seconds = 3600`)
				}
				if at > 70*time.Minute && !chat {
					chat = true
					f.say("alpha-bot", "", "How is it going?")
				}
				if at > 80*time.Minute && !topic {
					topic = true
					f.asks("Plan", "@alpha-bot think about it")
				}
				if at > 110*time.Minute && !reflection {
					reflection = true
					if _, _, err := f.s.Reflect(f.ctx, f.ann, owner, "alpha-bot"); err != nil {
						t.Fatal(err)
					}
				}
			})
			t.Logf("%v, waited %v", ran.kinds, ran.waited)
			n := map[string]int{}
			var goals []string
			for _, k := range ran.kinds {
				n[k]++
				if k == "A" || k == "B" {
					goals = append(goals, k)
				}
			}
			if n["C"] != 0 {
				t.Error("the third goal ran")
			}
			if d := n["A"] - n["B"]; n["A"] < 6 || d < -1 || d > 1 {
				t.Errorf("A had %d rounds and B %d", n["A"], n["B"])
			}
			if turns < 3 {
				for i := 1; i < len(goals); i++ {
					if goals[i] == goals[i-1] {
						t.Errorf("%s went twice in a row: %v", goals[i], goals)
						break
					}
				}
			}
			if want := max(turns-1, 1); ran.most != want {
				t.Errorf("%d rounds at once, want %d", ran.most, want)
			}
			if most := map[bool]time.Duration{true: round + time.Minute, false: 5 * time.Second}[turns == 1]; n["message"] != 1 || ran.waited["message"] > most {
				t.Errorf("%d chats, the message waited %v", n["message"], ran.waited["message"])
			}
			if n["routine"] < 2 || ran.waited["routine"] > round+time.Minute {
				t.Errorf("%d runs of the routine, one waited %v", n["routine"], ran.waited["routine"])
			}
			if n["comms"] != 1 || ran.waited["comms"] > 3*round {
				t.Errorf("%d topic turns, waited %v", n["comms"], ran.waited["comms"])
			}
			if n["reflect"] != 1 || ran.waited["reflect"] > 3*round {
				t.Errorf("%d reflections, waited %v", n["reflect"], ran.waited["reflect"])
			}
		})
	}
}

// A bot whose turns share a checkout keeps one goal at a time. Given one while two goals run, or a lower
// setting, it ends the rounds at work and puts the newer goal back in the queue with all it has done.
func TestMoreGoalsThanTheBotMayRunGoBackInTheQueue(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(f *engineFixture, back bool){
		"a shared checkout": func(f *engineFixture, back bool) {
			repo := "/srv/checkout"
			if back {
				repo = ""
			}
			if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Repo: &repo}); err != nil {
				f.t.Fatal(err)
			}
		},
		"a lower setting": func(f *engineFixture, back bool) { f.maxGoals("scout", map[bool]int{false: 1}[back]) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.busyBot(f.ann, "scout")
			g := f.makeGoals("scout", "A", "B", "C")
			f.pass()
			a, b := f.oneTurn(`goal_id = $1`, g[0].ID), f.oneTurn(`goal_id = $1`, g[1].ID)
			f.run(a, "agent-a")
			f.run(b, "agent-b")

			change(f, false)
			f.pass()
			f.wantGoals("scout", "A active, B active, C queued", "while both rounds are at work")
			if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", b, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Half of B"}); err != nil {
				t.Fatal(err)
			}
			f.end(b, map[string]string{"pages/b.md": "b\n"})
			f.pass()
			f.wantGoals("scout", "A active, B queued, C queued", "once B's round is over")
			if got := f.goal(Bot{ID: g[1].BotID}, g[1].ID, GoalQueued); got.RoundCount != 1 || got.LastProgress != "Half of B" {
				t.Errorf("B lost what it had: %+v", got)
			}
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND author = 'goal-engine' AND body LIKE 'Back in the queue: this bot works on one goal at a time now.%'`, g[1].ThreadID); n != 1 {
				t.Errorf("%d notes in its thread say why, want 1", n)
			}
			if f.file("scout", "pages/b.md") != "b\n" {
				t.Error("its files were lost")
			}
			_, err := f.s.ResumeGoal(f.ctx, f.ann, owner, "scout", g[1].ID, false)
			wantStatus(t, err, 409)

			// one at a time from here, the oldest first
			if _, err := f.s.CancelGoal(f.ctx, f.ann, owner, "scout", g[0].ID, ""); err != nil {
				t.Fatal(err)
			}
			f.wantGoals("scout", "A canceled, B active, C queued", "with A canceled")
			// and two again once it may
			change(f, true)
			f.pass()
			f.wantGoals("scout", "A canceled, B active, C active", "with room again")
		})
	}
}

// Each of two running goals is its own: who names none means the one of its thread, and in the main chat the
// server asks which.
func TestNoGoalIsTakenForAnother(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "scout")
	g := f.makeGoals("scout", "A", "B")
	last := func(thread string) (body string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE thread_id = $1 AND author = 'goal-command' ORDER BY id DESC LIMIT 1`, thread).Scan(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	for _, cmd := range []string{"/goal pause", "/goal cancel"} {
		f.say("scout", "", cmd)
		if s := last(b.DefaultThreadID); !strings.Contains(s, g[0].ID[:8]) || !strings.Contains(s, g[1].ID[:8]) {
			t.Errorf("%s with two running goals: %q", cmd, s)
		}
	}
	f.wantGoals("scout", "A active, B active", "after a /goal that names none")
	f.say("scout", g[0].ThreadID, "/goal pause")
	f.wantGoals("scout", "A paused, B active", "after /goal pause in A's thread")
	f.say("scout", "", "/goal resume")
	f.wantGoals("scout", "A active, B active", "after /goal resume")
	f.say("scout", "", "/goal")
	if s := last(b.DefaultThreadID); !strings.Contains(s, "**A**") || !strings.Contains(s, "**B**") {
		t.Errorf("/goal shows %q", s)
	}
	f.makeGoals("scout", "C")
	f.say("scout", "", "/goal Water the plants")
	if s := last(b.DefaultThreadID); !strings.Contains(s, "after one of its 2 active goals finishes") {
		t.Errorf("a queued goal says %q", s)
	}

	// a round that names no goal acts on its own, whichever was started or changed last
	f.pass()
	rounds := []string{f.oneTurn(`goal_id = $1 AND status <> 'canceled'`, g[0].ID), f.oneTurn(`goal_id = $1`, g[1].ID)}
	for i, id := range rounds {
		f.run(id, fmt.Sprintf("agent-%d", i))
		got, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{Decision: GoalDecisionContinue, Progress: "On it"})
		if err != nil || got.ID != g[i].ID {
			t.Errorf("round of %s checkpointed %s (%v)", g[i].Title, got.Title, err)
		}
	}
	if got, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", rounds[0], "", "", "enough"); err != nil || got.ID != g[0].ID {
		t.Errorf("A's round paused %s (%v)", got.Title, err)
	}

	// a chat turn that makes a goal checkpoints that one
	if _, err := f.s.CancelGoal(f.ctx, f.ann, owner, "scout", g[1].ID, ""); err != nil {
		t.Fatal(err)
	}
	chat := f.say("scout", "", "Sort the garage, will you?")
	f.pass()
	f.run(chat, "agent-chat")
	f.exec(`UPDATE bot_goals SET status = 'canceled' WHERE title = 'Water the plants'`)
	mine, err := f.s.HostCreateGoal(f.ctx, f.ann, "host-1", chat, CreateGoalInput{Title: "D", Objective: "Sort the garage"})
	if err != nil || mine.Status != GoalActive {
		t.Fatalf("goal = %+v (%v)", mine, err)
	}
	f.clock.Add(time.Second)
	f.exec(`UPDATE bot_goals SET updated_at = $1 WHERE title = 'C'`, f.clock.Now())
	if got, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", chat, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Begun"}); err != nil || got.ID != mine.ID {
		t.Errorf("the chat checkpointed %s (%v)", got.Title, err)
	}
}

// An answer goes to the goal that asked, though another runs and another asks; it goes on at once when there is
// room, else first in line, and says what for.
func TestAnAnswerGoesToTheRightGoalOfSeveral(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	first := f.askingGoal(b, "Plan the picnic", "", "Saturday or Sunday?")
	f.clock.Add(time.Second)
	second := f.askingGoal(b, "Order the cake", "", "Lemon or plum?")
	f.makeGoals("scout", "Sort the photos")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, first.ThreadID, "Sunday")
	if err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "Plan the picnic active, Order the cake needs_input, Sort the photos active", "with one place free")
	if turn, _ := f.turn(m.TurnID); turn.GoalID == nil || *turn.GoalID != first.ID {
		t.Fatalf("the answer's turn = %+v", turn)
	}
	f.makeGoals("scout", "Count the lamps")
	if m, err = f.s.PostMessage(f.ctx, f.ann, owner, b.ID, second.ThreadID, "Plum"); err != nil || m.TurnID != "" {
		t.Fatalf("an answer past the limit: turn %q (%v)", m.TurnID, err)
	}
	f.wantGoals("scout", "Plan the picnic active, Order the cake queued, Sort the photos active, Count the lamps queued", "with no place free")
	var note string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE thread_id = $1 AND author = 'goal-engine' ORDER BY id DESC LIMIT 1`, second.ThreadID).Scan(&note); err != nil ||
		!strings.Contains(note, "**Plan the picnic** or **Sort the photos** is done") {
		t.Fatalf("the thread says %q (%v)", note, err)
	}
	if _, err := f.s.CancelGoal(f.ctx, f.ann, owner, b.ID, first.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "Plan the picnic canceled, Order the cake active, Sort the photos active, Count the lamps queued", "with a place free again")
	// its round has the answer, and only it
	f.pass()
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = $1 WHERE status IN ('starting', 'queued') AND goal_id <> $2`, f.clock.Now(), second.ID)
	f.clock.Add(goalRoundGap)
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	args := startArgs(t, starts[len(starts)-1])
	if !strings.Contains(args.TurnPrompt, second.ID) || !strings.Contains(args.TurnPrompt, "Plum") || strings.Contains(args.TurnPrompt, "Sunday") {
		t.Fatalf("the round's prompt:\n%s", args.TurnPrompt)
	}
}

// A goal that stalls, or spends its rounds, pauses alone, and the next takes its place.
func TestOneOfTwoGoalsPausesAlone(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{"stalled": `stall_limit = 1`, "max_rounds_reached": `max_rounds = 1`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.busyBot(f.ann, "scout")
			g := f.makeGoals("scout", "A", "B", "C")
			f.exec(`UPDATE bot_goals SET `+set+` WHERE id = $1`, g[0].ID)
			f.pass()
			a, b := f.oneTurn(`goal_id = $1`, g[0].ID), f.oneTurn(`goal_id = $1`, g[1].ID)
			f.run(a, "agent-a")
			f.run(b, "agent-b")
			no := name != "stalled"
			if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", a, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Hm", MadeProgress: &no}); err != nil {
				t.Fatal(err)
			}
			f.end(a, nil)
			f.pass()
			f.wantGoals("scout", "A paused, B active, C active", "after A's round")
			if n := f.count(`SELECT count(*) FROM bot_goals WHERE id = $1 AND pause_reason = $2`, g[0].ID, name); n != 1 {
				t.Errorf("A is not paused for %s", name)
			}
			if x, _ := f.turn(b); x.Status != TurnRunning {
				t.Errorf("B's round is %s", x.Status)
			}
		})
	}
}

// Two rounds that end at the same time both keep what they wrote, also in one file, and both goals move on,
// though two servers settle them at once.
func TestTwoRoundsThatEndTogetherBothSaveMEMORY(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "scout")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "scout", "MEMORY.md", "# Memory\n\n## People\n- one\n\n## Projects\n- alpha\n", ""); err != nil {
		t.Fatal(err)
	}
	g := f.makeGoals("scout", "A", "B", "C", "D")
	f.pass()
	other := f.secondServer()
	rounds := []string{f.oneTurn(`goal_id = $1`, g[0].ID), f.oneTurn(`goal_id = $1`, g[1].ID)}
	for i, id := range rounds {
		f.run(id, fmt.Sprintf("agent-%d", i))
	}
	f.exec(`UPDATE bot_goals SET status = 'auditing' WHERE id = ANY($1)`, []string{g[0].ID, g[1].ID})
	f.exec(`UPDATE bot_turns SET goal_phase = 'audit' WHERE id = ANY($1)`, rounds)
	for i, id := range rounds {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{Decision: GoalDecisionComplete, Progress: "Checked"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", id, "done"); err != nil {
			t.Fatal(err)
		}
		now := f.clock.Now()
		f.report(fmt.Sprintf("agent-%d", i), "closed", &now)
		f.synced(fmt.Sprintf("agent-%d", i))
	}
	f.clock.Add(2 * time.Second)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, e := range []*Engine{f.e, other} {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = e.settleTurn(f.ctx, f.ann, rounds[i]) }()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "A completed, B completed, C active, D active", "after both ended")
	f.collect(rounds[0], map[string]string{"MEMORY.md": "# Memory\n\n## People\n- one\n- two (A)\n\n## Projects\n- alpha\n"})
	f.collect(rounds[1], map[string]string{"MEMORY.md": "# Memory\n\n## People\n- one\n\n## Projects\n- alpha\n- beta (B)\n"})
	if got, want := f.file("scout", "MEMORY.md"), "# Memory\n\n## People\n- one\n- two (A)\n\n## Projects\n- alpha\n- beta (B)\n"; got != want {
		t.Errorf("MEMORY.md = %q, want %q", got, want)
	}
}

// Archiving ends both goals and frees both places; brought back, the bot can work on two again.
func TestArchiveAndUnarchiveWithTwoRunningGoals(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	f.maxGoals("scout", 3)
	f.makeGoals("scout", "A", "B", "C", "D")
	if err := f.s.Delete(f.ctx, f.ann, owner, "scout"); err != nil {
		t.Fatal(err)
	}
	f.wantGoals("scout", "A canceled, B canceled, C canceled, D canceled", "archived")
	if n := f.count(`SELECT count(*) FROM bot_goals WHERE running_slot IS NOT NULL`); n != 0 {
		t.Errorf("%d places are still taken", n)
	}
	back, err := f.s.Unarchive(f.ctx, f.ann, owner, b.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if back.Bot.MaxGoals != 3 {
		t.Errorf("it came back with maxGoals %d, want 3", back.Bot.MaxGoals)
	}
	f.pass()
	f.makeGoals("scout", "E", "F", "G", "H")
	if got := f.statuses("scout"); !strings.HasSuffix(got, "E active, F active, G active, H queued") {
		t.Errorf("goals are %q", got)
	}
}

// After a restart the engine goes on with both goals, and starts neither's round twice.
func TestARestartWithTwoRunningGoals(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "scout")
	g := f.makeGoals("scout", "A", "B", "C")
	f.pass()
	rounds := []string{f.oneTurn(`goal_id = $1`, g[0].ID), f.oneTurn(`goal_id = $1`, g[1].ID)}
	for i, id := range rounds {
		f.run(id, fmt.Sprintf("agent-%d", i))
	}
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.pass()
	f.pass()
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 2 {
		t.Fatalf("%d starts after a restart, want 2", n)
	}
	for _, id := range rounds {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{Decision: GoalDecisionContinue, Progress: "On"}); err != nil {
			t.Fatal(err)
		}
		f.end(id, nil)
	}
	f.clock.Add(goalRoundGap)
	f.pass()
	f.wantGoals("scout", "A active, B active, C queued", "after both rounds")
	if ids := f.turnsWhere(`goal_id = ANY($1) AND goal_round = 2`, []string{g[0].ID, g[1].ID}); len(ids) != 2 {
		t.Errorf("%d second rounds, want 2", len(ids))
	}
}

// A turn's chat that made two goals settles each by its own checkpoint.
func TestATurnThatMadeTwoGoalsSettlesBoth(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "scout")
	chat := f.say("scout", "", "Two things, please.")
	f.pass()
	f.run(chat, "agent-chat")
	var ids []string
	for _, title := range []string{"A", "B"} {
		f.clock.Add(time.Second)
		g, err := f.s.HostCreateGoal(f.ctx, f.ann, "host-1", chat, CreateGoalInput{Title: title, Objective: title})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, g.ID)
	}
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", chat, CheckpointInput{Decision: GoalDecisionContinue, Progress: "?"}); Status(err) != 409 {
		t.Errorf("a checkpoint that names neither: %v", err)
	}
	for i, d := range []string{GoalDecisionNeedsInput, GoalDecisionAudit} {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", chat, CheckpointInput{GoalID: ids[i], Decision: d, Progress: "First look", Reason: "Which one?"}); err != nil {
			t.Fatal(err)
		}
	}
	f.end(chat, nil)
	f.wantGoals("scout", "A needs_input, B auditing", "once the chat ended")
}

// Whoever works on a bot's goals has the bot's lock before anything else that names the bot, so of two at once the
// second waits for the first and neither for the other: the end of a chat that checkpointed a goal, and a turn
// that pauses or cancels one.
func TestTheBotIsLockedBeforeItsGoals(t *testing.T) {
	t.Parallel()
	for name, does := range map[string]func(f *engineFixture, chat, goal string) error{
		"a chat that checkpointed ends": func(f *engineFixture, chat, goal string) error {
			return f.e.settleTurn(f.ctx, f.ann, chat)
		},
		"a turn pauses": func(f *engineFixture, chat, goal string) error {
			_, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", chat, goal, "", "enough")
			return err
		},
		"a turn cancels": func(f *engineFixture, chat, goal string) error {
			_, err := f.s.HostCancelGoal(f.ctx, f.ann, "host-1", chat, goal, "enough")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			b := f.busyBot(f.ann, "scout")
			chat := f.say("scout", "", "Sort the garage, will you?")
			f.pass()
			f.run(chat, "agent-chat")
			g, err := f.s.HostCreateGoal(f.ctx, f.ann, "host-1", chat, CreateGoalInput{Title: "A", Objective: "Sort the garage"})
			if err != nil {
				t.Fatal(err)
			}
			if name == "a chat that checkpointed ends" {
				if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", chat, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Begun"}); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.Done(f.ctx, f.ann, "host-1", chat, "done"); err != nil {
					t.Fatal(err)
				}
				f.agent("agent-chat", "idle", 1, "I have begun.") // the end posts this: a row that names the bot
				f.clock.Add(time.Minute)
			}
			tx, err := f.d.Owner.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.ctx) }()
			// holds up who locks the bot, not who only names it
			if _, err := tx.Exec(f.ctx, `SELECT 1 FROM bots WHERE id = $1 FOR NO KEY UPDATE`, b.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- does(f, chat, g.ID) }()
			deadline := time.Now().Add(10 * time.Second)
			for f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("it never waited for the bot")
				}
				time.Sleep(10 * time.Millisecond)
			}
			for what, q := range map[string]string{
				"the bot":  `SELECT 1 FROM bots WHERE id = $1 FOR UPDATE NOWAIT`,
				"its goal": `SELECT 1 FROM bot_goals WHERE bot_id = $1 FOR UPDATE NOWAIT`,
			} {
				if err := pgx.BeginFunc(f.ctx, tx, func(sp pgx.Tx) error { _, err := sp.Exec(f.ctx, q, b.ID); return err }); err != nil {
					t.Errorf("while it waits for the bot it holds %s: %v", what, err)
				}
			}
			if err := tx.Rollback(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A goal given to a paused bot says what it waits for: the bot, which starts no goal until it goes on.
func TestAQueuedGoalOfAPausedBotWaitsForTheBot(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	f.makeGoals("scout", "A", "B", "C")
	paused := StatusPaused
	if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Status: &paused}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "scout", "", "/goal Water the plants"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND author = 'goal-command' AND body LIKE '%(will start automatically after the bot is resumed, when its turn comes)%'`, b.DefaultThreadID); n != 1 {
		t.Error("the answer does not say that it waits for the bot")
	}
}

// The proposal's card says in plain words what the setting does, and the setting survives an undo of a state
// from a server that did not know it.
func TestAProposalOfGoalsAtOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	f.maxGoals("scout", 4)
	err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		_, before, after, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", b.ID, "", []byte(`{"maxGoals": 0}`))
		if err != nil {
			return err
		}
		var label, effect, old, now string
		if err := tx.QueryRow(f.ctx, `SELECT e->>'label', e->>'effect', e->>'old', e->>'new' FROM jsonb_array_elements(bot_setting_effects(bot_update_diff($1, $2))) e`, before, after).Scan(&label, &effect, &old, &now); err != nil {
			return err
		}
		if got := []string{label, old, now}; !slices.Equal(got, []string{"Goals at once", "4", "2 (default)"}) || !strings.HasPrefix(effect, "Works on up to 2 goals at once; the others wait") {
			t.Errorf("card = %q: %q", got, effect)
		}
		if _, _, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", b.ID, before, after); err != nil || stale {
			t.Errorf("apply: stale %v, %v", stale, err)
		}
		var kept *int
		if err := tx.QueryRow(f.ctx, `SELECT max_goals FROM bots WHERE id = $1`, b.ID).Scan(&kept); err != nil || kept != nil {
			t.Errorf("max_goals = %v (%v), want NULL", kept, err)
		}
		if _, err := tx.Exec(f.ctx, `UPDATE bots SET max_goals = 3 WHERE id = $1`, b.ID); err != nil {
			return err
		}
		x, _, err := loadBotAnyTx(f.ctx, tx, f.ann, b.ID)
		if err != nil {
			return err
		}
		snap := snapshotFromBot(x, false, nil)
		snap.MaxGoals = nil // from before the setting
		if err := saveSnapshot(f.ctx, tx, b.ID, snap, f.clock.Now()); err != nil {
			return err
		}
		if x, _, err = loadBotAnyTx(f.ctx, tx, f.ann, b.ID); err != nil || x.MaxGoals != 3 {
			t.Errorf("maxGoals = %d (%v), want 3 kept", x.MaxGoals, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
