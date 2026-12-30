package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// stepsFixture is a request of the owner's in helper's main chat, with runs that its turn started.
type stepsFixture struct {
	*runsFixture
	asked int64
	turn  string
}

func newStepsFixture(t *testing.T, ownerMain bool) *stepsFixture {
	t.Helper()
	return &stepsFixture{runsFixture: newRunsFixture(t, ownerMain)}
}

// asks has the owner ask for something for which the bot starts a run of each title.
func (f *stepsFixture) asks(titles ...string) []string {
	f.t.Helper()
	runs := f.startedFor(titles...)
	f.asked = int64(f.count(`SELECT max(asked_message_id) FROM bot_requests`))
	f.turn = f.str(`SELECT turn_id::text FROM bot_messages WHERE id = $1`, f.asked)
	for i, title := range titles {
		f.titled(runs[i], title)
	}
	return runs
}

func (f *stepsFixture) titled(run, title string) {
	f.t.Helper()
	f.exec(`UPDATE workflow_runs SET task_summary = $2 WHERE id = $1`, run, title)
}

func (f *stepsFixture) launches(turn, run string) {
	f.t.Helper()
	f.exec(`INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
		SELECT id, $1, $2, $3, 'launch', 'agent-x', $4, true, $5 FROM agent_approval_tokens LIMIT 1`, f.ann, run, f.workflow, f.clock.Now(), turn)
}

func (f *stepsFixture) lands(run string) {
	f.t.Helper()
	f.event(run, "landed", "Landed.")
}

// checked records run's live check, done or still to do.
func (f *stepsFixture) checked(run string, done bool) {
	f.t.Helper()
	f.exec(`INSERT INTO workflow_run_live_checks (account_id, run_id, what, owner, due_at, created_at, result, closed_at)
		VALUES ($1, $2, 'Look at it', 'helper', $3::timestamptz + interval '1 day', $3, CASE WHEN $4 THEN 'It works' ELSE '' END, CASE WHEN $4 THEN $3::timestamptz END)`, f.ann, run, f.clock.Now(), done)
}

// goesLive lands run, verified, and finishes it.
func (f *stepsFixture) goesLive(run string) {
	f.t.Helper()
	f.lands(run)
	f.checked(run, true)
	f.ends(run, "succeeded", "")
}

func (f *stepsFixture) cancels(run, column string, into any) {
	f.t.Helper()
	f.ends(run, "canceled", "")
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text, caller) VALUES ($1, $2, $3, 'cancel', 'Stop', '{"kind":"host_key"}')`, run, f.ann, f.clock.Now())
	if column != "" {
		f.exec(`UPDATE workflow_run_events SET `+column+` = $2 WHERE run_id = $1 AND kind = 'cancel'`, run, into)
	}
}

// retried is a run that goes on for run.
func (f *stepsFixture) retried(run, title string) string {
	f.t.Helper()
	next := f.owned(title)
	f.titled(next, title)
	f.exec(`UPDATE workflow_runs SET retried_from_run_id = $2 WHERE id = $1`, next, run)
	return next
}

// lines are the bodies of the lines on steps, oldest first.
func (f *stepsFixture) lines() []string {
	f.t.Helper()
	all := f.str(`SELECT coalesce(string_agg(body, E'\x01' ORDER BY id), '') FROM bot_messages WHERE author = 'system:request-steps'`)
	if all == "" {
		return nil
	}
	return strings.Split(all, "\x01")
}

func (f *stepsFixture) wantLines(when string, want ...string) {
	f.t.Helper()
	if got := f.lines(); !slices.Equal(got, want) {
		f.t.Fatalf("%s:\n%s\nwant:\n%s", when, strings.Join(got, "\n--\n"), strings.Join(want, "\n--\n"))
	}
}

func (f *stepsFixture) pushes() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM notification_events WHERE title LIKE '%of what you asked for failed%'`)
}

// hearer is the turn that was told of run's end.
func (f *stepsFixture) hearer(run string) string {
	f.t.Helper()
	return f.str(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id = o.message_id WHERE o.run_id = $1`, run)
}

// afterwards has the turn that was told of run's end say text ("": nothing) and end.
func (f *stepsFixture) afterwards(run, text string) {
	f.t.Helper()
	f.does(f.hearer(run), "agent-"+run[:8], text)
	f.clock.Add(time.Second)
	f.pass()
	f.pass()
}

func TestAPartThatGoesLiveIsOneQuietLineInTheChat(t *testing.T) {
	t.Parallel()
	for _, ownerMain := range []bool{true, false} {
		f := newStepsFixture(t, ownerMain)
		runs := f.asks("Fix the gate", "Paint the fence", "Oil the hinge")
		unread, turns := f.unread(f.b.ID), f.count(`SELECT count(*) FROM bot_turns`)
		f.goesLive(runs[0])
		f.pass()
		f.wantLines("more may come")
		f.settled()
		f.wantLines("one is live", "Live: “Fix the gate”. 1 of 3 parts done, 2 still open.")
		if got := f.str(`SELECT role || ' ' || origin_class || ' ' || (thread_id = $1::uuid) || ' ' || (turn_id IS NULL) || ' ' || asked_message_id FROM bot_messages WHERE author = 'system:request-steps'`,
			f.b.DefaultThreadID); got != "system system true true "+f.str(`SELECT $1::bigint::text`, f.asked) {
			t.Errorf("the line is %s", got)
		}
		if n := f.unread(f.b.ID); n != unread {
			t.Errorf("%d unread, %d before", n, unread)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE kind <> 'bot_reply'`); n != 0 {
			t.Errorf("%d notices", n)
		}
		// the bot that owns the run is woken for its end as before, by one turn; the line starts none
		if n := f.count(`SELECT count(*) FROM bot_turns`); n != turns+1 {
			t.Errorf("%d turns, want %d", n, turns+1)
		}
		f.requestState(f.asked, "open")
		f.settled()
		f.e = NewEngine(f.s) // a restart
		f.settled()
		f.wantLines("told once", "Live: “Fix the gate”. 1 of 3 parts done, 2 still open.")
	}
}

func TestAPartIsLiveOnceItsLandingIsVerified(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("Fix the gate", "Paint the fence", "Look at the wall")
	f.lands(runs[0])
	f.settled()
	f.wantLines("only landed")
	f.checked(runs[0], false)
	f.ends(runs[0], "succeeded", "")
	f.ends(runs[2], "succeeded", "") // it had nothing to deploy
	f.settled()
	f.wantLines("finished with its check still to do")
	f.exec(`UPDATE workflow_run_live_checks SET closed_at = $1, result = 'It works'`, f.clock.Now())
	f.settled()
	f.wantLines("checked", "Live: “Fix the gate”. 2 of 3 parts done, 1 still open.")

	// It pushed by itself and did not report it. Its row, made as it finished, is no later landing.
	f.clock.Add(time.Minute)
	f.exec(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, finished_at) VALUES ($1, $2, 'github.com/example/app', 0, $3, $3, 'landed', $4)`,
		f.ann, runs[0], strings.Repeat("b", 40), f.clock.Now())

	// A check from before the last landing says nothing of that one.
	f.clock.Add(time.Hour)
	f.checked(runs[1], true)
	f.clock.Add(time.Minute)
	f.lands(runs[1])
	f.settled()
	if n := len(f.lines()); n != 1 {
		t.Fatalf("%d lines", n)
	}
	// The verified deploy of a V2 run's last land is such a check too; one that failed is none.
	f.exec(`DELETE FROM workflow_run_events WHERE run_id = $1`, runs[1])
	f.exec(`DELETE FROM workflow_run_live_checks WHERE run_id = $1`, runs[1])
	sha := strings.Repeat("a", 40)
	f.exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, runs[1])
	req := f.str(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, finished_at) VALUES ($1, $2, 'github.com/example/app', 0, $3, $3, 'landed', $4) RETURNING id::text`,
		f.ann, runs[1], sha, f.clock.Now())
	f.exec(`INSERT INTO repo_deploy_verifications (account_id, run_id, land_request_id, repo, step, sha, version_url, timeout_seconds, status, finished_at)
		VALUES ($1, $2, $3::bigint, 'github.com/example/app', 0, $4, 'https://example.com/version', 60, 'timed_out', $5)`, f.ann, runs[1], req, sha, f.clock.Now())
	f.settled()
	if n := len(f.lines()); n != 1 {
		t.Fatalf("a deploy that was not seen: %d lines", n)
	}
	f.exec(`UPDATE repo_deploy_verifications SET status = 'verified', finished_at = $1`, f.clock.Now())
	f.settled()
	f.wantLines("its deploy is verified", "Live: “Fix the gate”. 2 of 3 parts done, 1 still open.", "Live: “Paint the fence”. 3 of 3 parts done, 0 still open.")
}

func TestAPartWithNothingToDeployHasNoLineAndCounts(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("Look at the wall", "Fix the gate", "Oil the hinge")
	f.ends(runs[0], "succeeded", "")
	// One from before runs had to verify their landing is done as well, not open for good.
	f.exec(`UPDATE workflow_runs SET finish_rule = false WHERE id = $1`, runs[2])
	f.lands(runs[2])
	f.ends(runs[2], "succeeded", "")
	f.settled()
	f.settled()
	f.wantLines("nothing went live")
	if got := f.str(`SELECT string_agg(state, ' ' ORDER BY state) FROM bot_request_parts`); got != "done done open" {
		t.Errorf("parts %s", got)
	}
}

func TestAStoppedPartAndItsReplacement(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three", "Four", "Five")
	next := f.owned("Two again")
	f.titled(next, "Two again")
	f.launches(f.turn, next) // a replacement of the same request is counted once
	f.cancels(runs[1], "replaced_by", next)
	f.cancels(runs[2], "finished_in", runs[0])
	f.settled()
	f.wantLines("replaced and finished elsewhere")
	f.cancels(runs[3], "dropped_because", "Not wanted")
	f.ends(runs[4], "failed", "Broken")
	f.settled()
	f.wantLines("stopped for good", "Failed: “Five”. Canceled: “Four”. 0 of 4 parts done, 2 still open, 1 failed, 1 canceled.")
	f.goesLive(next)
	f.settled()
	f.wantLines("the replacement", "Live: “Two again”. Failed: “Five”. Canceled: “Four”. 1 of 4 parts done, 1 still open, 1 failed, 1 canceled.")
	again := f.retried(runs[4], "Five")
	f.goesLive(runs[0])
	f.settled()
	f.wantLines("the failed one was started again", "Live: “Two again”, “One”. Canceled: “Four”. Failed, started again: “Five”. 2 of 4 parts done, 1 still open, 1 canceled.")
	f.goesLive(again)
	f.settled()
	f.wantLines("and is live", "Live: “Two again”, “One”, “Five”. Canceled: “Four”. 3 of 4 parts done, 0 still open, 1 canceled.")
	if n := f.pushes(); n != 0 {
		t.Errorf("%d pushes", n)
	}
}

func TestARunThatIsResumedOrSteeredIsStillAPart(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two")
	f.ends(runs[0], "failed", "Broken")
	f.settled()
	f.wantLines("failed", "Failed: “One”. 0 of 2 parts done, 1 still open, 1 failed.")
	f.exec(`UPDATE workflow_runs SET status = 'running', finished_at = NULL WHERE id = $1`, runs[0])
	f.clock.Add(time.Hour)
	f.ends(runs[0], "failed", "Broken")
	f.settled()
	f.wantLines("resumed and failed again", "Failed: “One”. 0 of 2 parts done, 1 still open, 1 failed.", "Failed: “One”. 0 of 2 parts done, 1 still open, 1 failed.")
	f.clock.Add(time.Hour)
	into := f.owned("Elsewhere")
	f.titled(into, "Elsewhere")
	f.ends(runs[1], "succeeded", "")
	f.exec(`INSERT INTO workflow_run_answer_resolutions (run_id, account_id, kind, steered_to) VALUES ($1, $2, 'steered', $3)`, runs[1], f.ann, into)
	f.settled()
	if n := len(f.lines()); n != 2 {
		t.Fatalf("steered: %d lines", n)
	}
	f.goesLive(into)
	f.settled()
	if got := f.lines(); len(got) != 3 || got[2] != "Live: “Elsewhere”. 1 of 2 parts done, 0 still open, 1 failed." {
		t.Fatalf("where it went: %q", got)
	}
}

// A run that another bot started for the request, two hand-overs on, is a part of it; one for something else that
// was asked in the same chat is not.
func TestTheRunsOfOtherBotsAndOfOtherRequests(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	scout, ranger := f.onBot("scout", "Scout"), f.onBot("ranger", "Ranger")
	f.primary(f.b)
	mine := f.asks("Fix the gate")
	hop := func(b Bot, from string) string {
		return f.str(`WITH m AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, asked_message_id, from_turn_id)
				VALUES ($1, $2, $3, 'user', 'bot', 'bot:x:turn:' || $5::text, 'Take this', $4, $6, $5::uuid) RETURNING id),
			t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, created_at, finished_at, settled_at, trigger_message_id, asked_message_id)
				SELECT $1, $2, $3, 'message', 'succeeded', 'host-1', $4, $4, $4, m.id, $6 FROM m RETURNING id, trigger_message_id)
			SELECT id::text FROM t`, f.ann, b.ID, b.BackgroundThreadID, f.clock.Now(), from, f.asked)
	}
	second := hop(ranger, hop(scout, f.turn))
	f.exec(`UPDATE bot_messages m SET turn_id = t.id FROM bot_turns t WHERE t.trigger_message_id = m.id AND m.turn_id IS NULL`)
	theirs := f.owned("Oil the hinge")
	f.titled(theirs, "Oil the hinge")
	f.exec(`UPDATE workflow_runs SET owner_bot_id = $2 WHERE id = $1`, theirs, ranger.ID)
	f.launches(second, theirs)

	first := f.asked
	f.clock.Add(time.Minute)
	other := f.asks("Water the plants", "Feed the cat")
	f.goesLive(theirs)
	f.settled()
	f.wantLines("another bot's", "Live: “Oil the hinge”. 1 of 2 parts done, 1 still open.")
	if got := f.count(`SELECT asked_message_id FROM bot_messages WHERE author = 'system:request-steps'`); int64(got) != first {
		t.Errorf("told for request %d, want %d", got, first)
	}
	f.goesLive(other[0])
	f.goesLive(mine[0])
	f.settled()
	f.wantLines("each its own", "Live: “Oil the hinge”, “Fix the gate”. 2 of 2 parts done, 0 still open.", "Live: “Water the plants”. 1 of 2 parts done, 1 still open.")
}

// A turn that carries two requests makes its run a part of one, so that the owner hears of it once.
func TestASharedTurnsRunIsOnePart(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	f.asks("Fix the gate", "Paint the fence")
	f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, turn_id, body, created_at)
		SELECT account_id, bot_id, thread_id, 'user', 'owner', turn_id, 'And the hinge', created_at FROM bot_messages WHERE id = $1`, f.asked)
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE state = 'open'`); n != 2 {
		t.Fatalf("%d requests", n)
	}
	if got := f.str(`SELECT count(*) || ' ' || count(DISTINCT run_id) || ' ' || count(DISTINCT asked_message_id) FROM bot_request_parts`); got != "2 2 1" {
		t.Errorf("parts, runs, requests: %s", got)
	}
	// each request is also read alone, as the engine does under its lock
	if got := f.str(`SELECT string_agg(n::text, ' ' ORDER BY n) FROM (SELECT (SELECT count(*) FROM bot_request_parts_for(ARRAY[r.asked_message_id])) AS n FROM bot_requests r) x`); got != "0 2" {
		t.Errorf("parts of each request alone: %s, want 0 2", got)
	}
}

// Work that was finished in a run of another request is a part of both, and the chat has its step once.
func TestARunOfTwoRequestsIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	first := f.asks("One", "Two")
	f.clock.Add(time.Minute)
	second := f.asks("Three", "Four")
	f.cancels(first[0], "finished_in", second[0])
	f.goesLive(second[0])
	f.settled()
	f.settled()
	f.wantLines("one line", "Live: “Three”. 1 of 2 parts done, 1 still open.")
	if n := f.count(`SELECT count(*) FROM bot_request_steps`); n != 2 {
		t.Errorf("%d steps recorded, want one for each request", n)
	}
	f.goesLive(first[1])
	f.settled()
	f.wantLines("the first request goes on with its own line", "Live: “Three”, “Two”. 2 of 2 parts done, 0 still open.")
}

func TestStepsShareALineWhileNothingCameAfterIt(t *testing.T) {
	t.Parallel()
	const first = "Live: “One”. 1 of 4 parts done, 3 still open."
	for name, c := range map[string]struct {
		between func(f *stepsFixture)
		want    []string
	}{
		"nothing":           {func(f *stepsFixture) { f.clock.Add(5 * time.Minute) }, []string{"Live: “One”, “Two”. 2 of 4 parts done, 2 still open."}},
		"ten minutes":       {func(f *stepsFixture) { f.clock.Add(11 * time.Minute) }, []string{first, "Live: “Two”. 2 of 4 parts done, 2 still open."}},
		"the owner's words": {func(f *stepsFixture) { f.post("helper", "How far is it?") }, []string{first, "Live: “Two”. 2 of 4 parts done, 2 still open."}},
		"the bot's words": {func(f *stepsFixture) {
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at) VALUES ($1, $2, $3, 'bot', 'bot', 'turn:x', 'On it', $4)`,
				f.ann, f.b.ID, f.b.DefaultThreadID, f.clock.Now())
		}, []string{first, "Live: “Two”. 2 of 4 parts done, 2 still open."}},
		"a note of the server's to the bot": {func(f *stepsFixture) {
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at) VALUES ($1, $2, $3, 'user', 'system', 'intelligence', 'A run ended', $4)`,
				f.ann, f.b.ID, f.b.DefaultThreadID, f.clock.Now())
		}, []string{"Live: “One”, “Two”. 2 of 4 parts done, 2 still open."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStepsFixture(t, true)
			runs := f.asks("One", "Two", "Three", "Four")
			f.goesLive(runs[0])
			f.settled()
			f.wantLines("the first", first)
			c.between(f)
			f.goesLive(runs[1])
			f.settled()
			f.wantLines("the second", c.want...)
			edits := 2 - len(c.want)
			if n := f.count(`SELECT count(*) FROM audit_events WHERE object_type = 'bot_message' AND action = 'bot_message.edit'`); n != edits {
				t.Errorf("%d edits for open pages, want %d", n, edits)
			}
		})
	}
}

func TestPartsThatEndTogetherAreOneLineOnEveryServer(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three")
	f.goesLive(runs[0])
	f.goesLive(runs[1])
	f.clock.Add(runWakeQuiet)
	// One server has told of them and not committed as another looks: that one waits or leaves it, and tells nothing.
	tx, err := f.s.DB.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, _, err := tellStepsTx(f.ctx, tx, f.ann, f.b.ID, f.asked, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	other := make(chan error, 1)
	go func() { other <- NewEngine(f.s).tellSteps(f.ctx) }()
	for deadline := time.Now().Add(10 * time.Second); len(other) == 0 &&
		f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the other server neither waited nor ended")
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Errorf("the other server: %v", err)
	}
	f.pass()
	got := f.lines()
	if len(got) != 1 || !strings.Contains(got[0], "“One”") || !strings.Contains(got[0], "“Two”") || !strings.HasSuffix(got[0], " 2 of 3 parts done, 1 still open.") {
		t.Fatalf("%q", got)
	}
}

func TestTheOnlyRunOfARequest(t *testing.T) {
	t.Parallel()
	t.Run("its bot answers", func(t *testing.T) {
		f := newStepsFixture(t, true)
		run := f.asks("Fix the gate")[0]
		f.goesLive(run)
		f.settled()
		f.settled()
		f.wantLines("its bot is at it")
		f.afterwards(run, "The gate is fixed.")
		f.settled()
		f.wantLines("it answered")
		f.requestState(f.asked, "done/run")
	})
	t.Run("its bot answers and the request stays open", func(t *testing.T) {
		f := newStepsFixture(t, true)
		run := f.asks("Fix the gate")[0]
		f.goesLive(run)
		f.settled()
		// a check for later keeps it open past the answer
		f.exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, run_at, next_at, asked_message_id)
			SELECT $1, $2, 'Look again', 'Look again', now() + interval '1 day', now() + interval '1 day', $3`, f.ann, f.b.ID, f.asked)
		f.afterwards(run, "The gate is fixed. I look again tomorrow.")
		f.settled()
		f.requestState(f.asked, "open")
		f.wantLines("its bot told them")
		if got := f.str(`SELECT coalesce(string_agg(told_by, ' '), '') FROM bot_request_steps`); got != "bot" {
			t.Errorf("told by %q, want bot", got)
		}
	})
	t.Run("its bot keeps quiet", func(t *testing.T) {
		f := newStepsFixture(t, true)
		run := f.asks("Fix the gate")[0]
		f.goesLive(run)
		f.settled()
		f.afterwards(run, "")
		f.wantLines("nobody told them", "Live: “Fix the gate”. 1 of 1 part done, 0 still open.")
		f.requestState(f.asked, "open")
	})
	t.Run("its bot is paused", func(t *testing.T) {
		f := newStepsFixture(t, true)
		run := f.asks("Fix the gate")[0]
		f.exec(`UPDATE bots SET status = 'paused'`)
		f.goesLive(run)
		f.settled()
		f.wantLines("it may yet be told")
		f.clock.Add(3 * time.Minute)
		f.pass()
		f.wantLines("nobody will tell them", "Live: “Fix the gate”. 1 of 1 part done, 0 still open.")
	})
	t.Run("it is live and still at work", func(t *testing.T) {
		f := newStepsFixture(t, true)
		run := f.asks("Fix the gate")[0]
		f.lands(run)
		f.checked(run, true)
		f.clock.Add(time.Hour)
		f.pass()
		f.wantLines("its bot hears at its end")
	})
}

func TestAFailedPartIsAPushOnceNobodyWorksOnIt(t *testing.T) {
	t.Parallel()
	fails := func(t *testing.T) (*stepsFixture, []string) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two", "Three")
		f.goesLive(runs[0])
		f.settled()
		f.ends(runs[1], "failed", "secret words of the run")
		f.settled()
		f.wantLines("it joined the line", "Live: “One”. Failed: “Two”. 1 of 3 parts done, 1 still open, 1 failed.")
		if n := f.pushes(); n != 0 {
			t.Fatalf("%d pushes while its bot looks at it", n)
		}
		return f, runs
	}
	t.Run("left", func(t *testing.T) {
		f, runs := fails(t)
		f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $2, settled_at = $2, outcome = 'no_change' WHERE id = $1`, f.hearer(runs[0]), f.clock.Now())
		f.pass()
		if h := f.hearer(runs[1]); f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status IN ('queued', 'starting')`, h) == 1 {
			f.does(h, "agent-two", "")
			f.pass()
		}
		if n := f.pushes(); n != 1 {
			t.Fatalf("%d pushes", n)
		}
		body := f.str(`SELECT body FROM notification_events WHERE title LIKE '%of what you asked for failed%'`)
		has(t, "the notice", body, "Failed: “Two”. 1 of 3 parts done, 1 still open, 1 failed. Nobody is working on it again.")
		hasNot(t, "the notice", body, "One", "secret")
		f.goesLive(runs[2])
		f.settled()
		f.settled()
		if n := f.pushes(); n != 1 {
			t.Errorf("%d pushes after a live part", n)
		}
	})
	t.Run("started again", func(t *testing.T) {
		f, runs := fails(t)
		next := f.retried(runs[1], "Two")
		f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $1, settled_at = $1, outcome = 'no_change' WHERE status IN ('queued', 'starting', 'running')`, f.clock.Now())
		f.clock.Add(time.Hour)
		f.pass()
		if n := f.pushes(); n != 0 {
			t.Errorf("%d pushes", n)
		}
		for _, want := range []string{"due", "dropped"} { // until what took it up went well
			if got := f.str(`SELECT push FROM bot_request_steps WHERE kind = 'failed'`); got != want {
				t.Errorf("push %s, want %s", got, want)
			}
			f.goesLive(next)
			f.settled()
		}
	})
	for name, c := range map[string]struct {
		set  string
		held bool
	}{
		"quiet hours": {`UPDATE bots SET quiet_hours = '{"start": "00:00", "end": "23:59", "tz": "UTC"}'`, true},
		"no notices":  {`UPDATE bots SET notify_policy = 'none'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := fails(t)
			f.exec(c.set)
			f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $1, settled_at = $1, outcome = 'no_change' WHERE status IN ('queued', 'starting', 'running')`, f.clock.Now())
			f.pass()
			if n := f.pushes(); n != 0 {
				t.Fatalf("%d pushes", n)
			}
			f.exec(`UPDATE bots SET notify_policy = 'all', quiet_hours = '{}'`)
			f.pass()
			if n, want := f.pushes(), map[bool]int{true: 1}[c.held]; n != want {
				t.Errorf("%d pushes once notices pass, want %d", n, want)
			}
		})
	}
}

// A goal that its bot paused, and that names what it waits for, has the parts it started in hand until that is over.
func TestAFailedPartOfAGoalThatWaits(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		waitsFor func(f *stepsFixture, runs []string) string
		over     func(f *stepsFixture, runs []string)
	}{
		"for a time": {
			func(f *stepsFixture, _ []string) string {
				return "time:" + f.clock.Now().Add(30*time.Hour).UTC().Format(time.RFC3339)
			},
			func(f *stepsFixture, _ []string) { f.clock.Add(30 * time.Hour) },
		},
		"for a run": {
			func(_ *stepsFixture, runs []string) string { return "run:" + runs[1] },
			func(f *stepsFixture, runs []string) { f.goesLive(runs[1]) },
		},
		"for nothing it names": {func(*stepsFixture, []string) string { return "" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, true)
			runs := f.asks("One", "Two", "Three")
			goal := f.str(`WITH g AS (INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, asked_message_id)
				VALUES ($1, $2, $3, 'Fix the gates', 'Fix the gates', 'active', $4) RETURNING id)
				UPDATE bot_turns SET goal_id = g.id FROM g WHERE bot_turns.id = $5 RETURNING g.id::text`, f.ann, f.b.ID, f.b.DefaultThreadID, f.asked, f.turn)
			if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
				waits, err := waitsForTx(f.ctx, tx, f.ann, f.b.ID, c.waitsFor(f, runs), f.clock.Now())
				if err != nil {
					return err
				}
				_, err = pauseGoalForTx(f.ctx, tx, f.ann, f.b.ID, f.b.DefaultThreadID, goal, waits, "", "turn:"+f.turn, f.clock.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.failsAndIsHeard(runs[0])
			f.allQuiet()
			f.wantLines("it failed", "Failed: “One”. 0 of 3 parts done, 2 still open, 1 failed.")
			if c.over == nil {
				f.wantPushes("paused, and that is all", 1)
				return
			}
			f.wantPushes("it waits", 0)
			f.clock.Add(28 * time.Hour)
			f.allQuiet()
			f.wantPushes("it waits still", 0)
			c.over(f, runs)
			f.settled()
			f.clock.Add(waitOverGrace)
			f.allQuiet()
			f.wantPushes("the wait is over, and nobody went on", 1)
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantPushes("later", 1)
		})
	}
}

// When a request's last part failed and its bot said nothing, there is one notice in all.
func TestTheLastPartThatFailedIsOneNotice(t *testing.T) {
	t.Parallel()
	for _, titles := range [][]string{{"One"}, {"One", "Two"}} {
		for _, paused := range []bool{false, true} {
			f := newStepsFixture(t, true)
			runs := f.asks(titles...)
			if paused { // it never hears of the end
				f.exec(`UPDATE bots SET status = 'paused'`)
			}
			for _, run := range runs {
				f.ends(run, "failed", "Broken")
			}
			f.settled()
			if !paused {
				f.afterwards(runs[0], "")
			}
			for range 6 {
				f.clock.Add(5 * time.Minute)
				f.pass()
			}
			if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_alert'`); n != 1 {
				t.Errorf("%d parts, paused %v: %d notices", len(titles), paused, n)
			}
			if n := len(f.lines()); n != 1 {
				t.Errorf("%d parts, paused %v: %d lines", len(titles), paused, n)
			}
		}
	}
}

func TestAnEndedRequestHasNoLine(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"done", "drop", "withdrawn"} {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two", "Three")
		f.ends(runs[0], "failed", "")
		f.settled()
		if op == "withdrawn" {
			if err := f.s.DismissRequest(f.ctx, f.ann, "helper", f.asked); err != nil {
				t.Fatal(err)
			}
		} else {
			f.exec(`UPDATE bot_requests SET state = $1, ended_by_kind = 'bot', ended_by_id = 'x', ended_at = $2, why = 'Handled'`, map[string]string{"done": "done", "drop": "dropped"}[op], f.clock.Now())
		}
		f.goesLive(runs[1])
		f.clock.Add(time.Hour)
		f.settled()
		if n := len(f.lines()); n != 1 {
			t.Errorf("%s: %d lines", op, n)
		}
		if n := f.pushes(); n != 0 {
			t.Errorf("%s: %d pushes", op, n)
		}
	}
}

// A request whose answer is there and not yet recorded as its end gets no line either.
func TestAnAnsweredRequestHasNoLine(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two")
	f.goesLive(runs[0])
	f.goesLive(runs[1])
	f.settled()
	f.does(f.hearer(runs[0]), "agent-two", "Both are live.")
	f.clock.Add(time.Second)
	for range 2 { // all but the pass that records the end
		if err := f.e.reconcile(f.ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.e.settleFinished(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`DELETE FROM bot_request_steps`)
	f.exec(`UPDATE bot_requests SET state = 'open', ended_at = NULL, ended_by_kind = NULL, ended_by_id = NULL`)
	if got := f.str(`SELECT coalesce(ended_by_kind, '') FROM bot_request_facts`); got == "" {
		t.Fatal("the fixture has no answer yet")
	}
	before := len(f.lines())
	if err := f.e.tellSteps(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_request_steps`); n != 0 || len(f.lines()) != before {
		t.Errorf("%d steps told, %d lines, %d before", n, len(f.lines()), before)
	}
}

// The line is none of what looks for an answer: the request, a promise and the owner's own chasers go on.
func TestTheLineAnswersNothing(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two")
	f.exec(`INSERT INTO bot_followups (account_id, bot_id, asked_message_id, promise_message_id, turn_id, due_at, created_at)
		SELECT $1, $2, $3, (SELECT max(id) FROM bot_messages WHERE role = 'bot'), $4, $5::timestamptz + interval '1 day', $5`, f.ann, f.b.ID, f.asked, f.turn, f.clock.Now())
	f.goesLive(runs[0])
	f.goesLive(runs[1])
	f.settled()
	if n := len(f.lines()); n != 1 {
		t.Fatalf("%d lines", n)
	}
	f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $1, settled_at = $1, outcome = 'no_change' WHERE status IN ('queued', 'starting', 'running')`, f.clock.Now())
	f.pass()
	f.requestState(f.asked, "open")
	if n := f.count(`SELECT count(*) FROM bot_followups WHERE closed_at IS NULL`); n != 1 {
		t.Error("the line closed the promise")
	}
	if n := f.count(`SELECT count(*) FROM bot_unread_messages m JOIN bot_messages x ON x.id = m.message_id WHERE x.role = 'system'`); n != 0 {
		t.Error("the line is unread")
	}
}

func TestARequestFromBeforeHasNoOldSteps(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three")
	f.goesLive(runs[0])
	f.clock.Add(time.Minute)
	f.exec(`UPDATE bot_requests SET steps_from = $1`, f.clock.Now()) // as the migration leaves it
	f.settled()
	f.settled()
	f.wantLines("before the feature")
	f.goesLive(runs[1])
	f.settled()
	f.wantLines("after it", "Live: “Two”. 2 of 3 parts done, 1 still open.")
}

func TestTheTitlesOfALine(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three", "Four", "Five", "Six")
	f.titled(runs[0], "")
	f.exec(`UPDATE workflow_runs SET title = 'private input', input = 'private input' WHERE id = $1`, runs[0])
	f.titled(runs[1], "Fix <b>the</b> **gate** [here](https://example.com)")
	f.titled(runs[2], strings.Repeat("long ", 50))
	f.goesLive(runs[0])
	f.goesLive(runs[1])
	f.settled()
	line := f.lines()[0]
	has(t, "the line", line, "a part without a title", "“Fix <b>the</b> **gate** [here](https://example.com)”")
	hasNot(t, "the line", line, "private")
	f.goesLive(runs[2])
	f.settled()
	if line = f.lines()[0]; len([]rune(line)) > 3*stepTitleRunes+80 || !strings.Contains(line, "…”") {
		t.Errorf("a long title: %s", line)
	}
	f.goesLive(runs[3])
	f.goesLive(runs[4])
	f.settled()
	has(t, "five", f.lines()[0], " and 2 more. 5 of 6 parts done, 1 still open.")
}

// The bot the owner asked has the line in its next turn in that chat, also when it was changed since the one before.
func TestTheAskedBotSeesTheLineInItsNextTurn(t *testing.T) {
	t.Parallel()
	for _, ownerMain := range []bool{true, false} {
		f := newStepsFixture(t, ownerMain)
		runs := f.asks("One", "Two", "Three", "Four")
		f.goesLive(runs[0])
		f.settled()
		if !ownerMain { // there the run's end wakes the bot in this same chat, before the line
			f.afterwards(runs[0], "")
		}
		m := f.post("helper", "How far is it?")
		f.clock.Add(time.Second)
		a := f.does(m.TurnID, "agent-main", "One is live.")
		const said = "Live: “One”. 1 of 4 parts done, 3 still open."
		has(t, "a new agent's prompt", a.Prompt, said)
		has(t, "a warm agent's prompt", a.TurnPrompt, said)
		f.clock.Add(time.Second)
		f.pass()
		m = f.post("helper", "Thanks")
		f.clock.Add(time.Second)
		if a = f.does(m.TurnID, "agent-main", "Welcome."); strings.Contains(a.TurnPrompt, said) {
			t.Errorf("ownerMain %v: told twice", ownerMain)
		}
	}
}

// A line that was changed after a turn began is told to the next.
func TestAChangedLineIsToldAgain(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three")
	f.goesLive(runs[0])
	f.settled()
	f.clock.Add(time.Second)
	// a turn of the chat with no words of anybody's before it
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, agent_id, runtime, provider, model, created_at, started_at, finished_at, settled_at, main_seen_id)
		VALUES ($1, $2, $3, 'message', 'succeeded', 'host-1', 'agent-main', 'paseo', 'claude', 'claude-opus-5-5', $4, $4, $4, $4, (SELECT max(id) FROM bot_messages))`, f.ann, f.b.ID, f.b.DefaultThreadID, f.clock.Now())
	f.clock.Add(time.Second)
	f.goesLive(runs[1])
	f.settled()
	f.wantLines("changed", "Live: “One”, “Two”. 2 of 3 parts done, 1 still open.")
	m := f.post("helper", "How far is it?")
	f.clock.Add(time.Second)
	a := f.does(m.TurnID, "agent-main", "Two are live.")
	has(t, "the prompt", a.TurnPrompt, "Live: “One”, “Two”. 2 of 3 parts done, 1 still open.")
}

// What the owner was told of the steps and the goals that wait are both in the asked bot's next turn, and once each.
func TestStepsAndGoalsThatWaitAreToldOnceEach(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForHours(20)
	f.clock.Add(time.Second)
	const line = "Live: “One”. 1 of 2 parts done, 1 still open."
	f.exec(`WITH q AS (SELECT asked_message_id AS id FROM bot_requests ORDER BY 1 LIMIT 1), m AS (
			INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, asked_message_id)
			SELECT $1, $2, $3, 'system', 'system', $4, $5, $6, id FROM q RETURNING id, asked_message_id)
		INSERT INTO bot_request_steps (asked_message_id, run_id, kind, at, account_id, told_by, message_id, told_at)
		SELECT asked_message_id, $7, 'live', $6, $1, 'line', id, $6 FROM m`, f.ann, f.a.ID, f.a.DefaultThreadID, stepsAuthor, line, f.clock.Now(), f.waits)
	const told = "Intelligence told the owner this"
	for i, want := range []int{1, 0} {
		f.clock.Add(time.Second)
		m := f.post1("chief", owner, NewMessage{Text: "How far is it?"})
		f.clock.Add(time.Second)
		p := f.does(m.TurnID, "agent-a", "Yes.").TurnPrompt
		for _, note := range []string{told, waitNote} {
			if n := strings.Count(p, note); n != want {
				t.Errorf("turn %d has %q %d times, want %d:\n%s", i+1, note, n, want, p)
			}
		}
	}
}
